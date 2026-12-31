package mirror

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"k8s.io/klog/v2"
)

// When a primary loses the other half, the kernel starts a program on the node, outside of every container, and goes by
// its exit code. That program is this one again, copied to the node under this name. It asks the agent over a socket.
const (
	Helper = "fence"
	socket = "fence.sock"
	knob   = "/sys/module/drbd/parameters/usermode_helper"

	peerIsOutdated = 4 // DRBD's word for: go on, the other half is out of date
	noAnswer       = 1 // and writes stay held
)

// Install puts the helper where the kernel finds it, and tells the kernel. The two paths are one directory, as this
// program and as the node sees it.
func Install(here, onNode string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	from, err := os.Open(self)
	if err != nil {
		return err
	}
	defer from.Close()
	// Renamed, for the one that is there may be running.
	path := filepath.Join(here, Helper)
	to, err := os.OpenFile(path+".new", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err = io.Copy(to, from); err != nil {
		to.Close()
		return err
	}
	if err := to.Close(); err != nil {
		return err
	}
	if err := os.Rename(path+".new", path); err != nil {
		return err
	}
	return os.WriteFile(knob, []byte(filepath.Join(onNode, Helper)), 0o644)
}

// Answer answers the helper until the context ends.
func (a *Agent) Answer(ctx context.Context, directory string) error {
	path := filepath.Join(directory, socket)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	defer context.AfterFunc(ctx, func() { listener.Close() })()
	for {
		caller, err := listener.Accept()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		go func() {
			defer caller.Close()
			caller.SetDeadline(time.Now().Add(10 * time.Second))
			name, err := bufio.NewReader(caller).ReadString('\n')
			if err != nil {
				return
			}
			ctx, stop := context.WithTimeout(ctx, 8*time.Second)
			defer stop()
			yes, err := a.Ask(ctx, strings.TrimSpace(name))
			switch {
			case err != nil:
				klog.Warningf("%s asks whether it may go on alone, and there is no answer: %v", strings.TrimSpace(name), err)
			case yes:
				fmt.Fprintln(caller, "yes")
			default:
				fmt.Fprintln(caller, "no")
			}
		}()
	}
}

// Help is the helper: it is called with one of DRBD's events and a mirror's name, and gives the exit code. While there
// is no answer it asks again, and the kernel holds the writes.
func Help(directory string, args []string, patience time.Duration) int {
	if len(args) != 2 || args[0] != "fence-peer" {
		return 0 // the other events need nothing
	}
	for end := time.Now().Add(patience); time.Now().Before(end); time.Sleep(300 * time.Millisecond) {
		switch once(filepath.Join(directory, socket), args[1]) {
		case "yes":
			return peerIsOutdated
		case "no":
			return noAnswer
		}
	}
	return noAnswer
}

func once(path, name string) string {
	agent, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		return ""
	}
	defer agent.Close()
	agent.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := fmt.Fprintln(agent, name); err != nil {
		return ""
	}
	answer, _ := bufio.NewReader(agent).ReadString('\n')
	return strings.TrimSpace(answer)
}
