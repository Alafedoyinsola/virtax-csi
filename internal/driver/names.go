package driver

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/Alafedoyinsola/virtax-csi/internal/pb/machine"
)

// What the driver writes on the disks it makes, besides virtax.LabelCluster. It keeps no state of its own: these labels
// are all of it.
const (
	labelKind   = "csi.virtax.dev/kind"   // volume or snapshot
	labelKey    = "csi.virtax.dev/key"    // stands for the name CSI gave, which finds the disk again after a crash
	labelSource = "csi.virtax.dev/source" // the disk it was copied from
	labelSize   = "csi.virtax.dev/size"   // the bytes asked for, which a copy may not have yet
	labelMirror = "csi.virtax.dev/mirror" // the mirror that a half belongs to

	kindVolume   = "volume"
	kindSnapshot = "snapshot"
	kindHalf     = "half" // of a mirrored volume

	diskPrefix    = "dsk_"
	machinePrefix = "mch_"

	// SerialKey is where the publish context has the serial number the node finds the disk by.
	SerialKey = "serial"
	// A virtio disk's serial number has 20 bytes, and virtax cuts a longer name off without a word.
	longestSerial = 20
)

// key stands for a CSI name, which may have characters and a length a label should not have.
func key(cluster, kind, name string) string {
	sum := sha256.Sum256([]byte(cluster + "\x00" + kind + "\x00" + name))
	return hex.EncodeToString(sum[:20])
}

// Serial is the name a disk is plugged in under, which is its serial number inside the machine. An id without its
// prefix is exactly as long as a serial number can be. The whole id is not: cut off, two disks could look the same.
func Serial(disk string) string {
	name := strings.TrimPrefix(disk, diskPrefix)
	if len(name) > longestSerial {
		sum := sha256.Sum256([]byte(name))
		return hex.EncodeToString(sum[:longestSerial/2])
	}
	return name
}

func isDisk(id string) bool { return strings.HasPrefix(id, diskPrefix) && len(id) > len(diskPrefix) }

// shown is a name for people to read in vx disk list.
func shown(name string) string {
	clean := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '-'
	}, name)
	return clean[:min(len(clean), 63)]
}

func described(name string, labels map[string]string) *machine.Described {
	name = shown(name)
	return &machine.Described{Name: &name, Labels: &machine.Labels{Labels: labels}}
}

// blocks are the disks a machine has, by the names it has them under.
func blocks(shape *machine.Shape) map[string]string {
	found := map[string]string{}
	for _, device := range shape.GetDevices() {
		if block := device.GetBlock(); block != nil {
			found[block.GetName()] = block.GetDisk()
		}
	}
	return found
}
