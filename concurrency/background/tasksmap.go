package background

import (
	"fmt"
	"iter"
	"maps"
	"sync"
	"sync/atomic"
)

type generation[K comparable, V any] struct {
	data    map[K]V
	readers atomic.Int64
}

type taskMap[K comparable, V any] struct {
	mu      sync.RWMutex
	current *generation[K, V]
	closed  bool
}

func (m *taskMap[K, V]) Set(k K, v V) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return ErrClosed
	}
	if m.current == nil {
		m.current = &generation[K, V]{data: make(map[K]V)}
	}
	if _, ok := m.current.data[k]; ok {
		return fmt.Errorf("background: task %v already exists", k)
	}
	m.writable()
	m.current.data[k] = v
	return nil
}

// writable preserves the generation used by any active iterator. Caller holds mu.
func (m *taskMap[K, V]) writable() {
	if m.current.readers.Load() > 0 {
		m.current = &generation[K, V]{
			data: maps.Clone(m.current.data),
		}
	}
}

func (m *taskMap[K, V]) remove(k K) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.writable()
	delete(m.current.data, k)
}

func (m *taskMap[K, V]) close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
}

func (m *taskMap[K, V]) All() iter.Seq2[K, V] {
	return func(yield func(K, V) bool) {
		m.mu.RLock()
		g := m.current
		if g != nil {
			g.readers.Add(1)
		}
		m.mu.RUnlock()

		if g == nil {
			return
		}
		defer g.readers.Add(-1)

		for k, v := range g.data {
			if !yield(k, v) {
				return
			}
		}
	}
}
