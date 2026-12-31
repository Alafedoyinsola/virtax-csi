package mirror

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
	"k8s.io/klog/v2"
)

// State is what the kernel says of a node's half, in DRBD's words.
type State struct {
	Up                                   bool
	Link, Role, PeerRole, Disk, PeerDisk string
	Held                                 bool // no write is confirmed until somebody has decided
}

// DRBD's words that are acted on.
const (
	primary    = "Primary"
	upToDate   = "UpToDate"
	consistent = "Consistent"
	blank      = "Inconsistent"
	diskless   = "Diskless"
	failed     = "Failed" // it is being let go, which takes a moment
	standAlone = "StandAlone"
)

// Linked reports whether the two halves talk to each other.
func (s State) Linked() bool {
	switch s.Link {
	case "", standAlone, "Disconnecting", "Unconnected", "Timeout", "BrokenPipe", "NetworkFailure", "ProtocolError", "TearDown", "WFConnection", "WFReportParams":
		return false
	}
	return s.Up
}

// Whole reports whether both halves have every confirmed write.
func (s State) Whole() bool { return s.Linked() && s.Disk == upToDate && s.PeerDisk == upToDate }

func (s State) String() string {
	if !s.Up {
		return "down"
	}
	text := s.Link + " " + s.Role + " " + s.Disk + "/" + s.PeerDisk
	if s.Held {
		text += ", writes held"
	}
	return text
}

// Kernel is DRBD on one node.
type Kernel interface {
	State(number int64) (State, error)
	// Configure says how the two halves are joined. Every other call needs it first, but for Down.
	Configure(m *Mirror, device string) error
	// Prepare makes a half all zeros, unless it has ever been in use.
	Prepare(ctx context.Context, m *Mirror, device string) error
	Do(ctx context.Context, m *Mirror, verb string, options ...string) error
	Down(ctx context.Context, m *Mirror) error
}

// Path is the device of a mirror, on the node where it is in use.
func Path(m *Mirror) string { return "/dev/drbd" + strconv.FormatInt(m.Spec.Number, 10) }

// Drive is DRBD 8.4, which is what Linux has, by its own tools.
type Drive struct {
	Files string // a directory for the configuration
	Node  string
}

var line = regexp.MustCompile(`(?m)^ *(\d+): cs:(\S+) ro:([^/ ]+)/(\S+) ds:([^/ ]+)/(\S+) . (\S)`)

func parse(text string, number int64) State {
	for _, found := range line.FindAllStringSubmatch(text, -1) {
		if found[1] == strconv.FormatInt(number, 10) {
			return State{Up: true, Link: found[2], Role: found[3], PeerRole: found[4], Disk: found[5], PeerDisk: found[6], Held: found[7] == "s"}
		}
	}
	return State{}
}

// State reads /proc/drbd, which never waits for anything.
func (d *Drive) State(number int64) (State, error) {
	text, err := os.ReadFile("/proc/drbd")
	if err != nil {
		return State{}, err
	}
	return parse(string(text), number), nil
}

func (d *Drive) file(m *Mirror) string { return filepath.Join(d.Files, m.Name+".conf") }

func configuration(m *Mirror, node, device string) string {
	var text strings.Builder
	fmt.Fprintf(&text, "global { usage-count no; }\nresource %s {\n", m.Name)
	text.WriteString("  net { protocol C; verify-alg crc32c; timeout 40; ping-int 5; ping-timeout 20; connect-int 5; }\n")
	// Without c-min-rate, a half is brought up to date at 250 KB/s while the other one is written to. The two rates before
	// it do not always count: a node that links up without its disk sends DRBD's defaults for them, and the other takes those.
	text.WriteString("  disk { fencing resource-and-stonith; on-io-error detach; c-plan-ahead 0; resync-rate 100M; c-min-rate 40M; }\n")
	for _, half := range m.Spec.Halves {
		on := "/dev/null" // the other node's name for its disk is its own affair
		if half.Node == node {
			on = device
		}
		fmt.Fprintf(&text, "  on %s { device %s minor %d; disk %s; meta-disk internal; address %s:%d; }\n",
			half.Node, Path(m), m.Spec.Number, on, m.Status.Halves[half.Node].Address, FirstPort+m.Spec.Number)
	}
	text.WriteString("}\n")
	return text.String()
}

// Configure writes the file the tools read.
func (d *Drive) Configure(m *Mirror, device string) error {
	text := []byte(configuration(m, d.Node, device))
	if has, err := os.ReadFile(d.file(m)); err == nil && bytes.Equal(has, text) {
		return nil
	}
	if err := os.MkdirAll(d.Files, 0o700); err != nil {
		return err
	}
	return os.WriteFile(d.file(m), text, 0o600)
}

func (d *Drive) run(ctx context.Context, tool string, args ...string) (string, error) {
	ctx, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	command := exec.CommandContext(ctx, tool, args...)
	command.Env = append(os.Environ(), "__DRBD_NODE__="+d.Node)
	command.Stdin = strings.NewReader(strings.Repeat("yes\n", 4))
	command.WaitDelay = time.Second
	said, err := command.CombinedOutput()
	if err != nil {
		err = fmt.Errorf("%s %s: %w: %s", tool, strings.Join(args, " "), err, strings.TrimSpace(string(said)))
	}
	return string(said), err
}

func (d *Drive) admin(ctx context.Context, m *Mirror, verb string) (string, error) {
	return d.run(ctx, "drbdadm", "-c", d.file(m), verb, m.Name)
}

// Do runs one of DRBD's commands. Those with options go to the kernel without the detour through the file.
func (d *Drive) Do(ctx context.Context, m *Mirror, verb string, options ...string) error {
	if len(options) > 0 {
		_, err := d.run(ctx, "drbdsetup", append([]string{verb, strconv.FormatInt(m.Spec.Number, 10)}, options...)...)
		return err
	}
	said, err := d.admin(ctx, m, verb)
	for line := range strings.Lines(said) {
		if strings.Contains(line, "Marked additional") { // what is copied again only because it was written to lately
			klog.Infof("%s, %s: %s", m.Name, verb, strings.TrimSpace(line))
		}
	}
	return err
}

// Down needs no file, so it also works for a mirror that is known no more.
func (d *Drive) Down(ctx context.Context, m *Mirror) error {
	_, err := d.run(ctx, "drbdsetup", "down", m.Name)
	return err
}

// neverUsed is DRBD's data on a half that was prepared and has not been joined with another one yet.
var neverUsed = regexp.MustCompile(`uuid \{\s*0x0000000000000004;`)

// Prepare asks the disk itself whether it may be made blank, and not only the object in Kubernetes: a backup that was
// restored without its status would say that nothing was ever done here.
func (d *Drive) Prepare(ctx context.Context, m *Mirror, device string) error {
	said, err := d.admin(ctx, m, "dump-md")
	if err == nil && neverUsed.MatchString(said) {
		return nil // an earlier try came this far
	}
	if err == nil || !strings.Contains(said, "No valid meta data found") {
		return fmt.Errorf("the half on %s is not made blank, for it has been in use: %s", device, strings.TrimSpace(said))
	}
	if err := zero(device); err != nil {
		return fmt.Errorf("making %s blank: %w", device, err)
	}
	return d.Do(ctx, m, "create-md")
}

// zero writes zeros over a whole device that nobody uses. A new virtax disk is not blank: it has a file system, and
// another one each time, so two of them are not the same.
func zero(device string) error {
	file, err := os.OpenFile(device, os.O_RDWR|unix.O_EXCL, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	size, err := file.Seek(0, 2)
	if err != nil {
		return err
	}
	if size == 0 {
		return errors.New("it has no size")
	}
	const blkZeroOut, step = 0x127f, 256 << 20
	for at := int64(0); at < size; at += step {
		span := [2]uint64{uint64(at), uint64(min(step, size-at))}
		if _, _, errno := unix.Syscall(unix.SYS_IOCTL, file.Fd(), blkZeroOut, uintptr(unsafe.Pointer(&span))); errno != 0 {
			return errno
		}
	}
	return file.Sync()
}
