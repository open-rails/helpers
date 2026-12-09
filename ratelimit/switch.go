package ratelimit

import (
	"context"

	"github.com/open-rails/helpers/deps"
)

// switchStore limits through the shared primary store (typically Redis) while
// its dependency is up and through a per-process MemoryStore otherwise, so a
// Redis outage loosens limits to per-replica windows instead of rejecting or
// skipping them.
type switchStore struct {
	sw *deps.Switch[Store]
}

// NewSwitchStore gates primary on dep, falling back to a bounded per-process
// MemoryStore when dep is nil or down. Each down→up transition replaces the
// fallback with a fresh MemoryStore configured with fallbackOpts.
func NewSwitchStore(dep *deps.Dependency, primary Store, fallbackOpts ...MemoryOption) Store {
	opts := append([]MemoryOption(nil), fallbackOpts...)
	return switchStore{deps.NewSwitch(dep, primary, func() Store { return NewMemoryStore(opts...) })}
}

func (s switchStore) Allow(ctx context.Context, check Check) (Decision, error) {
	return deps.Call(s.sw, func(st Store) (Decision, error) { return st.Allow(ctx, check) })
}
