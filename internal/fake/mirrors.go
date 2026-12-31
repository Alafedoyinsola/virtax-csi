package fake

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/Alafedoyinsola/virtax-csi/internal/mirror"
)

// Mirrors is what Kubernetes knows of the mirrored volumes, in memory. The zero value is empty.
type Mirrors struct {
	// Between is called when an update is on its way, so that something else can happen since the mirror was read.
	Between func()
	// Careless takes every update, though the mirror was changed since it was read.
	Careless bool
	mu       sync.Mutex
	version  int
	all      map[string]*mirror.Mirror
}

func (s *Mirrors) put(m *mirror.Mirror) *mirror.Mirror {
	s.version++
	kept := m.Copy()
	kept.ResourceVersion = strconv.Itoa(s.version)
	if s.all == nil {
		s.all = map[string]*mirror.Mirror{}
	}
	s.all[m.Name] = kept
	return kept.Copy()
}

// List gives them by name.
func (s *Mirrors) List(context.Context) ([]*mirror.Mirror, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var all []*mirror.Mirror
	for _, one := range s.all {
		all = append(all, one.Copy())
	}
	slices.SortFunc(all, func(a, b *mirror.Mirror) int { return strings.Compare(a.Name, b.Name) })
	return all, nil
}

// Get gives a copy.
func (s *Mirrors) Get(_ context.Context, name string) (*mirror.Mirror, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.all[name] == nil {
		return nil, apierrors.NewNotFound(mirror.Resource.GroupResource(), name)
	}
	return s.all[name].Copy(), nil
}

// Create refuses a name that is taken.
func (s *Mirrors) Create(_ context.Context, m *mirror.Mirror) (*mirror.Mirror, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.all[m.Name] != nil {
		return nil, apierrors.NewAlreadyExists(mirror.Resource.GroupResource(), m.Name)
	}
	return s.put(m), nil
}

// Update refuses a mirror that was changed since it was read.
func (s *Mirrors) Update(_ context.Context, m *mirror.Mirror) (*mirror.Mirror, error) {
	if s.Between != nil {
		s.Between()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	is := s.all[m.Name]
	if is == nil {
		return nil, apierrors.NewNotFound(mirror.Resource.GroupResource(), m.Name)
	}
	if is.ResourceVersion != m.ResourceVersion && !s.Careless {
		return nil, apierrors.NewConflict(mirror.Resource.GroupResource(), m.Name, nil)
	}
	return s.put(m), nil
}

// Delete forgets it.
func (s *Mirrors) Delete(_ context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.all[name] == nil {
		return apierrors.NewNotFound(mirror.Resource.GroupResource(), name)
	}
	delete(s.all, name)
	return nil
}
