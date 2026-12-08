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

package kubelet

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/ktesting"
	kubecontainer "k8s.io/kubernetes/pkg/kubelet/container"
	"k8s.io/kubernetes/pkg/volume/util/hostutil"
	"k8s.io/kubernetes/pkg/volume/util/subpath"
)

func TestMakeMountsWindows(t *testing.T) {
	logger, _ := ktesting.NewTestContext(t)
	// TODO: remove skip once the failing test has been fixed.
	t.Skip("Skip failing test on Windows.")
	container := v1.Container{
		VolumeMounts: []v1.VolumeMount{
			{
				MountPath: "c:/etc/hosts",
				Name:      "disk",
				ReadOnly:  false,
			},
			{
				MountPath: "c:/mnt/path3",
				Name:      "disk",
				ReadOnly:  true,
			},
			{
				MountPath: "c:/mnt/path4",
				Name:      "disk4",
				ReadOnly:  false,
			},
			{
				MountPath: "c:/mnt/path5",
				Name:      "disk5",
				ReadOnly:  false,
			},
			{
				MountPath: `\mnt\path6`,
				Name:      "disk6",
				ReadOnly:  false,
			},
			{
				MountPath: `/mnt/path7`,
				Name:      "disk7",
				ReadOnly:  false,
			},
			{
				MountPath: `\\.\pipe\pipe1`,
				Name:      "pipe1",
				ReadOnly:  false,
			},
		},
	}

	podVolumes := kubecontainer.VolumeMap{
		"disk":  kubecontainer.VolumeInfo{Mounter: &stubVolume{path: "c:/mnt/disk"}},
		"disk4": kubecontainer.VolumeInfo{Mounter: &stubVolume{path: "c:/mnt/host"}},
		"disk5": kubecontainer.VolumeInfo{Mounter: &stubVolume{path: "c:/var/lib/kubelet/podID/volumes/empty/disk5"}},
		"disk6": kubecontainer.VolumeInfo{Mounter: &stubVolume{path: `/mnt/disk6`}},
		"disk7": kubecontainer.VolumeInfo{Mounter: &stubVolume{path: `\mnt\disk7`}},
		"pipe1": kubecontainer.VolumeInfo{Mounter: &stubVolume{path: `\\.\pipe\pipe1`}},
	}

	pod := v1.Pod{
		Spec: v1.PodSpec{
			HostNetwork: true,
		},
	}

	fhu := hostutil.NewFakeHostUtil(nil)
	fsp := &subpath.FakeSubpath{}
	podDir, err := os.MkdirTemp("", "test-rotate-logs")
	require.NoError(t, err)
	defer os.RemoveAll(podDir)
	mounts, _, err := makeMounts(logger, &pod, podDir, &container, "fakepodname", "", []string{""}, podVolumes, fhu, fsp, nil, false, nil)
	require.NoError(t, err)

	expectedMounts := []kubecontainer.Mount{
		{
			Name:           "disk",
			ContainerPath:  "c:/etc/hosts",
			HostPath:       "c:/mnt/disk",
			ReadOnly:       false,
			SELinuxRelabel: false,
		},
		{
			Name:           "disk",
			ContainerPath:  "c:/mnt/path3",
			HostPath:       "c:/mnt/disk",
			ReadOnly:       true,
			SELinuxRelabel: false,
		},
		{
			Name:           "disk4",
			ContainerPath:  "c:/mnt/path4",
			HostPath:       "c:/mnt/host",
			ReadOnly:       false,
			SELinuxRelabel: false,
		},
		{
			Name:           "disk5",
			ContainerPath:  "c:/mnt/path5",
			HostPath:       "c:/var/lib/kubelet/podID/volumes/empty/disk5",
			ReadOnly:       false,
			SELinuxRelabel: false,
		},
		{
			Name:           "disk6",
			ContainerPath:  `c:\mnt\path6`,
			HostPath:       `c:/mnt/disk6`,
			ReadOnly:       false,
			SELinuxRelabel: false,
		},
		{
			Name:           "disk7",
			ContainerPath:  `c:/mnt/path7`,
			HostPath:       `c:\mnt\disk7`,
			ReadOnly:       false,
			SELinuxRelabel: false,
		},
		{
			Name:           "pipe1",
			ContainerPath:  `\\.\pipe\pipe1`,
			HostPath:       `\\.\pipe\pipe1`,
			ReadOnly:       false,
			SELinuxRelabel: false,
		},
		{
			Name:           "k8s-managed-etc-hosts",
			ContainerPath:  `C:\Windows\System32\drivers\etc\hosts`,
			HostPath:       filepath.Join(podDir, "etc-hosts"),
			ReadOnly:       false,
			SELinuxRelabel: true,
		},
	}
	assert.Equal(t, expectedMounts, mounts, "mounts of container %+v", container)
}

type subpathStatHostUtil struct {
	hostutil.HostUtils
	statCalled bool
}

func (hu *subpathStatHostUtil) PathExists(path string) (bool, error) {
	hu.statCalled = true
	return false, fmt.Errorf("unexpected subpath existence check on %q", path)
}

func TestMakeMountsWindowsSubpath(t *testing.T) {
	for _, test := range []struct {
		name      string
		file      bool
		link      string // makes the subpath's parent a link to this target
		wantError string
	}{
		{name: "missing directory"},
		{name: "existing file", file: true},
		{name: "UNC link", link: `\\127.0.0.1\share`, wantError: "failed to prepare subPath"},
	} {
		t.Run(test.name, func(t *testing.T) {
			logger, _ := ktesting.NewTestContext(t)
			base := t.TempDir()
			sub := filepath.Join("nested", "subpath")
			if test.file {
				require.NoError(t, os.Mkdir(filepath.Join(base, "nested"), 0755))
				require.NoError(t, os.WriteFile(filepath.Join(base, sub), nil, 0644))
			}
			if test.link != "" {
				// Unlike os.Symlink, mklink does not stat the target, so the
				// share is never contacted.
				out, err := exec.Command("cmd", "/c", "mklink", "/D", filepath.Join(base, "nested"), test.link).CombinedOutput()
				require.NoError(t, err, string(out))
			}
			hu := &subpathStatHostUtil{HostUtils: hostutil.NewHostUtil()}
			container := &v1.Container{
				Name: "test",
				VolumeMounts: []v1.VolumeMount{{
					Name: "disk", MountPath: `C:\mount`, SubPath: sub,
				}},
			}
			volumes := kubecontainer.VolumeMap{
				"disk": kubecontainer.VolumeInfo{Mounter: &stubVolume{path: base}},
			}
			mounts, cleanup, err := makeMounts(logger, &v1.Pod{}, t.TempDir(), container,
				"test", "", nil, volumes, hu, subpath.New(nil), nil, false, nil)
			require.NotNil(t, cleanup)
			defer cleanup()
			require.False(t, hu.statCalled, "existence must be checked only during safe traversal")
			if test.wantError != "" {
				require.ErrorContains(t, err, test.wantError)
				return
			}
			require.NoError(t, err)
			require.Len(t, mounts, 1)
			require.Equal(t, filepath.Join(base, sub), mounts[0].HostPath)
			info, err := os.Stat(mounts[0].HostPath)
			require.NoError(t, err)
			require.Equal(t, !test.file, info.IsDir())
		})
	}
}

type recordingSubpath struct {
	subpath.FakeSubpath
	prepared subpath.Subpath
}

func (sp *recordingSubpath) PrepareSafeSubpath(sub subpath.Subpath) (string, func(), error) {
	sp.prepared = sub
	return sp.FakeSubpath.PrepareSafeSubpath(sub)
}

func TestMakeMountsWindowsSubpathPathNormalization(t *testing.T) {
	for _, test := range []struct {
		name       string
		volumePath string
		wantVolume string
	}{
		{name: "no drive", volumePath: `\volumes\data`, wantVolume: `c:\volumes\data`},
		{name: "explicit drive", volumePath: `D:\volumes\data`, wantVolume: `D:\volumes\data`},
		{name: "UNC volume", volumePath: `\\server\share\volume`, wantVolume: `\\server\share\volume`},
	} {
		t.Run(test.name, func(t *testing.T) {
			logger, _ := ktesting.NewTestContext(t)
			sub := filepath.Join("nested", "subpath")
			container := &v1.Container{
				Name: "test",
				VolumeMounts: []v1.VolumeMount{{
					Name: "disk", MountPath: `C:\mount`, SubPath: sub,
				}},
			}
			volumes := kubecontainer.VolumeMap{
				"disk": kubecontainer.VolumeInfo{Mounter: &stubVolume{path: test.volumePath}},
			}
			sp := &recordingSubpath{}
			mounts, cleanup, err := makeMounts(logger, &v1.Pod{}, t.TempDir(), container,
				"test", "", nil, volumes, hostutil.NewHostUtil(), sp, nil, false, nil)
			require.NotNil(t, cleanup)
			defer cleanup()
			require.NoError(t, err)
			require.Equal(t, test.wantVolume, sp.prepared.VolumePath)
			require.Equal(t, filepath.Join(test.wantVolume, sub), sp.prepared.Path)
			require.Len(t, mounts, 1)
			require.Equal(t, sp.prepared.Path, mounts[0].HostPath, "must mount the same path that was prepared")
		})
	}
}
