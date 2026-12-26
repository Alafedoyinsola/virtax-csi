package driver

import "sync"

// locks lets one call at a time work on a volume. A second one is told to come back, as the CSI spec asks.
type locks struct {
	mu   sync.Mutex
	held map[string]bool
}

func (l *locks) take(name string) (release func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held[name] {
		return nil, false
	}
	if l.held == nil {
		l.held = map[string]bool{}
	}
	l.held[name] = true
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.held, name)
	}, true
}
