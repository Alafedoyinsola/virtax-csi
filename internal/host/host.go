// Package host is what the node half of the driver does to the machine it runs in.
package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"k8s.io/mount-utils"
	"k8s.io/utils/exec"
)

// Usage is how full a volume is.
type Usage struct{ Bytes, Used, Free, Files, FilesUsed, FilesFree int64 }

// Host does the real work, as root in a virtax machine.
type Host struct{ mounter *mount.SafeFormatAndMount }

// New is the machine this process runs in.
func New() *Host { return &Host{mounter: mount.NewSafeFormatAndMount(mount.New(""), exec.New())} }

// Device is the node in /dev of the disk with this serial number. It waits: virtax agrees to plug a disk in before
// the machine sees it. A virtax machine runs no udev, so there is no /dev/disk/by-id to look in.
func (h *Host) Device(ctx context.Context, serial string) (string, error) {
	for {
		numbers, err := filepath.Glob("/sys/block/vd*/serial")
		if err != nil {
			return "", err
		}
		for _, file := range numbers {
			// A disk may leave between the two calls: then it is not the one looked for.
			if number, err := os.ReadFile(file); err == nil && strings.TrimSpace(string(number)) == serial {
				device := filepath.Join("/dev", filepath.Base(filepath.Dir(file)))
				if _, err := os.Stat(device); err == nil {
					return device, nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("the machine has no disk with the serial number %s: %w", serial, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Mounted is the device mounted at a path, or "".
func (h *Host) Mounted(path string) (string, error) {
	points, err := h.mounter.List()
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	// The last one is on top.
	device := ""
	for _, point := range points {
		if point.Path == path {
			device = point.Device
		}
	}
	return device, nil
}

// Same are the other paths that show what is mounted at a path: the file system's root, or the device's file.
func (h *Host) Same(path string) ([]string, error) {
	mounts, err := mount.ParseMountInfo("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	return same(mounts, path), nil
}

func same(mounts []mount.MountInfo, path string) []string {
	at := -1
	for n, one := range mounts {
		if one.MountPoint == path {
			at = n
		}
	}
	var others []string
	for _, one := range mounts {
		if at >= 0 && one.MountPoint != path &&
			one.Major == mounts[at].Major && one.Minor == mounts[at].Minor && one.Root == mounts[at].Root {
			others = append(others, one.MountPoint)
		}
	}
	return others
}

// Format mounts the disk. It makes a file system only on a disk that holds nothing at all.
func (h *Host) Format(device, path, fileSystem string, options []string) error {
	if err := os.MkdirAll(path, 0o750); err != nil {
		return err
	}
	if err := h.mounter.FormatAndMount(device, path, fileSystem, options); err != nil {
		return err
	}
	return h.Grow(device, path)
}

// Grow makes the file system as large as its disk.
func (h *Host) Grow(device, path string) error {
	resizer := mount.NewResizeFs(h.mounter.Exec)
	needs, err := resizer.NeedResize(device, path)
	if err != nil || !needs {
		return err
	}
	_, err = resizer.Resize(device, path)
	return err
}

// Bind shows a directory or a device at another path too.
func (h *Host) Bind(from, to string, device bool, options []string) error {
	if device {
		if err := os.MkdirAll(filepath.Dir(to), 0o750); err != nil {
			return err
		}
		file, err := os.OpenFile(to, os.O_CREATE, 0o640)
		if err != nil {
			return err
		}
		if err := file.Close(); err != nil {
			return err
		}
	} else if err := os.MkdirAll(to, 0o750); err != nil {
		return err
	}
	return h.mounter.Mount(from, to, "", append([]string{"bind"}, options...))
}

// Unmount takes everything off a path. The kernel has written the file system out when it returns.
func (h *Host) Unmount(path string) error {
	for {
		device, err := h.Mounted(path)
		if err != nil || device == "" {
			return err
		}
		if err := h.mounter.Unmount(path); err != nil {
			return err
		}
	}
}

// Remove takes the mounts off a path and then the path itself.
func (h *Host) Remove(path string) error {
	if err := h.Unmount(path); err != nil {
		return err
	}
	// Not RemoveAll: if something is mounted there after all, its files must stay.
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Usage of the file system at a path, or the size of the device there. It fails with os.ErrNotExist when nothing is.
func (h *Host) Usage(path string) (Usage, error) {
	info, err := os.Stat(path)
	if err != nil {
		return Usage{}, err
	}
	if info.Mode()&os.ModeDevice != 0 {
		file, err := os.Open(path)
		if err != nil {
			return Usage{}, err
		}
		defer file.Close()
		size, err := file.Seek(0, 2)
		return Usage{Bytes: size}, err
	}
	var has unix.Statfs_t
	if err := unix.Statfs(path, &has); err != nil {
		return Usage{}, err
	}
	block := int64(has.Bsize)
	return Usage{
		Bytes: int64(has.Blocks) * block, Used: int64(has.Blocks-has.Bfree) * block, Free: int64(has.Bavail) * block,
		Files: int64(has.Files), FilesUsed: int64(has.Files - has.Ffree), FilesFree: int64(has.Ffree),
	}, nil
}
