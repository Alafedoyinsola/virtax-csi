package mirror

import "context"

// What the tests need of the inside.
var (
	Parse         = parse
	Configuration = configuration
	NeverUsed     = neverUsed
)

func (a *Agent) TakeOnce(ctx context.Context, name string, waited bool) (string, error) {
	return a.take(ctx, name, waited)
}

func (t *Takeover) Decide(ctx context.Context, m *Mirror) (*Mirror, error) {
	if t.lost == nil {
		t.lost = map[string]sighting{}
	}
	return t.decide(ctx, m)
}
