package meterstate

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/kylelemons/godebug/pretty"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
)

// ctxKey identifies a context in the adds a fakeInstrument records.
type ctxKey struct{}

// fakeAdd is one recorded Add: the ctxKey value of its context and the increment.
type fakeAdd struct {
	value any
	incr  int64
}

// fakeInstrument records every Add and keeps their sum.
type fakeInstrument struct {
	mu   sync.Mutex
	adds []fakeAdd
	sum  atomic.Int64
}

func (f *fakeInstrument) Add(ctx context.Context, incr int64, _ ...metric.AddOption) {
	f.sum.Add(incr)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.adds = append(f.adds, fakeAdd{value: ctx.Value(ctxKey{}), incr: incr})
}

func (f *fakeInstrument) got() []fakeAdd {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeAdd(nil), f.adds...)
}

// hooked reports whether id is in the hook registry.
func hooked(id uint64) bool {
	hooks.mu.Lock()
	defer hooks.mu.Unlock()
	_, ok := hooks.m[id]
	return ok
}

// requireNotInstalled fails the test if a provider is installed, which the pending cases depend on. Nothing in this
// package's tests installs one.
func requireNotInstalled(t *testing.T, name string) {
	t.Helper()
	if Installed() {
		t.Fatalf("%s: a meter provider is installed as the OTel global, want none in this test binary", name)
	}
}

func TestGoLive(t *testing.T) {
	t.Parallel()
	requireNotInstalled(t, "TestGoLive")

	tests := []struct {
		name     string
		provider metric.MeterProvider
		// wantBefore and wantAfter are the adds each instrument has seen before and after goLive.
		wantBefore [2][]fakeAdd
		wantAfter  [2][]fakeAdd
	}{
		{
			name:     "Success: a group from a live provider writes straight through and goLive emits nothing",
			provider: noop.NewMeterProvider(),
			wantBefore: [2][]fakeAdd{
				{{value: "a", incr: 1}, {value: "a", incr: 1}, {value: "a", incr: 1}},
				{{value: "b", incr: 1}, {value: "b", incr: 1}, {value: "b", incr: -1}},
			},
			wantAfter: [2][]fakeAdd{
				{{value: "a", incr: 1}, {value: "a", incr: 1}, {value: "a", incr: 1}, {value: "late", incr: -1}},
				{{value: "b", incr: 1}, {value: "b", incr: 1}, {value: "b", incr: -1}, {value: "late", incr: -1}},
			},
		},
		{
			name:     "Success: a group from the pending placeholder shadows adds and goLive emits each net value once",
			provider: otel.GetMeterProvider(),
			wantAfter: [2][]fakeAdd{
				{{incr: 3}, {value: "late", incr: -1}},
				{{incr: 1}, {value: "late", incr: -1}},
			},
		},
	}

	for _, test := range tests {
		g := NewGroup(test.provider)
		id := g.hook
		insts := [2]*fakeInstrument{{}, {}}
		a, b := g.Counter(insts[0]), g.Counter(insts[1])

		ca := context.WithValue(t.Context(), ctxKey{}, "a")
		cb := context.WithValue(t.Context(), ctxKey{}, "b")
		a.Add(ca, 1)
		a.Add(ca, 1)
		a.Add(ca, 1)
		b.Add(cb, 1)
		b.Add(cb, 1)
		b.Add(cb, -1)

		for i, inst := range insts {
			if diff := pretty.Compare(test.wantBefore[i], inst.got()); diff != "" {
				t.Errorf("TestGoLive(%s): instrument %d before goLive -want/+got:\n%s", test.name, i, diff)
			}
		}

		g.goLive()
		g.goLive() // A second transition must not emit again.

		late := context.WithValue(t.Context(), ctxKey{}, "late")
		a.Add(late, -1)
		b.Add(late, -1)

		for i, inst := range insts {
			if diff := pretty.Compare(test.wantAfter[i], inst.got()); diff != "" {
				t.Errorf("TestGoLive(%s): instrument %d after goLive -want/+got:\n%s", test.name, i, diff)
			}
		}
		if !g.Live() {
			t.Errorf("TestGoLive(%s): Live() == false, want true", test.name)
		}
		if id != 0 && hooked(id) {
			t.Errorf("TestGoLive(%s): hook still registered after goLive, want removed", test.name)
		}
		if a.Shadow() != 0 || b.Shadow() != 0 {
			t.Errorf("TestGoLive(%s): shadows == %d, %d after goLive, want 0, 0", test.name, a.Shadow(), b.Shadow())
		}
	}
}

func TestClose(t *testing.T) {
	t.Parallel()
	requireNotInstalled(t, "TestClose")

	g := NewGroup(otel.GetMeterProvider())
	id := g.hook
	if id == 0 || !hooked(id) {
		t.Fatalf("TestClose: pending group has no registered hook, want one")
	}
	inst := &fakeInstrument{}
	c := g.Counter(inst)
	c.Add(t.Context(), 1)

	g.Close()
	if hooked(id) {
		t.Errorf("TestClose: hook still registered after Close, want removed")
	}
	c.Add(t.Context(), -1)
	if got := inst.got(); len(got) != 0 {
		t.Errorf("TestClose: instrument saw %v while pending, want no adds", got)
	}
	if got := c.Shadow(); got != 0 {
		t.Errorf("TestClose: shadow == %d, want 0", got)
	}
}

func TestAdd(t *testing.T) {
	t.Parallel()
	requireNotInstalled(t, "TestAdd")

	const (
		workers    = 16
		iterations = 2000
	)

	g := NewGroup(otel.GetMeterProvider())
	inst := &fakeInstrument{}
	c := g.Counter(inst)

	// Every worker makes +1/-1 pairs and leaves one +1 outstanding, while goLive runs part way through. However the
	// adds interleave with the transition, the instrument must end at exactly workers.
	start := make(chan struct{})
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			c.Add(t.Context(), 1)
			for i := 0; i < iterations; i++ {
				c.Add(t.Context(), 1)
				c.Add(t.Context(), -1)
			}
		}()
	}
	close(start)
	g.goLive()
	wg.Wait()

	if got := inst.sum.Load(); got != workers {
		t.Errorf("TestAdd: instrument sum == %d, want %d", got, workers)
	}
	if got := c.Shadow(); got != 0 {
		t.Errorf("TestAdd: shadow == %d, want 0", got)
	}
}

func TestRelease(t *testing.T) {
	t.Parallel()
	requireNotInstalled(t, "TestRelease")

	tests := []struct {
		name     string
		provider metric.MeterProvider
		// shadow is the net count the counter holds when it is released.
		shadow int64
		// wantRetained is the number of counters the group keeps after the release.
		wantRetained int
		// wantCatchUp is what goLive must emit for the released counter.
		wantCatchUp []fakeAdd
	}{
		{
			name:     "Success: a released counter with a zero shadow is no longer retained",
			provider: otel.GetMeterProvider(),
		},
		{
			name:         "Success: a released counter with a non-zero shadow is retained until the catch-up emits it",
			provider:     otel.GetMeterProvider(),
			shadow:       2,
			wantRetained: 1,
			wantCatchUp:  []fakeAdd{{incr: 2}},
		},
		{
			name:     "Success: releasing a counter of a live group does nothing",
			provider: noop.NewMeterProvider(),
		},
	}

	for _, test := range tests {
		g := NewGroup(test.provider)
		inst := &fakeInstrument{}
		c := g.Counter(inst)
		if test.shadow != 0 {
			c.Add(t.Context(), test.shadow)
		}

		c.Release()
		c.Release() // A second release must not change anything.
		if got := g.Retained(); got != test.wantRetained {
			t.Errorf("TestRelease(%s): Retained() == %d, want %d", test.name, got, test.wantRetained)
		}

		// Clear any adds a live group wrote through, leaving only what the catch-up emits.
		inst.mu.Lock()
		inst.adds = nil
		inst.mu.Unlock()
		g.goLive()
		if diff := pretty.Compare(test.wantCatchUp, inst.got()); diff != "" {
			t.Errorf("TestRelease(%s): catch-up -want/+got:\n%s", test.name, diff)
		}
		g.Close()
	}
}
