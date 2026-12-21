package sync

import (
	"sync/atomic"
	"unsafe"
)

// cacheLine is the largest cache line size we run on (Apple silicon), in bytes.
const cacheLine = 128

// shardPad is what pads a shard out to cacheLine bytes on a 64 bit platform. Each shard is its own allocation, so that
// size puts each one on cache lines no other shard uses.
const shardPad = 88

// locked is the bit in shard.state that says a caller is in the middle of changing the shard.
const locked = 1

// shard is the part of a buffer that one P uses. It is a fixed size stack: the value put last is the value handed out
// next, which is the one most likely to still be in that P's cache.
type shard[T any] struct {
	// state is the number of values held, shifted left by 1, with the locked bit below it. Holding the count and the
	// lock in one word means a get or put is one load, one compare-and-swap and one store, and that a shard that is
	// empty (for get) or full (for put) is skipped after the load alone.
	state atomic.Uint32
	// spill counts the puts that found this shard full. It picks the shard that such a put tries instead.
	spill atomic.Uint32
	// index is where this shard is in buffer.shards. It never changes.
	index uint32
	// items is the storage. Its length is the capacity of the shard and never changes. It is only touched while the
	// locked bit is held. It is made by newItems(), which keeps it off the cache lines of every other shard's items.
	items []T

	_ [shardPad]byte
}

// get takes a value out of the shard. It returns false if the shard is empty or if another caller is changing the
// shard: it never waits.
func (s *shard[T]) get() (T, bool) {
	var zero T
	st := s.state.Load()
	if st&locked != 0 || st == 0 || !s.state.CompareAndSwap(st, st|locked) {
		return zero, false
	}
	i := st>>1 - 1
	v := s.items[i]
	// Drop our reference, or a T holding pointers would be kept alive by a slot that no longer owns it.
	s.items[i] = zero
	s.state.Store(i << 1)
	return v, true
}

// put stores a value in the shard. It returns false if the shard is full or if another caller is changing the shard:
// it never waits.
func (s *shard[T]) put(v T) bool {
	st := s.state.Load()
	if st&locked != 0 || int(st>>1) == len(s.items) || !s.state.CompareAndSwap(st, st|locked) {
		return false
	}
	i := st >> 1
	s.items[i] = v
	s.state.Store((i + 1) << 1)
	return true
}

// buffer holds up to a fixed number of values that, unlike the values in a sync.Pool, the garbage collector never
// takes away. It is split into shards so that the Ps do not fight over one lock and one set of cache lines, which is
// what a channel costs. A P keeps using the same shard, so in the common case a get or put only touches memory that is
// already in that P's cache and that no other P is writing to.
//
// Nothing here blocks. A get or put that loses a race for a shard is reported as a miss, and the Pool falls through to
// its sync.Pool, which is itself per P.
type buffer[T any] struct {
	// shards are the per P stores. There is one per P, unless the buffer holds fewer values than there are Ps, in which
	// case there is one per value. Every shard has a capacity of at least 1.
	shards []*shard[T]
}

// newItems makes the storage for a shard holding n values. A get and a put both write to that storage, and the
// allocator packs small allocations of one size next to each other, so without help the storage of several shards ends
// up on one cache line and every P invalidates that line for the others. So the n slots that are used get at least a
// cache line of slots that never are on each side of them, which works wherever the allocator puts the array.
func newItems[T any](n int) []T {
	var zero T
	pad := 0
	if size := int(unsafe.Sizeof(zero)); size > 0 {
		pad = (cacheLine + size - 1) / size
	}
	return make([]T, n+2*pad)[pad : pad+n : pad+n]
}

// newBuffer makes a buffer holding up to size values, shared out as evenly as possible over at most procs shards.
// size and procs must be > 0. The number of shards is not changed afterwards.
func newBuffer[T any](size, procs int) *buffer[T] {
	n := min(size, procs)
	b := &buffer[T]{shards: make([]*shard[T], n)}
	for i := 0; i < n; i++ {
		c := size / n
		if i < size%n {
			c++
		}
		b.shards[i] = &shard[T]{index: uint32(i), items: newItems[T](c)}
	}
	return b
}

// shard returns the shard of the P we are running on, which is always the same one for a given P. The id of a P is used
// modulo the number of shards, so this works if there are more Ps than shards, including when GOMAXPROCS was raised
// after the buffer was made: those Ps then share shards.
//
// We only stay pinned long enough to read the id. The caller may be moved to another P right after, which is fine: a
// shard is safe to use from any P, it is only fastest from its own.
func (b *buffer[T]) shard() *shard[T] {
	id := procPin()
	procUnpin()
	return b.shards[id%len(b.shards)]
}

// get takes a value out of this P's shard. This is the fast path: it does not look at the other shards, steal does.
func (b *buffer[T]) get() (T, bool) {
	return b.shard().get()
}

// steal takes a value out of any shard. It reads memory the other Ps are writing to, so it is for when the alternative
// is to make a new value.
//
// It starts at the shard after this P's and goes round, ending on this P's own. If every caller started at the first
// shard, then whenever several Ps miss at once they would all go for the same shard: they would contend on its cache
// line and empty the first shards while the later ones stayed full.
func (b *buffer[T]) steal() (T, bool) {
	n := len(b.shards)
	i := int(b.shard().index)
	for k := 0; k < n; k++ {
		i++
		if i == n {
			i = 0
		}
		if v, ok := b.shards[i].get(); ok {
			return v, true
		}
	}
	var zero T
	return zero, false
}

// put stores a value in this P's shard. If that shard is full it tries one other shard, the next one along each time,
// so that a P that mostly puts (the far end of a pipeline) fills the shards of the Ps that mostly get, without a full
// shard costing a walk over every other one. It returns false if the value was not stored.
func (b *buffer[T]) put(v T) bool {
	s := b.shard()
	if s.put(v) {
		return true
	}
	n := uint32(len(b.shards))
	if n == 1 {
		return false
	}
	// The offset is in [1, n-1], so this goes round every shard but s, which we know is full.
	return b.shards[(s.index+1+s.spill.Add(1)%(n-1))%n].put(v)
}
