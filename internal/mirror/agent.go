package mirror

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"
)

// Agent looks after the halves on one node: it brings them up, tells what it sees of the other half, answers the kernel
// when that asks whether it may go on alone, and gives up when the other half went on.
type Agent struct {
	Node    string
	Address string // where the other node's kernel reaches this one's
	Store   Store
	Kernel  Kernel
	// Device is the path of a virtax disk that is plugged into this node's machine.
	Device func(ctx context.Context, disk string) (string, error)
	Every  time.Duration
	mu     sync.Mutex
	busy   map[string]bool
	held   map[string]int
}

// Run looks again and again until the context ends.
func (a *Agent) Run(ctx context.Context) {
	for ctx.Err() == nil {
		if err := a.Look(ctx); err != nil && ctx.Err() == nil {
			klog.Errorf("looking after the mirrors: %v", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(a.Every):
		}
	}
}

// Look sees to every mirror with a half here. One that hangs does not keep the others waiting.
func (a *Agent) Look(ctx context.Context) error {
	all, err := a.Store.List(ctx)
	if err != nil {
		return err
	}
	for _, m := range all {
		if _, _, ok := m.Half(a.Node); !ok || !a.begin(m.Name) {
			continue
		}
		go func() {
			defer a.end(m.Name)
			ctx, stop := context.WithTimeout(ctx, time.Minute)
			defer stop()
			if err := a.Tend(ctx, m); err != nil {
				klog.Errorf("the half of %s: %v", m.Name, err)
			}
		}()
	}
	return nil
}

func (a *Agent) begin(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.busy[name] {
		return false
	}
	if a.busy == nil {
		a.busy = map[string]bool{}
	}
	a.busy[name] = true
	return true
}

func (a *Agent) end(name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.busy, name)
}

// say changes what this node says of its half.
func (a *Agent) say(ctx context.Context, name string, change func(m *Mirror, mine *Seen)) error {
	_, err := Change(ctx, a.Store, name, func(m *Mirror) error {
		mine := m.Status.Halves[a.Node]
		change(m, &mine)
		if m.Status.Halves == nil {
			m.Status.Halves = map[string]Seen{}
		}
		m.Status.Halves[a.Node] = mine
		return nil
	})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// Tend does the one next thing that a half needs.
func (a *Agent) Tend(ctx context.Context, m *Mirror) error {
	mine, other, ok := m.Half(a.Node)
	if !ok {
		return nil
	}
	state, err := a.Kernel.State(m.Spec.Number)
	if err != nil {
		return err
	}
	if m.Status.Removed {
		if state.Up {
			if err := a.Kernel.Down(ctx, m); err != nil {
				return err
			}
		}
		return a.say(ctx, m.Name, func(_ *Mirror, mine *Seen) { mine.Gone, mine.State = true, "let go" })
	}
	if err := a.say(ctx, m.Name, func(m *Mirror, mine *Seen) {
		mine.Address, mine.State = a.Address, state.String()
		mine.Failed = mine.Failed && state.Role == primary
		switch {
		case !m.Status.Made || state.Linked():
			mine.Lost = 0
		case m.Status.Alone == "":
			mine.Lost++ // each time, so that whoever decides sees that this node is alive
		default:
			mine.Lost = max(mine.Lost, 1)
		}
	}); err != nil {
		return err
	}
	device, err := a.Device(ctx, mine.Disk)
	if err != nil {
		return nil // it is not plugged in, yet or any more
	}
	if m.Status.Halves[a.Node].Address == "" || m.Status.Halves[other.Node].Address == "" {
		return nil
	}
	if err := a.Kernel.Configure(m, device); err != nil {
		return err
	}
	if !state.Up {
		return a.raise(ctx, m, other, device)
	}
	switch {
	case m.Status.Made && m.Status.Alone != a.Node && state.Disk == upToDate && state.PeerDisk == blank:
		// The other half is being copied from this one, or was until the link broke. It is of no use before that is done,
		// whatever was decided before.
		_, err := Change(ctx, a.Store, m.Name, func(m *Mirror) error { m.Status.Alone = ""; return m.Claim(a.Node) })
		return err
	case m.Status.Made && m.Status.Alone != other.Node && (state.Disk == diskless || state.Disk == blank):
		return a.handOver(ctx, m.Name)
	case state.Role != primary && state.Disk == diskless:
		return a.Kernel.Down(ctx, m) // and up again the next time
	case !m.Status.Made:
		return a.join(ctx, m, state)
	case m.Status.Alone == other.Node:
		return a.yield(ctx, m, state)
	case state.Role == primary && state.Held && !state.Linked():
		return a.resume(ctx, m)
	case state.Link == standAlone:
		// The two hung up on each other, as they do when both were in use. They are not told whose data to throw away:
		// should both have gone on alone, which must not be, they refuse each other again.
		return a.Kernel.Do(ctx, m, "connect")
	case m.Status.Alone == a.Node && state.Whole():
		return a.heal(ctx, m.Name)
	case m.Status.Alone == "" && state.Linked() && state.Disk == upToDate && (state.PeerDisk == diskless || state.PeerDisk == failed):
		// The same, seen from the other side.
		_, err := Change(ctx, a.Store, m.Name, func(m *Mirror) error { return m.Claim(a.Node) })
		return err
	}
	a.forget(m.Name)
	return nil
}

func (a *Agent) raise(ctx context.Context, m *Mirror, other Half, device string) error {
	if !m.Status.Halves[a.Node].Blank {
		if m.Status.Made {
			return errors.New("it was in use, and is not known to have been prepared: it is left as it is")
		}
		if err := a.Kernel.Prepare(ctx, m, device); err != nil {
			return err
		}
		return a.say(ctx, m.Name, func(_ *Mirror, mine *Seen) { mine.Blank = true })
	}
	if !m.Status.Halves[other.Node].Blank {
		return nil
	}
	if err := a.Kernel.Do(ctx, m, "up"); err != nil {
		return errors.Join(err, a.Kernel.Down(ctx, m)) // what came up of it would be in the way the next time
	}
	return nil
}

// join makes one volume of two blank halves. Both are all zeros, so there is nothing to copy.
func (a *Agent) join(ctx context.Context, m *Mirror, state State) error {
	switch {
	case state.Whole():
		_, err := Change(ctx, a.Store, m.Name, func(m *Mirror) error { m.Status.Made = true; return nil })
		return err
	case state.Link == standAlone:
		return a.Kernel.Do(ctx, m, "connect")
	case state.Link == "Connected" && state.Disk == blank && state.PeerDisk == blank && a.Node == m.Spec.Halves[0].Node:
		return a.Kernel.Do(ctx, m, "new-current-uuid", "--clear-bitmap")
	}
	return nil
}

// yield is for a half that is out of date. What was written here and never confirmed is thrown away.
func (a *Agent) yield(ctx context.Context, m *Mirror, state State) error {
	switch {
	case state.Linked() && state.Role == primary && state.Disk == diskless && !m.Status.Halves[a.Node].Failed:
		return a.Kernel.Do(ctx, m, "attach") // its disk failed while it was in use: that is tried again, under way
	case state.Linked():
		return nil // it is brought up to date
	case state.Role == primary && state.Disk == failed:
		// If the writes were let go now, DRBD would still note on the disk that this half went on by itself, and then the
		// two would refuse each other for good.
		return nil
	case state.Role == primary && (state.Held || state.Disk != diskless):
		// Whoever still uses it hangs on writes that will never be confirmed. With the disk taken away they fail, and
		// then the pod can be stopped and the volume unmounted. DRBD does not join again before it was down.
		klog.Warningf("%s went on at the other node: what still uses it here gets errors", m.Name)
		if err := a.say(ctx, m.Name, func(_ *Mirror, mine *Seen) { mine.Failed = true }); err != nil {
			return err
		}
		if state.Disk != diskless {
			return a.Kernel.Do(ctx, m, "detach", "--force") // the rest at the next look, once it is gone
		}
		return a.Kernel.Do(ctx, m, "resume-io")
	case state.Role != primary && state.Link == standAlone:
		return a.Kernel.Down(ctx, m)
	}
	return nil
}

// resume is for a kernel that holds its writes though nobody answers it any more: the program it asked was killed.
func (a *Agent) resume(ctx context.Context, m *Mirror) error {
	yes, err := a.Ask(ctx, m.Name)
	if err != nil || !yes {
		return err
	}
	a.mu.Lock()
	if a.held == nil {
		a.held = map[string]int{}
	}
	a.held[m.Name]++
	looks := a.held[m.Name]
	a.mu.Unlock()
	if looks < 4 {
		return nil
	}
	a.forget(m.Name)
	return a.Kernel.Do(ctx, m, "resume-io")
}

func (a *Agent) forget(name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.held, name)
}

// heal says that both halves have everything again. The kernel is asked after the mirror was read. If the two part after
// that, no write is confirmed before this node has claimed again, which changes the mirror, and then this update fails.
func (a *Agent) heal(ctx context.Context, name string) error {
	m, err := a.Store.Get(ctx, name)
	if err != nil || m.Status.Alone != a.Node {
		return err
	}
	state, err := a.Kernel.State(m.Spec.Number)
	if err != nil || !state.Whole() {
		return err
	}
	m.Status.Alone = ""
	if _, err = a.Store.Update(ctx, m); err == nil {
		klog.Infof("%s is on both servers again", name)
	}
	if apierrors.IsConflict(err) {
		return nil
	}
	return err
}

// handOver is for a half that is not whole: it is being copied to, or its disk failed because this server refused a write.
// Then what is confirmed from now on is at the other half only, if that is good. This has to be known before the disk is
// used again, or it would be taken for a good one.
func (a *Agent) handOver(ctx context.Context, name string) error {
	m, err := a.Store.Get(ctx, name)
	if err != nil {
		return err
	}
	_, other, _ := m.Half(a.Node)
	state, err := a.Kernel.State(m.Spec.Number)
	if err != nil || state.Disk != diskless && state.Disk != blank || m.Status.Alone == other.Node {
		return err
	}
	switch {
	case m.Status.Alone == "" || state.Disk == blank || state.Linked() && state.PeerDisk == upToDate:
		m.Status.Alone = ""
		if err := m.Claim(other.Node); err != nil {
			return err
		}
		klog.Warningf("the half of %s here is %s: only the other one has everything now", name, state.Disk)
		_, err = a.Store.Update(ctx, m)
		return err
	case !state.Linked():
		return errors.New("its disk failed, and it is not known whether the other half has more: both have to be there")
	case state.Role != primary:
		return a.Kernel.Down(ctx, m) // the other half was not good yet, so this one still has everything that anybody has
	}
	return nil
}

// Ask reports whether this node's half may go on alone, for the kernel. An error is no answer.
func (a *Agent) Ask(ctx context.Context, name string) (bool, error) {
	_, err := Change(ctx, a.Store, name, func(m *Mirror) error {
		state, err := a.Kernel.State(m.Spec.Number)
		if err != nil {
			return err
		}
		if state.Disk != upToDate && state.Disk != consistent {
			return fmt.Errorf("the half here is %s", state.Disk)
		}
		if m.Status.Primary != a.Node {
			return ErrOutOfDate
		}
		return m.Claim(a.Node)
	})
	if errors.Is(err, ErrOutOfDate) {
		return false, nil
	}
	if err == nil {
		klog.Infof("%s goes on alone here", name)
	}
	return err == nil, err
}

// Take makes the volume usable here and gives its device. It waits for the other half for a moment only.
func (a *Agent) Take(ctx context.Context, name string) (string, error) {
	began, last := time.Now(), errors.New("nothing was tried")
	for {
		done, err := a.take(ctx, name, time.Since(began) > 3*time.Second)
		if err == nil {
			return done, nil
		}
		if ctx.Err() == nil {
			last = err
		}
		select {
		case <-ctx.Done():
			return "", last
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (a *Agent) take(ctx context.Context, name string, waited bool) (string, error) {
	m, err := a.Store.Get(ctx, name)
	if err != nil {
		return "", err
	}
	if _, other, ok := m.Half(a.Node); !ok || m.Status.Primary != a.Node {
		return "", errors.New("the volume is not published here")
	} else if m.Status.Alone == other.Node {
		return "", ErrOutOfDate
	}
	if !m.Status.Made {
		return "", errors.New("its two halves are not joined yet")
	}
	state, err := a.Kernel.State(m.Spec.Number)
	if err != nil {
		return "", err
	}
	switch {
	case state.Role == primary && state.Held:
		return "", errors.New("its writes are held until it is decided which half goes on")
	case state.Role == primary:
		return Path(m), nil
	case state.Disk != upToDate && state.Disk != consistent:
		return "", fmt.Errorf("its half here is not ready: %s", state)
	case !state.Linked() && m.Status.Alone != a.Node && !waited:
		return "", errors.New("the other half is not there")
	}
	// Without the other half the kernel asks, through Ask, whether it may.
	if err := a.Kernel.Do(ctx, m, "primary"); err != nil {
		return "", err
	}
	return Path(m), nil
}

// Release lets the other node use the volume. Nothing has it open any more.
func (a *Agent) Release(ctx context.Context, name string) error {
	m, err := a.Store.Get(ctx, name)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	state, err := a.Kernel.State(m.Spec.Number)
	if err != nil || state.Role != primary {
		return err
	}
	return a.Kernel.Do(ctx, m, "secondary")
}
