//go:build windows

/*
Copyright 2017 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package subpath

import (
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// mklink does not probe the target, so UNC targets are never contacted.
func mklink(t *testing.T, flag, link, target string) {
	t.Helper()
	out, err := exec.Command("cmd", "/c", "mklink", flag, link, target).CombinedOutput()
	require.NoError(t, err, string(out))
}

// setJunction creates link as a junction to target, unchecked. mklink /J
// refuses UNC targets, but a pod needs no privilege to set one directly.
func setJunction(t *testing.T, link, target string) {
	t.Helper()
	require.NoError(t, os.Mkdir(link, 0755))
	p, err := windows.UTF16PtrFromString(link)
	require.NoError(t, err)
	h, err := windows.CreateFile(p, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	require.NoError(t, err)
	defer windows.CloseHandle(h)
	b := encodeReparsePoint(windows.IO_REPARSE_TAG_MOUNT_POINT, 0, target)
	var n uint32
	require.NoError(t, windows.DeviceIoControl(h, windows.FSCTL_SET_REPARSE_POINT, &b[0], uint32(len(b)), nil, 0, &n, nil))
}

func TestPrepareSafeSubpath(t *testing.T) {
	for _, test := range []struct {
		name      string
		path      string
		link      string // created as `mklink /D` (or /J) link -> target
		target    string // $BASE and $OUT are replaced
		junction  bool
		rawTarget bool // created with setJunction instead of mklink
		want      string
		wantFile  bool
		wantError string
	}{
		{name: "volume root", path: ".", want: "."},
		{name: "existing directory", path: `dir\child`, want: `dir\child`},
		{name: "existing file", path: "file", want: "file", wantFile: true},
		{name: "missing directories", path: `new\nested`, want: `new\nested`},
		{name: "absolute link", path: "l", link: "l", target: `$BASE\dir`, want: "dir"},
		{name: "relative link", path: `dir\l\child`, link: `dir\l`, target: `..\dir`, want: `dir\child`},
		{name: "junction", path: `l\child`, link: "l", target: `$BASE\dir`, junction: true, want: `dir\child`},
		{name: "create through link", path: `l\new`, link: "l", target: `$BASE\dir`, want: `dir\new`},
		{name: "outside link", path: `l\new`, link: "l", target: `$OUT`, wantError: "outside the volume"},
		{name: "relative outside link", path: "l", link: "l", target: `..\out`, wantError: "not a local path"},
		{name: "UNC link", path: `l\child`, link: "l", target: `\\127.0.0.1\share`, wantError: "not a local path"},
		{name: "device UNC link", path: "l", link: "l", target: `\\?\UNC\127.0.0.1\share`, wantError: "not a local path"},
		{name: "lowercase device UNC link", path: "l", link: "l", target: `\\?\unc\127.0.0.1\share`, wantError: "not a local path"},
		{name: "UNC junction", path: `l\child`, link: "l", target: `\??\UNC\127.0.0.1\share`, rawTarget: true, wantError: "not a local path"},
		{name: "link loop", path: "l", link: "l", target: "l", wantError: "too many links"},
		{name: "escaping path", path: `..\out`, wantError: "not a local path"},
		{name: "reserved name", path: "NUL", wantError: "not a local path"},
		{name: "stream", path: "file:stream", wantError: "not a local path"},
		{name: "trailing dot", path: `dir.\child`, wantError: "ambiguous path component"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			base, out := filepath.Join(root, "volume"), filepath.Join(root, "out")
			require.NoError(t, os.MkdirAll(filepath.Join(base, "dir", "child"), 0755))
			require.NoError(t, os.Mkdir(out, 0755))
			require.NoError(t, os.WriteFile(filepath.Join(base, "file"), nil, 0644))
			if test.link != "" {
				target := os.Expand(test.target, func(v string) string { return map[string]string{"BASE": base, "OUT": out}[v] })
				link := filepath.Join(base, test.link)
				switch {
				case test.rawTarget:
					setJunction(t, link, target)
				case test.junction:
					mklink(t, "/J", link, target)
				default:
					mklink(t, "/D", link, target)
				}
			}

			path, cleanup, err := (&subpath{}).PrepareSafeSubpath(Subpath{VolumePath: base, Path: filepath.Join(base, test.path)})
			require.NotNil(t, cleanup)
			t.Cleanup(cleanup) // runs before TempDir removal, which fails on leaked handles
			mkdirErr := (&subpath{}).SafeMakeDir(test.path, base, 0755)

			if test.wantError != "" {
				require.ErrorContains(t, err, test.wantError)
				require.ErrorContains(t, mkdirErr, test.wantError)
			} else {
				require.NoError(t, err)
				require.Equal(t, filepath.Join(base, test.want), path)
				info, err := os.Lstat(path)
				require.NoError(t, err)
				require.Equal(t, test.wantFile, !info.IsDir())
				if test.wantFile {
					require.ErrorContains(t, mkdirErr, "not a directory")
				} else {
					require.NoError(t, mkdirErr)
				}
			}
			entries, err := os.ReadDir(out)
			require.NoError(t, err)
			require.Empty(t, entries, "must not create anything outside the volume")
		})
	}
}

func TestPrepareSafeSubpathVolumeLink(t *testing.T) {
	// Like a CSI volume: the volume path is a link to the real directory, and
	// absolute links inside may name the volume by either path.
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	realDir, volume := filepath.Join(root, "real"), filepath.Join(root, "volume")
	require.NoError(t, os.MkdirAll(filepath.Join(realDir, "dir"), 0755))
	mklink(t, "/D", volume, realDir)
	mklink(t, "/D", filepath.Join(realDir, "a"), filepath.Join(volume, "dir"))
	mklink(t, "/D", filepath.Join(realDir, "b"), filepath.Join(realDir, "dir"))

	for _, link := range []string{"a", "b"} {
		path, cleanup, err := (&subpath{}).PrepareSafeSubpath(Subpath{VolumePath: volume, Path: filepath.Join(volume, link)})
		require.NotNil(t, cleanup)
		t.Cleanup(cleanup)
		require.NoError(t, err)
		require.Equal(t, filepath.Join(volume, "dir"), path)
	}
}

func TestPrepareSafeSubpathLocks(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "dir")
	require.NoError(t, os.Mkdir(dir, 0755))
	link := filepath.Join(base, "l")
	mklink(t, "/D", link, dir)
	path, cleanup, err := (&subpath{}).PrepareSafeSubpath(Subpath{VolumePath: base, Path: filepath.Join(link, "child")})
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, "child"), path)
	require.Error(t, os.Rename(dir, dir+"2"), "locked directory must not be replaceable")
	require.Error(t, os.Remove(path), "locked directory must not be removable")
	require.NoError(t, os.Remove(link), "links not on the returned path must not stay locked")
	cleanup()
	require.NoError(t, os.Remove(path))
}

func TestPrepareSafeSubpathConcurrentCreate(t *testing.T) {
	// Pods sharing a volume can start together and create the same missing
	// directories. Losing that race must not fail the container.
	const callers = 8
	base := t.TempDir()
	for round := range 20 {
		path := filepath.Join(base, strconv.Itoa(round), "a", "b")
		start := make(chan struct{})
		errs := make(chan error, callers)
		var wg sync.WaitGroup
		for range callers {
			wg.Go(func() {
				<-start
				got, cleanup, err := (&subpath{}).PrepareSafeSubpath(Subpath{VolumePath: base, Path: path})
				t.Cleanup(cleanup)
				if err == nil && got != path {
					err = fmt.Errorf("got path %q, want %q", got, path)
				}
				errs <- err
			})
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}
	}
}

func TestPrepareSafeSubpathAtomicWriterLayout(t *testing.T) {
	// ConfigMap, Secret and projected volumes look like this; see AtomicWriter.
	base := t.TempDir()
	ts := filepath.Join(base, "..2026_01_01_00_00_00.000000000")
	require.NoError(t, os.MkdirAll(filepath.Join(ts, "dir"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(ts, "key"), nil, 0644))
	require.NoError(t, os.WriteFile(filepath.Join(ts, "dir", "key"), nil, 0644))
	require.NoError(t, os.Symlink(filepath.Base(ts), filepath.Join(base, "..data")))
	require.NoError(t, os.Symlink(`..data\key`, filepath.Join(base, "key")))
	require.NoError(t, os.Symlink(`..data\dir`, filepath.Join(base, "dir")))

	for _, sub := range []string{"key", `dir\key`} {
		path, cleanup, err := (&subpath{}).PrepareSafeSubpath(Subpath{VolumePath: base, Path: filepath.Join(base, sub)})
		require.NotNil(t, cleanup)
		t.Cleanup(cleanup)
		require.NoError(t, err)
		require.Equal(t, filepath.Join(ts, sub), path)
	}
}

func TestPrepareSafeSubpathRootedVolumePath(t *testing.T) {
	// The default kubelet root dir, \var\lib\kubelet, has no drive, but
	// absolute link targets always do.
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Chdir(root) // makes root's drive the current one
	volume := filepath.Join(root, "volume")
	require.NoError(t, os.MkdirAll(filepath.Join(volume, "dir"), 0755))
	mklink(t, "/D", filepath.Join(volume, "l"), filepath.Join(volume, "dir"))
	rooted := strings.TrimPrefix(volume, filepath.VolumeName(volume))

	path, cleanup, err := (&subpath{}).PrepareSafeSubpath(Subpath{VolumePath: rooted, Path: filepath.Join(rooted, "l")})
	require.NotNil(t, cleanup)
	t.Cleanup(cleanup)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(rooted, "dir"), path)
}

func TestPrepareSafeSubpathReparsePoints(t *testing.T) {
	// Only links are resolved. Like os.Lstat, sockets are accepted and
	// unknown reparse points are rejected as irregular files.
	base := t.TempDir()
	socket := filepath.Join(base, "socket")
	l, err := net.Listen("unix", socket)
	require.NoError(t, err)
	t.Cleanup(func() { l.Close() })
	path, cleanup, err := (&subpath{}).PrepareSafeSubpath(Subpath{VolumePath: base, Path: socket})
	require.NotNil(t, cleanup)
	t.Cleanup(cleanup)
	require.NoError(t, err)
	require.Equal(t, socket, path)

	file := filepath.Join(base, "file")
	require.NoError(t, os.WriteFile(file, nil, 0644))
	// REPARSE_GUID_DATA_BUFFER with a third-party tag and no data.
	setReparsePoint := func(code uint32) error {
		p, err := windows.UTF16PtrFromString(file)
		if err != nil {
			return err
		}
		h, err := windows.CreateFile(p, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
			windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
		if err != nil {
			return err
		}
		defer windows.CloseHandle(h)
		buf := make([]byte, 24)
		binary.LittleEndian.PutUint32(buf, 0x00000123)
		buf[8] = 1 // non-zero GUID
		// Synchronous DeviceIoControl writes lpBytesReturned even with no output.
		var n uint32
		return windows.DeviceIoControl(h, code, &buf[0], uint32(len(buf)), nil, 0, &n, nil)
	}
	require.NoError(t, setReparsePoint(windows.FSCTL_SET_REPARSE_POINT))
	// Runs after the handles are closed; TempDir may not delete unknown tags.
	t.Cleanup(func() { require.NoError(t, setReparsePoint(windows.FSCTL_DELETE_REPARSE_POINT)) })
	fi, err := os.Lstat(file)
	require.NoError(t, err)
	require.NotZero(t, fi.Mode()&os.ModeIrregular, "os.Lstat must report the test file as irregular")

	_, cleanup, err = (&subpath{}).PrepareSafeSubpath(Subpath{VolumePath: base, Path: file})
	require.NotNil(t, cleanup)
	t.Cleanup(cleanup)
	require.ErrorContains(t, err, "unsupported reparse point")
}

func TestPrepareSafeSubpathRejectsWritableLink(t *testing.T) {
	// A link already open for writing could be retargeted after validation,
	// so it must fail with a sharing violation instead of being followed.
	base := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(base, "dir"), 0755))
	link := filepath.Join(base, "l")
	mklink(t, "/D", link, filepath.Join(base, "dir"))
	p, err := windows.UTF16PtrFromString(link)
	require.NoError(t, err)
	writer, err := windows.CreateFile(p, windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	require.NoError(t, err)
	defer windows.CloseHandle(writer)

	_, cleanup, err := (&subpath{}).PrepareSafeSubpath(Subpath{VolumePath: base, Path: link})
	t.Cleanup(cleanup)
	require.ErrorIs(t, err, windows.STATUS_SHARING_VIOLATION)
}

func encodeReparsePoint(tag, flags uint32, target string) []byte {
	name := utf16.Encode([]rune(target))
	pathBuffer := 16
	if tag == windows.IO_REPARSE_TAG_SYMLINK {
		pathBuffer = 20
	}
	// FSCTL_SET_REPARSE_POINT needs the data length, and the print name, here
	// empty, after the NUL-terminated substitute name.
	b := make([]byte, pathBuffer+2*len(name)+4)
	binary.LittleEndian.PutUint32(b, tag)
	binary.LittleEndian.PutUint16(b[4:], uint16(len(b)-8))
	binary.LittleEndian.PutUint16(b[10:], uint16(2*len(name)))
	binary.LittleEndian.PutUint16(b[12:], uint16(2*len(name)+2))
	if tag == windows.IO_REPARSE_TAG_SYMLINK {
		binary.LittleEndian.PutUint32(b[16:], flags)
	}
	for i, c := range name {
		binary.LittleEndian.PutUint16(b[pathBuffer+2*i:], c)
	}
	return b
}

func FuzzDecodeReparsePoint(f *testing.F) {
	f.Add(encodeReparsePoint(windows.IO_REPARSE_TAG_SYMLINK, symlinkFlagRelative, `..\dir`))
	f.Add(encodeReparsePoint(windows.IO_REPARSE_TAG_MOUNT_POINT, 0, `\??\C:\dir`))
	f.Fuzz(func(t *testing.T, b []byte) {
		_, _, _ = decodeReparsePoint(b) // must not panic
	})
}

func TestDecodeReparsePoint(t *testing.T) {
	target, relative, err := decodeReparsePoint(encodeReparsePoint(windows.IO_REPARSE_TAG_SYMLINK, symlinkFlagRelative, `..\dir`))
	require.NoError(t, err)
	require.Equal(t, `..\dir`, target)
	require.True(t, relative)

	target, relative, err = decodeReparsePoint(encodeReparsePoint(windows.IO_REPARSE_TAG_MOUNT_POINT, 0, `\??\C:\dir`))
	require.NoError(t, err)
	require.Equal(t, `\??\C:\dir`, target)
	require.False(t, relative)

	_, _, err = decodeReparsePoint(encodeReparsePoint(0x80000017, 0, "x"))
	require.ErrorContains(t, err, "unsupported reparse tag")

	b := encodeReparsePoint(windows.IO_REPARSE_TAG_SYMLINK, 0, "x")
	_, _, err = decodeReparsePoint(b[:19])
	require.ErrorContains(t, err, "truncated")
	binary.LittleEndian.PutUint16(b[8:], 0xFFFF)
	_, _, err = decodeReparsePoint(b)
	require.ErrorContains(t, err, "truncated")
}

func TestParseLinkTarget(t *testing.T) {
	// Joined to the link's directory, most of these would pass checkLocal,
	// but none of them is relative to it.
	for _, target := range []string{"", `\foo`, `/foo`, `c:\foo`, `\\127.0.0.1\share`} {
		b := encodeReparsePoint(windows.IO_REPARSE_TAG_SYMLINK, symlinkFlagRelative, target)
		_, err := parseLinkTarget(b, "dir", nil)
		require.ErrorContains(t, err, "unsupported relative target", "target %q", target)
	}
}
