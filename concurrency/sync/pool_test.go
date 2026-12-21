package sync

import (
	"context"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kylelemons/godebug/pretty"
	"github.com/tidwall/lotsa"
)

type intType int

func (i *intType) Reset() {
	*i = 0
}

func TestPool(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	pool := NewPool[*intType](ctx, "", func() *intType { var x intType; return &x }, WithBuffer(10))
	// These are set by the workers and checked afterwards: a t.Error from a worker would be fine, but a panic in one
	// takes down the whole test binary instead of failing this test.
	var gotNil, notReset atomic.Bool
	lotsa.Ops(
		1000000,
		runtime.NumCPU(),
		func(i, thread int) {
			x := pool.Get(ctx)
			if x == nil {
				gotNil.Store(true)
				return
			}
			if *x != 0 {
				notReset.Store(true)
			}
			// Dirty the value, so that the next Get of it only sees 0 if Put reset it.
			*x = 1
			pool.Put(ctx, x)
		},
	)
	if gotNil.Load() {
		t.Errorf("TestPool: Get returned nil")
	}
	if notReset.Load() {
		t.Errorf("TestPool: Get returned a value that Put did not reset")
	}
}

// nonResetter is a concrete type that does NOT implement Resetter.
type nonResetter struct {
	val int
}

// noResetBuf is a buffer-shaped value type without Reset(). Converting it to an interface would copy its slice header to
// the heap, so a Put that boxed it would allocate.
type noResetBuf struct {
	b []byte
}

func TestPoolReset(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tests := []struct {
		name string
		fn   func(t *testing.T, name string)
	}{
		{
			name: "Success: a value type with a pointer receiver Reset is reset",
			fn: func(t *testing.T, name string) {
				p := NewPool(ctx, "", func() valueResetter { return valueResetter{} }, WithBuffer(1))
				p.Put(ctx, valueResetter{n: 5})
				if diff := pretty.Compare(valueResetter{}, p.Get(ctx)); diff != "" {
					t.Errorf("TestPoolReset(%s): -want/+got:\n%s", name, diff)
				}
			},
		},
		{
			name: "Success: a value type with a value receiver Reset is reset",
			fn: func(t *testing.T, name string) {
				p := NewPool(ctx, "", func() valueReceiverResetter { return valueReceiverResetter{n: new(int)} }, WithBuffer(1))
				n := 5
				p.Put(ctx, valueReceiverResetter{n: &n})
				p.Get(ctx)
				if n != 0 {
					t.Errorf("TestPoolReset(%s): got n == %d, want 0", name, n)
				}
			},
		},
		{
			name: "Success: a pointer type with Reset is reset",
			fn: func(t *testing.T, name string) {
				p := NewPool(ctx, "", func() *intType { var x intType; return &x }, WithBuffer(1))
				x := intType(5)
				p.Put(ctx, &x)
				if got := p.Get(ctx); *got != 0 {
					t.Errorf("TestPoolReset(%s): got %d, want 0", name, *got)
				}
			},
		},
		{
			name: "Success: a value type without Reset is put back unchanged",
			fn: func(t *testing.T, name string) {
				p := NewPool(ctx, "", func() nonResetter { return nonResetter{} }, WithBuffer(1))
				p.Put(ctx, nonResetter{val: 5})
				if diff := pretty.Compare(nonResetter{val: 5}, p.Get(ctx)); diff != "" {
					t.Errorf("TestPoolReset(%s): -want/+got:\n%s", name, diff)
				}
			},
		},
		{
			name: "Success: Pool[Resetter] calls Reset on concrete Resetter",
			fn: func(t *testing.T, name string) {
				p := NewPool[Resetter](ctx, "", func() Resetter { var x intType; return &x }, WithBuffer(1))
				v := p.Get(ctx).(*intType)
				*v = 42
				p.Put(ctx, v)
				got := p.Get(ctx).(*intType)
				if *got != 0 {
					t.Errorf("TestPoolReset(%s): got %d, want 0", name, *got)
				}
			},
		},
		{
			name: "Success: Pool[any] does not panic for non-Resetter value",
			fn: func(t *testing.T, name string) {
				p := NewPool[any](ctx, "", func() any { return &nonResetter{} }, WithBuffer(1))
				v := p.Get(ctx).(*nonResetter)
				v.val = 99
				p.Put(ctx, v)
				got := p.Get(ctx).(*nonResetter)
				if got.val != 99 {
					t.Errorf("TestPoolReset(%s): got val == %d, want 99", name, got.val)
				}
			},
		},
		{
			name: "Success: Pool[any] resets Resetter but leaves non-Resetter unchanged",
			fn: func(t *testing.T, name string) {
				p := NewPool[any](ctx, "", func() any { var x intType; return &x }, WithBuffer(2))
				r := p.Get(ctx).(*intType)
				*r = 10
				p.Put(ctx, r)
				nr := &nonResetter{val: 77}
				p.Put(ctx, nr)

				var sawReset, sawNonResetter bool
				for i := 0; i < 2; i++ {
					v := p.Get(ctx)
					switch x := v.(type) {
					case *intType:
						if *x != 0 {
							t.Errorf("TestPoolReset(%s): Resetter value not reset: got %d, want 0", name, *x)
						}
						sawReset = true
					case *nonResetter:
						if x.val != 77 {
							t.Errorf("TestPoolReset(%s): nonResetter value changed: got %d, want 77", name, x.val)
						}
						sawNonResetter = true
					}
				}
				if !sawReset {
					t.Errorf("TestPoolReset(%s): never saw Resetter value", name)
				}
				if !sawNonResetter {
					t.Errorf("TestPoolReset(%s): never saw nonResetter value", name)
				}
			},
		},
	}

	for _, test := range tests {
		test.fn(t, test.name)
	}
}

// getPutAllocs returns the allocations of one Get and Put on a buffered Pool of T. The buffer makes every Get a hit, so
// the count is what Put costs, including any Reset().
func getPutAllocs[T any](ctx context.Context, n func() T) float64 {
	p := NewPool(ctx, "", n, WithBuffer(1))
	p.Put(ctx, n())
	return testing.AllocsPerRun(1000, func() {
		p.Put(ctx, p.Get(ctx))
	})
}

// TestPoolPutAllocs pins what a Put costs for each kind of T: only a value type whose Reset() has a pointer receiver
// allocates, because Reset needs the address of a copy that then escapes to the heap.
func TestPoolPutAllocs(t *testing.T) {
	// Sequential: it measures allocations.
	if raceEnabled {
		t.Skip("the race detector adds allocations, so the counts do not hold")
	}
	ctx := t.Context()

	tests := []struct {
		name   string
		allocs func() float64
		want   float64
	}{
		{
			name: "Success: a value type without Reset allocates nothing",
			allocs: func() float64 {
				return getPutAllocs(ctx, func() noResetBuf { return noResetBuf{b: make([]byte, 0, 64)} })
			},
			want: 0,
		},
		{
			name:   "Success: a pointer type with Reset allocates nothing",
			allocs: func() float64 { return getPutAllocs(ctx, func() *intType { var x intType; return &x }) },
			want:   0,
		},
		{
			name:   "Success: an interface type holding a Resetter allocates nothing",
			allocs: func() float64 { return getPutAllocs(ctx, func() Resetter { var x intType; return &x }) },
			want:   0,
		},
		{
			name:   "Success: an interface type holding a value without Reset allocates nothing",
			allocs: func() float64 { return getPutAllocs(ctx, func() any { return &nonResetter{} }) },
			want:   0,
		},
		{
			name: "Success: a pointer-shaped value type with a value receiver Reset allocates nothing",
			allocs: func() float64 {
				return getPutAllocs(ctx, func() valueReceiverResetter { return valueReceiverResetter{n: new(int)} })
			},
			want: 0,
		},
		{
			name: "Success: a value type with a pointer receiver Reset allocates once",
			allocs: func() float64 {
				return getPutAllocs(ctx, func() sliceResetter { return sliceResetter{b: make([]byte, 0, 64)} })
			},
			want: 1,
		},
	}

	for _, test := range tests {
		if got := test.allocs(); got != test.want {
			t.Errorf("TestPoolPutAllocs(%s): got %v allocs per Get+Put, want %v", test.name, got, test.want)
		}
	}
}

// TestGet checks that Get uses values held for other Ps before it creates one.
func TestGet(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tests := []struct {
		name string
		// size is the WithBuffer() size. 0 means no buffer.
		size int
		// gets is how many times Get is called.
		gets int
		// wantNew is how many of those Gets must create a value.
		wantNew int
		// zero uses a zero value Pool instead of one made with NewPool().
		zero bool
		// wantPanic is if a Get must panic.
		wantPanic bool
	}{
		{name: "Success: without a buffer every Get on an empty pool creates a value", size: 0, gets: 3, wantNew: 3},
		{name: "Success: a full buffer serves a Get from every shard", size: 64, gets: 64, wantNew: 0},
		{name: "Success: Gets past the buffer create values", size: 64, gets: 70, wantNew: 6},
		{name: "Error: Get on a zero value Pool panics", gets: 1, zero: true, wantPanic: true},
	}

	for _, test := range tests {
		created := 0
		p := NewPool(ctx, "", func() *int { created++; return new(int) }, WithBuffer(test.size))
		if test.zero {
			p = &Pool[*int]{}
		}
		if p.buffer != nil {
			// NewPool() makes a shard per P, which is a single shard on a machine with one P, and then no Get has to look
			// past its own shard. Fix the shards at 8 so that most of the values are always in shards this goroutine's P
			// does not use.
			p.buffer = newBuffer[*int](test.size, 8)
			for _, s := range p.buffer.shards {
				for s.put(new(int)) {
				}
			}
		}
		panicked := panics(
			func() {
				for i := 0; i < test.gets; i++ {
					if p.Get(ctx) == nil {
						t.Errorf("TestGet(%s): Get returned nil", test.name)
					}
				}
			},
		)
		if panicked != test.wantPanic {
			t.Errorf("TestGet(%s): got panic == %v, want panic == %v", test.name, panicked, test.wantPanic)
			continue
		}
		if created != test.wantNew {
			t.Errorf("TestGet(%s): created %d values, want %d", test.name, created, test.wantNew)
		}
	}
}

// TestGetOrder checks the order Get looks in when its own shard is empty: the sync.Pool first, and only then the
// shards of the other Ps.
func TestGetOrder(t *testing.T) {
	// Sequential: it depends on values staying in the sync.Pool, which a garbage collection forced by another test
	// (TestCleanup does that) could empty.
	if raceEnabled {
		t.Skip("the race detector makes sync.Pool drop values at random")
	}
	ctx := t.Context()

	const (
		pooled   = 1
		buffered = 2
	)

	// With one more shard than there are Ps, no P has the last shard as its own. A value put only there can never be
	// found by a Get in its own shard, on whichever P the Get runs: it is only reachable by stealing.
	shards := runtime.GOMAXPROCS(0) + 1

	// A garbage collection can still empty the sync.Pool between our Put and Get, in which case getting the buffered
	// value is right. That cannot keep happening, so it only fails if no attempt gets the pooled value. If Get looked
	// in the other shards first, every attempt would get the buffered one.
	const attempts = 5
	for i := 0; i < attempts; i++ {
		p := NewPool(ctx, "", func() *int { return new(int) }, WithBuffer(shards))
		p.buffer = newBuffer[*int](shards, shards)
		v := buffered
		if !p.buffer.shards[shards-1].put(&v) {
			t.Fatalf("TestGetOrder: could not fill the last shard")
		}
		// The first value a P puts in a sync.Pool can only be taken by that P. The second can be taken from any P, so
		// two keep this working if we are moved to another P before the Get.
		for j := 0; j < 2; j++ {
			v := pooled
			p.p.Put(&v)
		}

		if got := *p.Get(ctx); got == pooled {
			return
		}
	}
	t.Errorf("TestGetOrder: Get never used the value in the sync.Pool before the values in the other shards, in %d attempts", attempts)
}

func TestCleanup(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	pool := NewPool[*int](ctx, "", func() *int { var x int; return &x }, WithBuffer(1))

	v := NewCleanup[int](ctx, pool)
	x := v.V()
	*x = 1

	if got := pool.buffer.shards[0].state.Load(); got != 0 {
		t.Fatalf("pool buffer not empty: state %d", got)
	}
	// Until here v is reachable, so a GC that ran on its own cannot have put the value back before the check above.
	runtime.KeepAlive(v)
	v = nil

	// The cleanup runs on another goroutine some time after a GC notices v is gone, so keep collecting until the value
	// shows up instead of guessing how long that takes.
	var buffered *int
	ok := false
	for deadline := time.Now().Add(10 * time.Second); !ok && time.Now().Before(deadline); {
		runtime.GC()
		time.Sleep(time.Millisecond)
		buffered, ok = pool.buffer.steal()
	}
	if !ok {
		t.Fatalf("pool buffer empty after GC")
	}
	if *buffered != 1 {
		t.Fatalf("buffered value not 1: %d", *buffered)
	}
}
