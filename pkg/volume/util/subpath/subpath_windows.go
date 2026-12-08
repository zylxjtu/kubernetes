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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
	"k8s.io/klog/v2"
	"k8s.io/mount-utils"
)

const (
	maxLinks = 255
	// SYMLINK_FLAG_RELATIVE from ntifs.h, not exported by x/sys/windows.
	symlinkFlagRelative = 1
	// Reparse tags with this bit redirect to another name, like links do.
	// See IsReparseTagNameSurrogate in winnt.h.
	nameSurrogate = 0x20000000
	// From winnt.h; os.Lstat treats these as regular files and sockets.
	reparseTagDedup  = 0x80000013
	reparseTagAFUnix = 0x80000023
)

type subpath struct{}

// New returns a subpath.Interface for the current system
func New(mount.Interface) Interface {
	return &subpath{}
}

// PrepareSafeSubpath resolves the subpath without letting Windows follow any
// link inside the volume, and creates missing directories. The returned path
// has no links below the volume root, and its components stay open until
// cleanupAction runs, so they cannot be renamed or deleted before the runtime
// opens the path. An empty last component can still be turned into a link in
// that time; see openAt.
func (sp *subpath) PrepareSafeSubpath(subPath Subpath) (string, func(), error) {
	path, handles, err := resolveSubpath(subPath.VolumePath, subPath.Path)
	return path, func() { closeHandles(handles) }, err
}

// No bind-mounts for subpaths are necessary on Windows
func (sp *subpath) CleanSubPaths(podDir string, volumeName string) error {
	return nil
}

// SafeMakeDir creates subdir within base without following links that escape it.
func (sp *subpath) SafeMakeDir(subdir string, base string, perm os.FileMode) error {
	path, handles, err := resolveSubpath(base, filepath.Join(base, subdir))
	defer closeHandles(handles)
	if err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%q is not a directory", path)
	}
	return nil
}

// resolveSubpath opens each component of hostPath relative to its parent
// handle, never following a reparse point. A link's target is validated as
// text and walked again from the volume root, so an attacker-controlled
// target is never opened by name; doing so could reach a remote share and
// leak the node's credentials. The volume root itself is trusted and may be
// a link, e.g. to a CSI staging mount point.
// Callers must close the returned handles, even on error.
func resolveSubpath(volumePath, hostPath string) (string, []windows.Handle, error) {
	rel, err := filepath.Rel(volumePath, hostPath)
	if err == nil {
		err = checkLocal(rel)
	}
	if err != nil {
		return "", nil, fmt.Errorf("invalid subpath %q in volume %q: %w", hostPath, volumePath, err)
	}
	root, err := openVolume(volumePath)
	if err != nil {
		return "", nil, fmt.Errorf("cannot open volume %q: %w", volumePath, err)
	}
	handles := []windows.Handle{root}
	// Absolute link targets always have a drive, but the volume path may not:
	// the default root dir is \var\lib\kubelet. Abs adds the current drive,
	// the same one openVolume used.
	base, err := filepath.Abs(volumePath)
	if err != nil {
		return "", handles, fmt.Errorf("cannot make volume path %q absolute: %w", volumePath, err)
	}
	// Absolute link targets may name the volume by either path.
	bases := []string{base}
	if evaluated, err := filepath.EvalSymlinks(base); err == nil {
		bases = append(bases, evaluated)
	} else {
		// Not fatal: without the alias, links naming it are rejected, not followed.
		klog.V(4).InfoS("Cannot resolve volume path; absolute links must name it directly", "path", volumePath, "err", err)
	}

	var resolved []string
	parent := root
	pending := strings.Split(rel, `\`)
	for links := 0; len(pending) > 0; {
		name := pending[0]
		pending = pending[1:]
		if name == "." {
			continue
		}
		path := filepath.Join(volumePath, filepath.Join(resolved...), name)
		h, info, err := openAt(parent, name)
		if err != nil {
			return "", handles, fmt.Errorf("cannot open %q: %w", path, err)
		}
		handles = append(handles, h)
		if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			switch tag := info.ReparseTag; {
			case tag&nameSurrogate != 0:
				if links++; links > maxLinks {
					return "", handles, fmt.Errorf("too many links in subpath %q", hostPath)
				}
				target, err := linkTarget(h, filepath.Join(resolved...), bases)
				if err != nil {
					return "", handles, fmt.Errorf("unsafe link %q: %w", path, err)
				}
				// The target is walked again from the root, so only the handles
				// on that walk protect the returned path.
				closeHandles(handles[1:])
				handles = handles[:1]
				pending = append(strings.Split(target, `\`), pending...)
				resolved, parent = nil, root
				continue
			case tag == reparseTagDedup, tag == reparseTagAFUnix:
				// Regular files and sockets to os.Lstat; nothing to resolve.
			default:
				// os.Lstat reports these as irregular. Cloud, HSM and similar
				// files may be recalled from remote storage when opened.
				return "", handles, fmt.Errorf("%q is an unsupported reparse point with tag %#x", path, tag)
			}
		}
		if len(pending) > 0 && info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
			return "", handles, fmt.Errorf("%q is not a directory", path)
		}
		resolved, parent = append(resolved, name), h
	}
	return filepath.Join(volumePath, filepath.Join(resolved...)), handles, nil
}

// checkLocal rejects paths that escape their base, or that Win32 would
// reinterpret when the runtime opens the returned path by name: reserved
// device names, streams, and trailing dots or spaces.
func checkLocal(rel string) error {
	if !filepath.IsLocal(rel) {
		return fmt.Errorf("%q is not a local path", rel)
	}
	for _, name := range strings.Split(rel, `\`) {
		if name != "." && strings.TrimRight(name, ". ") != name {
			return fmt.Errorf("ambiguous path component %q", name)
		}
	}
	return nil
}

// No bind-mounts for subpaths are necessary on Windows
func (sp *subpath) CleanContainerSubPaths(podDir string, containerName string) error {
	return nil
}

// openVolume opens the trusted volume root, following links so that a mount
// point yields the mounted volume rather than the directory it is mounted on.
func openVolume(path string) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return windows.CreateFile(p, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
}

// fileAttributeTagInfo is FILE_ATTRIBUTE_TAG_INFO, not exported by x/sys/windows.
type fileAttributeTagInfo struct {
	FileAttributes uint32
	ReparseTag     uint32
}

// openAt opens name in parent without following a reparse point, creating a
// directory if it does not exist. Sharing only reads keeps the entry from
// being renamed or deleted while the handle is open, but not from becoming a
// link: share modes do not apply to opens for attribute access only, and
// FSCTL_SET_REPARSE_POINT needs only FILE_WRITE_ATTRIBUTES. Only an empty
// directory or empty file can become a symlink or junction, and each component
// resolveSubpath keeps open contains the next, so only the last is exposed.
func openAt(parent windows.Handle, name string) (windows.Handle, *fileAttributeTagInfo, error) {
	h, err := ntCreateFile(parent, name, windows.FILE_OPEN, 0)
	if err == windows.STATUS_OBJECT_NAME_NOT_FOUND {
		h, err = ntCreateFile(parent, name, windows.FILE_CREATE, windows.FILE_DIRECTORY_FILE)
		if err == windows.STATUS_OBJECT_NAME_COLLISION {
			// Created concurrently, e.g. by another pod sharing the volume.
			// Open it like any existing entry; the caller validates it.
			h, err = ntCreateFile(parent, name, windows.FILE_OPEN, 0)
		}
	}
	if err != nil {
		return windows.InvalidHandle, nil, err
	}
	var info fileAttributeTagInfo
	if err := windows.GetFileInformationByHandleEx(h, windows.FileAttributeTagInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(h)
		return windows.InvalidHandle, nil, err
	}
	return h, &info, nil
}

func ntCreateFile(parent windows.Handle, name string, disposition, options uint32) (windows.Handle, error) {
	objectName, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return windows.InvalidHandle, err
	}
	attrs := &windows.OBJECT_ATTRIBUTES{
		Length:        uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})),
		RootDirectory: parent,
		ObjectName:    objectName,
		Attributes:    windows.OBJ_CASE_INSENSITIVE,
	}
	var h windows.Handle
	err = windows.NtCreateFile(&h, windows.FILE_GENERIC_READ, attrs, &windows.IO_STATUS_BLOCK{}, nil,
		windows.FILE_ATTRIBUTE_NORMAL, windows.FILE_SHARE_READ, disposition,
		options|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_OPEN_FOR_BACKUP_INTENT|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	return h, err
}

// linkTarget returns the target of the open link h relative to the volume
// root; see parseLinkTarget. The data is read from h because os.Readlink
// reopens the link and may open its target.
func linkTarget(h windows.Handle, parent string, bases []string) (string, error) {
	buf := make([]byte, windows.MAXIMUM_REPARSE_DATA_BUFFER_SIZE)
	var n uint32
	if err := windows.DeviceIoControl(h, windows.FSCTL_GET_REPARSE_POINT, nil, 0, &buf[0], uint32(len(buf)), &n, nil); err != nil {
		return "", err
	}
	return parseLinkTarget(buf[:n], parent, bases)
}

// parseLinkTarget returns the target of a symlink or junction
// REPARSE_DATA_BUFFER relative to the volume root, given the link's directory
// relative to it. Only relative targets and local drive paths are allowed, so
// UNC, device and volume GUID targets are rejected in any letter case.
func parseLinkTarget(b []byte, parent string, bases []string) (string, error) {
	target, relative, err := decodeReparsePoint(b)
	if err != nil {
		return "", err
	}
	if relative {
		if target == "" || filepath.VolumeName(target) != "" || os.IsPathSeparator(target[0]) {
			return "", fmt.Errorf("unsupported relative target %q", target)
		}
		rel := filepath.Join(parent, target)
		return rel, checkLocal(rel)
	}
	abs, ok := strings.CutPrefix(target, `\??\`)
	if !ok || len(filepath.VolumeName(abs)) != 2 || !filepath.IsAbs(abs) {
		return "", fmt.Errorf("target %q is not a local path", target)
	}
	for _, base := range bases {
		if rel, err := filepath.Rel(base, abs); err == nil && checkLocal(rel) == nil {
			return rel, nil
		}
	}
	return "", fmt.Errorf("target %q is outside the volume", abs)
}

// decodeReparsePoint returns the substitute name of a symlink or junction
// REPARSE_DATA_BUFFER, and whether it is relative to the link's directory.
func decodeReparsePoint(b []byte) (string, bool, error) {
	if len(b) < 20 {
		return "", false, errors.New("truncated reparse data")
	}
	pathBuffer, relative := 16, false
	switch tag := binary.LittleEndian.Uint32(b); tag {
	case windows.IO_REPARSE_TAG_MOUNT_POINT:
	case windows.IO_REPARSE_TAG_SYMLINK:
		pathBuffer = 20
		relative = binary.LittleEndian.Uint32(b[16:])&symlinkFlagRelative != 0
	default:
		return "", false, fmt.Errorf("unsupported reparse tag %#x", tag)
	}
	start := pathBuffer + int(binary.LittleEndian.Uint16(b[8:]))
	end := start + int(binary.LittleEndian.Uint16(b[10:]))
	if end > len(b) {
		return "", false, errors.New("truncated reparse data")
	}
	name := make([]uint16, (end-start)/2)
	for i := range name {
		name[i] = binary.LittleEndian.Uint16(b[start+2*i:])
	}
	return string(utf16.Decode(name)), relative, nil
}

func closeHandles(handles []windows.Handle) {
	for _, h := range handles {
		windows.CloseHandle(h)
	}
}
