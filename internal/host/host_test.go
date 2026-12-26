package host

import (
	"slices"
	"testing"

	"k8s.io/mount-utils"
)

func TestSameTellsAVolumeFromAPartOfItAndADeviceFromItsNeighbours(t *testing.T) {
	mounts := []mount.MountInfo{
		{Major: 0, Minor: 5, Root: "/", MountPoint: "/dev"},
		{Major: 254, Minor: 16, Root: "/", MountPoint: "/staging"},
		{Major: 254, Minor: 16, Root: "/", MountPoint: "/pod-1"},
		{Major: 254, Minor: 16, Root: "/part", MountPoint: "/subpath"},
		{Major: 254, Minor: 32, Root: "/", MountPoint: "/other"},
		{Major: 0, Minor: 5, Root: "/vdd", MountPoint: "/raw/device"},
		{Major: 0, Minor: 5, Root: "/vdd", MountPoint: "/raw-pod"},
		{Major: 0, Minor: 5, Root: "/vde", MountPoint: "/raw-other"},
	}
	for path, wanted := range map[string][]string{
		"/staging": {"/pod-1"}, "/raw/device": {"/raw-pod"}, "/other": nil, "/nothing": nil,
	} {
		if got := same(mounts, path); !slices.Equal(got, wanted) {
			t.Errorf("%s: %v", path, got)
		}
	}
}
