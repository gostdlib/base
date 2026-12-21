package sync

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/kylelemons/godebug/pretty"
)

func TestNewBuffer(t *testing.T) {
	t.Parallel()

	// shardPad is worked out by hand for a 64 bit platform. If a field is added to shard without changing it, a shard is
	// no longer a whole number of cache lines and two shards can end up sharing one, which nothing else would notice.
	if unsafe.Sizeof(uintptr(0)) == 8 {
		var ints shard[int]
		var arrays shard[[64]byte]
		for name, size := range map[string]uintptr{"shard[int]": unsafe.Sizeof(ints), "shard[[64]byte]": unsafe.Sizeof(arrays)} {
			if size != cacheLine {
				t.Errorf("TestNewBuffer: %s is %d bytes, want %d: shardPad needs changing", name, size, cacheLine)
			}
		}
	}

	tests := []struct {
		name  string
		size  int
		procs int
		// want is the capacity of each shard.
		want []int
	}{
		{name: "Success: a buffer smaller than the Ps gets one shard per value", size: 3, procs: 8, want: []int{1, 1, 1}},
		{name: "Success: a buffer of 1 gets one shard", size: 1, procs: 8, want: []int{1}},
		{name: "Success: a buffer the size of the Ps gets one value per shard", size: 4, procs: 4, want: []int{1, 1, 1, 1}},
		{name: "Success: a buffer that divides evenly is shared out evenly", size: 8, procs: 4, want: []int{2, 2, 2, 2}},
		{name: "Success: a remainder goes to the first shards", size: 10, procs: 4, want: []int{3, 3, 2, 2}},
		{name: "Success: one P gets the whole buffer", size: 5, procs: 1, want: []int{5}},
	}

	for _, test := range tests {
		b := newBuffer[int](test.size, test.procs)
		got := make([]int, 0, len(b.shards))
		for _, s := range b.shards {
			got = append(got, len(s.items))
		}
		if diff := pretty.Compare(test.want, got); diff != "" {
			t.Errorf("TestNewBuffer(%s): -want/+got:\n%s", test.name, diff)
		}

		// The storage of two shards must not be on the same cache line, or the Ps using them slow each other down.
		for i, s := range b.shards {
			for _, o := range b.shards[i+1:] {
				lower, upper := s.items, o.items
				if uintptr(unsafe.Pointer(unsafe.SliceData(lower))) > uintptr(unsafe.Pointer(unsafe.SliceData(upper))) {
					lower, upper = upper, lower
				}
				// The gap is from the end of the lower array to the start of the upper one.
				end := uintptr(unsafe.Pointer(unsafe.SliceData(lower))) + uintptr(len(lower))*unsafe.Sizeof(int(0))
				if gap := uintptr(unsafe.Pointer(unsafe.SliceData(upper))) - end; gap < cacheLine {
					t.Errorf("TestNewBuffer(%s): storage of two shards is %d bytes apart, want >= %d", test.name, gap, cacheLine)
				}
			}
		}
	}
}

// TestShard checks that shard() gives a P its own shard: the one at the P's id, wrapped round when there are fewer
// shards than Ps.
func TestShard(t *testing.T) {
	t.Parallel()

	procs := runtime.GOMAXPROCS(0)

	tests := []struct {
		name string
		// shards is how many shards the buffer has.
		shards int
	}{
		{name: "Success: one shard is every P's shard", shards: 1},
		{name: "Success: fewer shards than Ps wraps round", shards: 3},
		{name: "Success: a shard per P gives each P its own", shards: procs},
		{name: "Success: more shards than Ps leaves the extra ones unused", shards: procs + 1},
	}

	for _, test := range tests {
		b := newBuffer[int](test.shards, test.shards)
		if len(b.shards) != test.shards {
			t.Errorf("TestShard(%s): buffer has %d shards, want %d", test.name, len(b.shards), test.shards)
			continue
		}

		// Staying pinned across the call is what makes this exact: we cannot be moved to another P between reading the
		// id and shard() reading it. Pins nest. Nothing between the pin and the unpin may block, so the checks are after.
		id := procPin()
		got := b.shard()
		procUnpin()

		if id < 0 || id >= procs {
			t.Errorf("TestShard(%s): P id is %d, want it in [0, %d)", test.name, id, procs)
			continue
		}
		if want := b.shards[id%test.shards]; got != want {
			t.Errorf("TestShard(%s): on P %d got shard %d, want shard %d", test.name, id, got.index, want.index)
		}
	}
}

// TestPut checks that a buffer takes exactly its size, whichever shards the values land in, and gives every value back.
// This is buffer.put(), which Pool.Put() is built on, and not Pool.Put() itself.
func TestPut(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		size  int
		procs int
	}{
		{name: "Success: a buffer with one shard takes exactly its size", size: 4, procs: 1},
		{name: "Success: a buffer with two shards takes exactly its size", size: 2, procs: 2},
		{name: "Success: a buffer with shards of one value takes exactly its size", size: 8, procs: 8},
		{name: "Success: a buffer with uneven shards takes exactly its size", size: 37, procs: 8},
	}

	for _, test := range tests {
		b := newBuffer[int](test.size, test.procs)

		// A put that finds its own shard full tries one other shard, so it can take several puts to find the last free
		// slot. A full buffer refuses all of them, so the number accepted is the capacity.
		accepted := 0
		for i := 0; i < 16*test.size*test.procs; i++ {
			if b.put(accepted + 1) {
				accepted++
			}
		}
		if accepted != test.size {
			t.Errorf("TestPut(%s): buffer accepted %d values, want %d", test.name, accepted, test.size)
			continue
		}

		seen := map[int]bool{}
		for {
			v, ok := b.steal()
			if !ok {
				break
			}
			if seen[v] {
				t.Errorf("TestPut(%s): value %d was handed out twice", test.name, v)
			}
			seen[v] = true
		}
		if len(seen) != test.size {
			t.Errorf("TestPut(%s): got %d values back, want %d", test.name, len(seen), test.size)
		}
		if _, ok := b.get(); ok {
			t.Errorf("TestPut(%s): get on an empty buffer returned a value", test.name)
		}
	}
}

// held is a value that records whether a goroutine currently has it.
type held struct {
	inUse atomic.Bool
}

// TestGetStealPut checks that when goroutines get, steal and put at once a value is never handed to two of them and
// that none are lost.
func TestGetStealPut(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	const (
		size       = 16
		goroutines = 32
		loops      = 20000
		// maxPuts is how many times a goroutine tries to put a value back before it gives up.
		maxPuts = 1000000
	)

	tests := []struct {
		name  string
		procs int
	}{
		{name: "Success: every goroutine shares one shard", procs: 1},
		{name: "Success: goroutines are spread over shards", procs: 8},
	}

	for _, test := range tests {
		b := newBuffer[*held](size, test.procs)
		for _, s := range b.shards {
			for s.put(&held{}) {
			}
		}

		g := Group{}
		for i := 0; i < goroutines; i++ {
			g.Go(
				ctx,
				func(ctx context.Context) error {
					for j := 0; j < loops; j++ {
						v, ok := b.get()
						if !ok {
							v, ok = b.steal()
						}
						if !ok {
							continue
						}
						if !v.inUse.CompareAndSwap(false, true) {
							return errors.New("value handed to two goroutines")
						}
						// Let the other goroutines run while we hold the value. Without this the value is marked and
						// unmarked back to back, and a second goroutine holding it would almost never be seen.
						runtime.Gosched()
						v.inUse.Store(false)
						// A put only fails when it loses a race or lands on full shards, so keep trying: the value
						// came out of the buffer, so there is room for it. If there is not, the buffer handed out
						// more values than it holds, and giving up is what turns that into a failure, not a hang.
						stored := false
						for try := 0; try < maxPuts && !stored; try++ {
							if stored = b.put(v); !stored {
								runtime.Gosched()
							}
						}
						if !stored {
							return errors.New("no room to put back a value that came out of the buffer")
						}
					}
					return nil
				},
			)
		}
		if err := g.Wait(ctx); err != nil {
			t.Errorf("TestGetStealPut(%s): got err == %s, want err == nil", test.name, err)
			continue
		}

		got := 0
		for {
			if _, ok := b.steal(); !ok {
				break
			}
			got++
		}
		if got != size {
			t.Errorf("TestGetStealPut(%s): buffer holds %d values after the run, want %d", test.name, got, size)
		}
	}
}

// BenchmarkSteal has every P take values with steal() only, which is what a burst of Gets that miss their own shard
// and the sync.Pool looks like.
func BenchmarkSteal(b *testing.B) {
	procs := runtime.GOMAXPROCS(0)
	buf := newBuffer[*[64]byte](64*procs, procs)
	for _, s := range buf.shards {
		for s.put(new([64]byte)) {
		}
	}
	b.RunParallel(
		func(pb *testing.PB) {
			for pb.Next() {
				if v, ok := buf.steal(); ok {
					v[0]++
					buf.put(v)
				}
			}
		},
	)
}

func BenchmarkPool(b *testing.B) {
	ctx := b.Context()

	for _, size := range []int{0, 4, 64, 1024} {
		for _, hold := range []int{1, 8} {
			b.Run(
				fmt.Sprintf("buffer=%d/hold=%d", size, hold),
				func(b *testing.B) {
					p := NewPool(ctx, "", func() *[64]byte { return new([64]byte) }, WithBuffer(size))
					for i := 0; i < size; i++ {
						p.Put(ctx, new([64]byte))
					}
					b.ReportAllocs()
					b.RunParallel(
						func(pb *testing.PB) {
							var h [8]*[64]byte
							for pb.Next() {
								for i := 0; i < hold; i++ {
									h[i] = p.Get(ctx)
									h[i][0]++
								}
								for i := 0; i < hold; i++ {
									p.Put(ctx, h[i])
								}
							}
						},
					)
				},
			)
		}
	}
}
