package background

import (
	"context"
	"sync/atomic"

	"github.com/gostdlib/base/concurrency/sync"
	"github.com/gostdlib/base/concurrency/worker"
)

// subPool is a named Sub pool of the current default worker pool. Tasks submit every invocation through get, so a
// worker.Set made at any time moves later invocations to the new default. The Sub pool scopes the manager's pool
// metrics; it is created once per default pool, because Pool.Sub creates instruments, and re-derived only when the
// default pool changes.
type subPool struct {
	// name is the Sub pool name, which becomes the last element of its meter name.
	name string
	// ctx carries the manager's meter provider, which Pool.Sub reads. It carries nothing else.
	ctx context.Context
	// root returns the current default pool. It is worker.Default outside of tests.
	root func() *worker.Pool

	// mu serializes creating a Sub pool so concurrent callers for a new default create only one.
	mu sync.Mutex
	// cur is the Sub pool for the default pool it was derived from. Read without mu on the fast path.
	cur atomic.Pointer[derived]
}

// derived is a Sub pool and the default pool it was derived from.
type derived struct {
	parent *worker.Pool
	sub    *worker.Pool
}

// get returns the Sub pool of the current default pool, deriving it if the default changed since the last call.
func (s *subPool) get() *worker.Pool {
	root := s.root()
	if d := s.cur.Load(); d != nil && d.parent == root {
		return d.sub
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if d := s.cur.Load(); d != nil && d.parent == root {
		return d.sub
	}
	d := &derived{parent: root, sub: root.Sub(s.ctx, s.name)}
	s.cur.Store(d)
	return d.sub
}
