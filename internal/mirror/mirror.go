// Package mirror keeps a volume on two virtax servers at once, so that it outlives either of them.
//
// A mirrored volume is two virtax disks, its halves, each in a node's machine on another server. DRBD, in the kernels of
// the two nodes, confirms a write when both halves have it. When the two lose sight of each other, the kernel holds every
// write until it is told that the other half is out of date. That cannot be known from inside a node: the other one may
// be dead, or it may be alive and ask the same at this moment. So one place decides, an object in Kubernetes:
//
//   - Alone names the half that has every confirmed write while the other may not. It is empty while both have them.
//   - It can be claimed only while it is empty, or by the one it names. Kubernetes refuses to update an object that was
//     changed since it was read, so of two that claim at once only one gets it.
//   - A node that cannot reach Kubernetes gets no answer, and its writes stay held. It confirms nothing that could be lost.
//   - Alone becomes empty again only when the kernel says that both halves are up to date, and only if nobody has claimed
//     anything since before the kernel was asked.
package mirror

import (
	"errors"
	"maps"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Prefix begins the id of a mirrored volume. The rest is its Mirror's name.
const Prefix = "mir_"

// FirstPort is where DRBD listens for the mirror with the number 0. Each has a port of its own.
const FirstPort = 7800

var (
	// ErrOutOfDate is the answer to a node that wants the volume when the other half went on alone.
	ErrOutOfDate = errors.New("the other half went on alone, and this one is out of date")
	// ErrInUse is the answer to a node that wants the volume while it is published at the other one.
	ErrInUse = errors.New("the volume is in use on the other node")
)

// Mirror is one mirrored volume, as Kubernetes keeps it.
type Mirror struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`
	Spec              Spec   `json:"spec"`
	Status            Status `json:"status"`
}

// Spec never changes.
type Spec struct {
	Size   int64  `json:"size"`   // the bytes promised
	Number int64  `json:"number"` // of the device /dev/drbdN on both nodes, and of the port
	Halves []Half `json:"halves"` // two
}

// Half is where one of the two copies is.
type Half struct {
	Node string `json:"node"`
	Disk string `json:"disk"`
}

// Status is all that has to be known again after a crash.
type Status struct {
	Made    bool            `json:"made,omitempty"`    // the halves were joined, blank. From then on neither is ever made blank again
	Primary string          `json:"primary,omitempty"` // the node that the volume is published at
	Alone   string          `json:"alone,omitempty"`   // the node whose half has every confirmed write, while the other may not
	Asked   int64           `json:"asked,omitempty"`   // how often somebody went on alone: each time changes the object
	Removed bool            `json:"removed,omitempty"` // the nodes are to let go of the halves
	Halves  map[string]Seen `json:"halves,omitempty"`  // what each node says of its half
}

// Seen is what a node says of its half.
type Seen struct {
	Address string `json:"address,omitempty"`
	Blank   bool   `json:"blank,omitempty"`   // it has been made all zeros, and has DRBD's own data
	Lost    int64  `json:"lost,omitempty"`    // looks in a row that did not see the other half
	State   string `json:"state,omitempty"`   // in DRBD's words, for people
	Failed  bool   `json:"failed,omitempty"`  // what uses the volume there got errors, and has to go before it can be used again
	Gone    bool   `json:"gone,omitempty"`    // the node has let go of it
}

// ID is the mirror's volume id.
func (m *Mirror) ID() string { return Prefix + m.Name }

// NameOf is the name of the mirror that a volume id stands for.
func NameOf(volume string) (string, bool) {
	name, ok := strings.CutPrefix(volume, Prefix)
	return name, ok && name != ""
}

// Half gives a node's half and the other one.
func (m *Mirror) Half(node string) (mine, other Half, ok bool) {
	at := slices.IndexFunc(m.Spec.Halves, func(h Half) bool { return h.Node == node })
	if at < 0 || len(m.Spec.Halves) != 2 {
		return Half{}, Half{}, false
	}
	return m.Spec.Halves[at], m.Spec.Halves[1-at], true
}

// Claim lets a node's half go on alone, if the other does not already. It always changes the object, so that whoever
// read it before cannot say afterwards that both halves are good.
func (m *Mirror) Claim(node string) error {
	if _, _, ok := m.Half(node); !ok || !m.Status.Made {
		return errors.New("this node has no half that could go on alone")
	}
	if m.Status.Alone != "" && m.Status.Alone != node {
		return ErrOutOfDate
	}
	m.Status.Alone = node
	m.Status.Asked++
	return nil
}

// Publish lets one node use the volume, if it may have it now.
func (m *Mirror) Publish(node string) error {
	if m.Status.Alone != "" && m.Status.Alone != node {
		return ErrOutOfDate
	}
	if m.Status.Primary != "" && m.Status.Primary != node {
		return ErrInUse
	}
	m.Status.Primary = node
	return nil
}

// Copy shares nothing with the mirror that can be changed.
func (m *Mirror) Copy() *Mirror {
	other := *m
	other.ObjectMeta = *m.ObjectMeta.DeepCopy()
	other.Spec.Halves = slices.Clone(m.Spec.Halves)
	other.Status.Halves = maps.Clone(m.Status.Halves)
	return &other
}
