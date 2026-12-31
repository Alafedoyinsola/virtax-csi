package mirror_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	"github.com/Alafedoyinsola/virtax-csi/internal/fake"
	"github.com/Alafedoyinsola/virtax-csi/internal/mirror"
)

// This is a model of one mirrored volume: two nodes with a DRBD that behaves as the real one was seen to, the link
// between them, Kubernetes, and a program that writes. Everything that can go wrong goes wrong at random, also between
// the reading and the writing of the object that decides. The agent and the takeover are the real ones. What must hold:
// whoever may use the volume has every write that was ever confirmed.

const (
	primary, secondary = "Primary", "Secondary"
	upToDate           = "UpToDate"
	consistent         = "Consistent"
	inconsistent       = "Inconsistent"
	diskless           = "Diskless"
)

var errDown = errors.New("this node is down, or cut off")

type side struct {
	name       string
	alive, api bool
	up, alone  bool // alone: it hung up, and waits to be told to connect
	role, disk string
	held       bool
	leaving    bool  // its disk is being let go, but can still be written on
	broken     bool  // the program got errors, and its file system is dead until it is mounted anew
	fenced     bool  // the other one is known to be out of date
	ahead      bool  // the other one was being copied to from here, and that was not finished
	spoiled    bool  // a copy to this one was begun and not finished. It is written on the disk, as are the next two
	data       []int // the writes it has
	history    []int // DRBD's generations: a new one begins when a half goes on without the other
	agent      *mirror.Agent
}

type model struct {
	t        *testing.T
	rand     *rand.Rand
	store    *fake.Mirrors
	takeover *mirror.Takeover
	now      time.Time
	sides    [2]*side
	cut      bool
	link     string // "", Connected or Sync
	source   *side  // of the copy that runs
	pod      *side  // where the program is
	open     *side  // where it has the volume open
	next     int
	acked    []int
	inside   bool
	looks    *side // whose turn it is
	log      []string
	lost     string // the first confirmed write found missing
}

func (w *model) other(s *side) *side {
	if s == w.sides[0] {
		return w.sides[1]
	}
	return w.sides[0]
}

func (w *model) note(format string, args ...any) { w.log = append(w.log, fmt.Sprintf(format, args...)) }

// check is called when a side goes on, or confirms a write.
func (w *model) check(s *side, why string) {
	has := s
	if s.disk == diskless || s.disk == inconsistent {
		has = w.other(s) // it works through that one
	}
	for _, one := range w.acked {
		if !slices.Contains(has.data, one) && w.lost == "" {
			w.lost = fmt.Sprintf("%s has not got the confirmed write %d, %s", has.name, one, why)
		}
	}
}

// part is what the kernels do when they lose sight of each other.
func (w *model) part() {
	if w.link == "" {
		return
	}
	syncing, source := w.link == "Sync", w.source
	w.link, w.source = "", nil
	for _, s := range w.sides {
		// A half that is in the middle of being copied to is no danger, so nobody is asked about it.
		if s.alive && s.up && s.role == primary && !(syncing && s == source) {
			s.held = true
		}
		s.fenced, s.ahead = false, syncing && s == source
	}
}

// meet is what they do when they see each other again.
func (w *model) meet() {
	a, b := w.sides[0], w.sides[1]
	if w.link != "" || w.cut || !a.alive || !b.alive || !a.up || !b.up || a.alone || b.alone {
		return
	}
	if a.disk == diskless || b.disk == diskless {
		good := a
		if a.disk == diskless {
			good = b
		}
		if good.disk == upToDate { // the one without a disk works through the other one again
			w.link, a.held, b.held = "Connected", false, false
			if w.other(good).role == primary { // then what is written is written here only, and DRBD notes that
				w.next++
				good.history = append(slices.Clone(good.history), w.next)
			}
			w.check(good, "when it was linked to one without a disk")
		}
		return
	}
	hangUp := func(why string) {
		w.note("they hang up: %s", why)
		a.alone, b.alone = true, true
	}
	if a.role == primary && b.role == primary {
		hangUp("both are in use")
		return
	}
	var from *side
	begins := func(long, short []int) bool { return len(long) >= len(short) && slices.Equal(long[:len(short)], short) }
	switch {
	case a.disk == inconsistent && b.disk == inconsistent:
		if len(a.data)+len(b.data) > 0 {
			hangUp("neither is good")
			return
		}
		w.link = "Connected" // both blank
		return
	case a.disk == inconsistent:
		from = b
	case b.disk == inconsistent:
		from = a
	case slices.Equal(a.history, b.history):
		if len(a.data) > len(b.data) {
			from = a
		} else if len(b.data) > len(a.data) {
			from = b
		}
	case begins(a.history, b.history):
		from = a
	case begins(b.history, a.history):
		from = b
	default:
		hangUp("both went on alone")
		return
	}
	if from != nil && w.other(from).role == primary && w.other(from).disk != inconsistent {
		hangUp("the one in use is the older one")
		return
	}
	a.fenced, b.fenced, a.ahead, b.ahead = false, false, false, false
	if from == nil {
		w.link, a.disk, b.disk = "Connected", upToDate, upToDate
	} else {
		to := w.other(from)
		w.link, w.source, from.disk, to.disk, to.spoiled = "Sync", from, upToDate, inconsistent, true
		w.note("%s is copied to %s", from.name, to.name)
	}
	for _, s := range w.sides {
		if s.held {
			s.held = false // what waited is sent again, and confirmed
			w.note("%s goes on, linked", s.name)
			w.check(s, "when its link came back")
			if s.disk == upToDate {
				w.settle(s)
			}
		}
	}
}

// settle confirms what was written and waited.
func (w *model) settle(s *side) {
	if w.link == "Connected" {
		w.other(s).data = slices.Clone(s.data)
	}
	for _, one := range s.data {
		if !slices.Contains(w.acked, one) {
			w.acked = append(w.acked, one)
		}
	}
}

func (w *model) copied() {
	if w.link != "Sync" {
		return
	}
	to := w.other(w.source)
	to.data, to.history = slices.Clone(w.source.data), slices.Clone(w.source.history)
	to.disk, to.spoiled = upToDate, false
	w.link, w.source = "Connected", nil
	w.note("%s has everything", to.name)
}

func (w *model) write() {
	s := w.open
	if s == nil || !s.alive || s.role != primary {
		return
	}
	peer := w.other(s)
	if s.held {
		if s.disk == upToDate && len(s.data) <= len(w.acked) {
			w.next++
			s.data = append(s.data, w.next)
		}
		return
	}
	if s.disk != upToDate && (w.link == "" || peer.disk != upToDate) {
		return // the program gets an error
	}
	w.next++
	if s.disk == upToDate {
		s.data = append(s.data, w.next)
	}
	if w.link != "" && peer.disk == upToDate {
		peer.data = append(peer.data, w.next)
	}
	w.acked = append(w.acked, w.next)
	w.check(s, "when it confirmed a write")
}

func (s *side) stop() {
	s.up, s.alone, s.role, s.held, s.fenced, s.ahead, s.broken, s.leaving = false, false, "", false, false, false, false, false
}

// crash loses what was not confirmed, or not.
func (w *model) crash(s *side) {
	s.alive = false
	w.part()
	for len(s.data) > 0 && !slices.Contains(w.acked, s.data[len(s.data)-1]) && w.rand.IntN(2) == 0 {
		s.data = s.data[:len(s.data)-1]
	}
	s.stop()
	if w.open == s {
		w.open = nil
	}
}

// The kernel of one side, as the agent sees it.
type kernel struct {
	*model
	*side
}

func (k kernel) State(int64) (mirror.State, error) {
	s, peer := k.side, k.other(k.side)
	if !s.alive {
		return mirror.State{}, errDown
	}
	if !s.up {
		return mirror.State{}, nil
	}
	state := mirror.State{Up: true, Link: "WFConnection", Role: s.role, PeerRole: "Unknown", Disk: s.disk, PeerDisk: "DUnknown", Held: s.held}
	switch {
	case s.alone:
		state.Link = "StandAlone"
	case k.link == "Connected":
		state.Link = "Connected"
	case k.link == "Sync" && k.source == s:
		state.Link = "SyncSource"
	case k.link == "Sync":
		state.Link = "SyncTarget"
	}
	if s.leaving {
		state.Disk, s.leaving = "Failed", k.rand.IntN(2) == 0
	}
	if k.link != "" {
		state.PeerRole, state.PeerDisk = peer.role, peer.disk
	} else if s.ahead {
		state.PeerDisk = inconsistent
	} else if s.fenced {
		state.PeerDisk = "Outdated"
	}
	return state, nil
}

func (k kernel) Configure(*mirror.Mirror, string) error { return nil }

func (k kernel) Prepare(context.Context, *mirror.Mirror, string) error {
	if len(k.data) > 0 {
		k.t.Fatalf("a used half is made blank\n%s", strings.Join(k.log, "\n"))
	}
	k.spoiled = true
	return nil
}

func (k kernel) Down(context.Context, *mirror.Mirror) error {
	if !k.alive {
		return errDown
	}
	if k.role == primary {
		return errors.New("it is in use")
	}
	k.part()
	k.stop()
	return nil
}

// onward is what a half does that goes on without the other.
func (k kernel) onward() {
	k.next++
	k.history = append(k.history, k.next)
	k.fenced = true
}

func (k kernel) Do(ctx context.Context, m *mirror.Mirror, verb string, options ...string) error {
	s := k.side
	if !s.alive {
		return errDown
	}
	k.note("%s: %s", s.name, strings.Join(append([]string{verb}, options...), " "))
	switch verb {
	case "up":
		s.up, s.role, s.disk = true, secondary, consistent
		if s.spoiled {
			s.disk = inconsistent
		}
		k.meet()
	case "connect":
		s.alone = false
		k.meet()
	case "new-current-uuid":
		if k.link != "Connected" {
			return errors.New("it needs the other one")
		}
		if len(s.data)+len(s.history) > 0 {
			k.t.Fatalf("two halves are joined that are not both blank\n%s", strings.Join(k.log, "\n"))
		}
		for _, one := range k.sides {
			one.disk, one.spoiled, one.history = upToDate, false, []int{0}
		}
	case "primary":
		if k.link != "" && k.other(s).role == primary {
			return errors.New("the other one is primary")
		}
		if s.disk != upToDate && s.disk != consistent {
			return errors.New("it needs a good disk")
		}
		if k.link == "" && !s.fenced {
			if yes, err := s.agent.Ask(ctx, m.Name); err != nil || !yes {
				return errors.Join(err, errors.New("the other one may have more"))
			}
			if !s.alive || !s.up {
				return errDown
			}
		}
		if k.link == "" { // it may have come back while it was asked
			k.onward()
			s.disk = upToDate
		} else if k.other(s).role == primary || s.disk != upToDate {
			return errors.New("the other one came back")
		}
		s.role = primary
		k.check(s, "when it was taken")
	case "secondary":
		if s.held || k.open == s {
			return errors.New("it is in use")
		}
		s.role, s.broken = secondary, false
	case "attach":
		if k.link != "Connected" || s.disk != diskless || k.other(s).disk != upToDate {
			return errors.New("it cannot be attached now")
		}
		k.link, k.source, s.disk, s.spoiled = "Sync", k.other(s), inconsistent, true
	case "detach":
		s.disk, s.leaving = diskless, true
	case "resume-io":
		if s.held {
			s.held = false
			if s.disk == upToDate {
				k.onward()
				k.check(s, "when it resumed")
				k.settle(s)
			} else {
				if s.leaving {
					k.onward() // as DRBD does while it still can
				}
				s.broken = true
			}
		}
	default:
		k.t.Fatalf("the model does not know %q", verb)
	}
	return nil
}

// reach is Kubernetes as one node sees it.
type reach struct {
	mirror.Store
	of *side
}

func (r reach) fails() error {
	if !r.of.alive || !r.of.api {
		return errDown
	}
	return nil
}

func (r reach) List(ctx context.Context) ([]*mirror.Mirror, error) {
	if err := r.fails(); err != nil {
		return nil, err
	}
	return r.Store.List(ctx)
}

func (r reach) Get(ctx context.Context, name string) (*mirror.Mirror, error) {
	if err := r.fails(); err != nil {
		return nil, err
	}
	return r.Store.Get(ctx, name)
}

func (r reach) Update(ctx context.Context, m *mirror.Mirror) (*mirror.Mirror, error) {
	if err := r.fails(); err != nil {
		return nil, err
	}
	done, err := r.Store.Update(ctx, m)
	if r.fails() != nil {
		return nil, errDown // it was done, and nobody hears of it
	}
	return done, err
}

const volume = "m1"

func newModel(t *testing.T, seed uint64) *model {
	w := &model{t: t, rand: rand.New(rand.NewPCG(seed, 0)), store: &fake.Mirrors{}, now: time.Unix(1_800_000_000, 0)}
	m := &mirror.Mirror{ObjectMeta: metav1.ObjectMeta{Name: volume}, Spec: mirror.Spec{Number: 1}}
	for n := range w.sides {
		s := &side{name: string(rune('A' + n)), alive: true, api: true}
		w.sides[n] = s
		s.agent = &mirror.Agent{
			Node: s.name, Address: s.name, Store: reach{w.store, s}, Kernel: kernel{w, s},
			Device: func(context.Context, string) (string, error) { return "/dev/vdb", nil },
		}
		m.Spec.Halves = append(m.Spec.Halves, mirror.Half{Node: s.name, Disk: "dsk_" + s.name})
	}
	w.takeover = &mirror.Takeover{Store: w.store, After: 3 * time.Second, Now: func() time.Time { return w.now }}
	if _, err := w.store.Create(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	w.pod = w.sides[w.rand.IntN(2)]
	w.publish()
	w.store.Between = func() {
		if w.inside || w.rand.IntN(3) > 0 {
			return
		}
		w.inside = true
		looks := w.looks
		switch other := w.rand.IntN(4); {
		case other < 2:
			w.happen()
		case looks == nil:
			w.tend(w.sides[other-2])
		case other == 2:
			w.tend(w.other(looks))
		default:
			w.control()
		}
		w.inside, w.looks = false, looks
	}
	return w
}

func (w *model) mirror() *mirror.Mirror {
	m, err := w.store.Get(w.t.Context(), volume)
	if err != nil {
		w.t.Fatal(err)
	}
	return m
}

func (w *model) publish() {
	mirror.Change(w.t.Context(), w.store, volume, func(m *mirror.Mirror) error { return m.Publish(w.pod.name) })
}

func (w *model) unpublish() {
	mirror.Change(w.t.Context(), w.store, volume, func(m *mirror.Mirror) error { m.Status.Primary = ""; return nil })
}

// tend is one look of one node: its agent's, and its kubelet's.
func (w *model) tend(s *side) {
	ctx := w.t.Context()
	w.looks = s
	defer func() { w.looks = nil }()
	if !s.alive || !s.api {
		if s.alive && s.held {
			s.agent.Ask(ctx, volume)
		}
		return
	}
	if s.held {
		// The kernel's helper asks as long as it gets no answer.
		if yes, err := s.agent.Ask(ctx, volume); err == nil && yes && s.held && s.alive {
			s.held = false
			kernel{w, s}.onward()
			w.note("%s goes on alone", s.name)
			w.check(s, "when it went on alone")
			w.settle(s)
		}
	}
	if all, err := s.agent.Store.List(ctx); err == nil {
		s.agent.Tend(ctx, all[0])
	}
	if !s.alive || !s.api {
		return
	}
	switch {
	case w.pod == s && w.open != s:
		if _, err := s.agent.TakeOnce(ctx, volume, w.rand.IntN(3) == 0); err == nil && s.alive && s.role == primary {
			w.open = s
			w.note("%s has it open", s.name)
		}
	case w.pod != s:
		if w.open == s && !s.held {
			w.open = nil
		}
		s.agent.Release(ctx, volume)
	}
}

// control is one look of the controller, and what Kubernetes does after it.
func (w *model) control() {
	m := w.mirror()
	if m.Status.Made {
		m, _ = w.takeover.Decide(w.t.Context(), m)
	}
	peer := w.other(w.pod)
	if m.Status.Alone == peer.name && m.Status.Primary == w.pod.name && (m.Status.Halves[peer.name].Lost > 0 || m.Status.Halves[w.pod.name].Failed) {
		w.note("the pod leaves %s", w.pod.name)
		w.unpublish()
		w.pod = peer
	} else if m.Status.Primary == peer.name && w.open != peer {
		w.unpublish() // Kubernetes detaches a volume from a node where no pod uses it
	}
	w.publish()
}

// happen is something that goes wrong, or right again.
func (w *model) happen() {
	s := w.sides[w.rand.IntN(2)]
	switch w.rand.IntN(12) {
	case 0:
		if s.alive {
			w.note("%s dies", s.name)
			w.crash(s)
		}
	case 1, 2, 3:
		if !s.alive {
			w.note("%s is back", s.name)
			s.alive, s.api = true, true
		}
	case 4:
		if !w.cut {
			w.note("the link is cut")
			w.cut = true
			w.part()
		}
	case 5, 6:
		if w.cut {
			w.note("the link is back")
			w.cut = false
			w.meet()
		}
	case 7:
		if s.api {
			w.note("%s loses Kubernetes", s.name)
			s.api = false
		}
	case 8, 9:
		s.api = true
	case 10:
		if w.link == "Connected" && s.disk == upToDate && w.other(s).disk == upToDate && w.mirror().Status.Made && w.rand.IntN(3) == 0 {
			// The two write to Kubernetes what happened at their next look. Should the good one die before that, or while
			// Kubernetes cannot be reached, then the other one may go on without what was confirmed in between. That is
			// the one known gap, and the README has it. So here they look at once.
			if !s.api || !w.other(s).api {
				return
			}
			w.note("the disk of %s refuses a write", s.name)
			good := w.other(s)
			w.next++
			s.disk, good.history = diskless, append(slices.Clone(good.history), w.next)
			before := w.inside
			w.inside = true
			w.tend(s)
			w.inside = before
		}
	case 11:
		// The taint keeps it from a node whose half is out of date.
		if w.rand.IntN(4) == 0 && w.pod.alive && w.pod.api && !w.pod.held && w.mirror().Status.Alone != w.pod.name {
			w.note("the pod is moved from %s", w.pod.name)
			if w.open == w.pod {
				w.open = nil
			}
			if w.pod.agent.Release(w.t.Context(), volume) == nil {
				w.unpublish()
				w.pod = w.other(w.pod)
				w.publish()
			}
		}
	}
}

func (w *model) step(quiet bool) {
	w.now = w.now.Add(time.Second)
	for _, n := range w.rand.Perm(5) {
		switch n {
		case 0, 1:
			w.tend(w.sides[n])
		case 2:
			w.control()
		case 3:
			w.write()
		case 4:
			if !quiet && w.rand.IntN(3) == 0 {
				w.happen()
			}
			if w.rand.IntN(3) == 0 {
				w.copied()
			}
		}
	}
}

func (w *model) mend() {
	w.store.Between = nil
	w.cut = false
	for _, s := range w.sides {
		s.alive, s.api = true, true
	}
	w.meet()
}

func (w *model) fatal(seed uint64, why string) {
	w.t.Helper()
	last := w.log[max(0, len(w.log)-60):]
	m := w.mirror()
	w.t.Fatalf("seed %d: %s\n%s\n%+v\nA %+v\nB %+v", seed, why, strings.Join(last, "\n"), m.Status, *w.sides[0], *w.sides[1])
}

func quiet(t *testing.T) {
	klog.LogToStderr(false)
	klog.SetOutput(io.Discard)
	t.Cleanup(func() { klog.LogToStderr(true) })
}

func TestNoConfirmedWriteIsEverMissing(t *testing.T) {
	quiet(t)
	const parts = 8
	var alone, writes atomic.Int64
	t.Run("part", func(t *testing.T) {
		for part := range uint64(parts) {
			t.Run(fmt.Sprint(part), func(t *testing.T) {
				t.Parallel()
				for seed := part; seed < 4000; seed += parts {
					a, n := play(t, seed)
					alone.Add(a)
					writes.Add(n)
				}
			})
		}
	})
	t.Logf("%d writes confirmed, a half went on alone %d times", writes.Load(), alone.Load())
	if !t.Failed() && (alone.Load() < 4000 || writes.Load() < 100000) {
		t.Fatal("hardly anything happened")
	}
}

// play gives how often a half went on alone, and how many writes were confirmed.
func play(t *testing.T, seed uint64) (alone, writes int64) {
	w := newModel(t, seed)
	for range 150 {
		w.step(false)
		if w.lost != "" {
			w.fatal(seed, w.lost)
		}
	}
	// Everything works again: then the volume must be whole and in use before long, whatever happened.
	w.mend()
	for range 60 {
		w.step(true)
	}
	m := w.mirror()
	if w.lost != "" {
		w.fatal(seed, w.lost)
	}
	if !m.Status.Made || m.Status.Alone != "" || w.link != "Connected" || w.open != w.pod || w.pod.held || w.pod.broken {
		w.fatal(seed, "it did not recover")
	}
	if !slices.Equal(w.sides[0].data, w.sides[1].data) {
		w.fatal(seed, "the halves are not the same")
	}
	return m.Status.Asked, int64(len(w.acked))
}

// The model must be able to find a loss, or it proves nothing. Here Kubernetes takes updates that it has to refuse.
func TestTheModelNoticesALoss(t *testing.T) {
	quiet(t)
	for seed := range uint64(4000) {
		w := newModel(t, seed)
		w.store.Careless = true
		for range 150 {
			w.step(false)
			if w.lost != "" {
				t.Logf("seed %d: %s", seed, w.lost)
				return
			}
		}
	}
	t.Fatal("no loss was found, though both halves may go on alone")
}
