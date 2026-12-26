package fake

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sync"

	"github.com/Alafedoyinsola/virtax-csi/internal/host"
)

// Machine is the inside of a machine without a kernel: it notes what would be mounted where.
type Machine struct {
	Virtax *Virtax
	Name   string
	mu     sync.Mutex
	mounts map[string]string
	Did    []string
}

func (m *Machine) note(format string, args ...any) {
	m.Did = append(m.Did, fmt.Sprintf(format, args...))
}

// Device finds a disk by its serial number, cut off where virtio cuts it.
func (m *Machine) Device(ctx context.Context, serial string) (string, error) {
	m.Virtax.mu.Lock()
	defer m.Virtax.mu.Unlock()
	for _, one := range m.Virtax.machines {
		for at, device := range one.GetShape().GetDevices() {
			name := device.GetBlock().GetName()
			if one.GetName() == m.Name && name != "" && name[:min(len(name), 20)] == serial {
				return fmt.Sprintf("/dev/vd%c", 'a'+at), nil
			}
		}
	}
	return "", fmt.Errorf("no disk %s", serial)
}

// Mounted is the device at a path.
func (m *Machine) Mounted(path string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mounts[path], nil
}

// Same are the other paths of the device at a path.
func (m *Machine) Same(path string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var others []string
	for other, device := range m.mounts {
		if other != path && device == m.mounts[path] {
			others = append(others, other)
		}
	}
	return others, nil
}

func (m *Machine) put(from, to string, options []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mounts == nil {
		m.mounts = map[string]string{}
	}
	if real := m.mounts[from]; real != "" {
		from = real
	}
	m.mounts[to] = from
	m.note("mount %s %v", to, slices.Clone(options))
	return nil
}

// Format mounts.
func (m *Machine) Format(device, path, _ string, options []string) error {
	return m.put(device, path, options)
}

// Grow does nothing.
func (m *Machine) Grow(device, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.note("grow %s", device)
	return nil
}

// Bind mounts, and makes the path as the real one does.
func (m *Machine) Bind(from, to string, _ bool, options []string) error {
	if err := os.MkdirAll(to, 0o750); err != nil {
		return err
	}
	return m.put(from, to, options)
}

// Unmount forgets the path.
func (m *Machine) Unmount(path string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.mounts, path)
	m.note("unmount %s", path)
	return nil
}

// Remove forgets the path and removes it.
func (m *Machine) Remove(path string) error {
	if err := m.Unmount(path); err != nil {
		return err
	}
	m.mu.Lock()
	m.note("remove %s", path)
	m.mu.Unlock()
	return os.RemoveAll(path)
}

// Usage makes numbers up.
func (m *Machine) Usage(string) (host.Usage, error) {
	return host.Usage{Bytes: 100, Used: 40, Free: 60, Files: 10, FilesUsed: 1, FilesFree: 9}, nil
}
