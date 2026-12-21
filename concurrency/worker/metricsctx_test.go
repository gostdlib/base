package worker

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gostdlib/base/concurrency/worker/internal/heap"
	"github.com/gostdlib/base/internal/meterstate"
	"github.com/kylelemons/godebug/pretty"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/embedded"
	"go.opentelemetry.io/otel/metric/noop"
)

// ctxKey identifies the submitter's context in the contexts a fakeCounter records.
type ctxKey struct{}

// fakeAdd is one recorded Add: the ctxKey value of the context it was given and the increment.
type fakeAdd struct {
	value any
	incr  int64
}

// fakeCounter is a metric.Int64UpDownCounter that records every Add.
type fakeCounter struct {
	embedded.Int64UpDownCounter

	mu   sync.Mutex
	adds []fakeAdd
}

func (f *fakeCounter) Add(ctx context.Context, incr int64, _ ...metric.AddOption) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.adds = append(f.adds, fakeAdd{value: ctx.Value(ctxKey{}), incr: incr})
}

func (f *fakeCounter) Enabled(context.Context) bool {
	return true
}

func (f *fakeCounter) got() []fakeAdd {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeAdd(nil), f.adds...)
}

// fakeMetrics returns poolMetrics that send the running counters to running and the exists counters to exists. When
// pending is true their group is built from the OTel placeholder, so measurements are shadowed.
func fakeMetrics(running, exists metric.Int64UpDownCounter, pending bool) *poolMetrics {
	var mp metric.MeterProvider = noop.NewMeterProvider()
	if pending {
		mp = otel.GetMeterProvider()
	}
	return newPoolCounters(meterstate.NewGroup(mp), exists, running, exists, running, noop.Int64Counter{})
}

func TestRunJob(t *testing.T) {
	t.Parallel()

	// The pending case relies on no provider being installed in this test binary; nothing in package worker installs one.
	if meterstate.Installed() {
		t.Fatalf("TestRunJob: a meter provider is installed as the OTel global, want none in this test binary")
	}

	tests := []struct {
		name string
		// pool returns the pool to submit to, derived from root.
		pool func(ctx context.Context, root *Pool) *Pool
		// pending marks the pool's instruments as created from the OTel placeholder before installation.
		pending     bool
		wantCounted bool
	}{
		{
			name:        "Success: a job submitted to a root pool passes its submit context to both running updates",
			pool:        func(ctx context.Context, root *Pool) *Pool { return root },
			wantCounted: true,
		},
		{
			name:        "Success: a job submitted to a Limited pool passes its submit context to both running updates",
			pool:        func(ctx context.Context, root *Pool) *Pool { return root.Limited(ctx, "", 1) },
			wantCounted: true,
		},
		{
			name:        "Success: a job submitted to a Sub pool passes its submit context to both running updates",
			pool:        func(ctx context.Context, root *Pool) *Pool { return root.Sub(ctx, "") },
			wantCounted: true,
		},
		{
			name:    "Success: a pool whose instruments wait on the OTel placeholder keeps the running pair in its shadow before a provider is installed",
			pool:    func(ctx context.Context, root *Pool) *Pool { return root },
			pending: true,
		},
	}

	for _, test := range tests {
		root, err := New(t.Context(), "", WithSize(1))
		if err != nil {
			t.Fatalf("TestRunJob(%s): New() err == %s, want err == nil", test.name, err)
		}
		p := test.pool(t.Context(), root)
		running := &fakeCounter{}
		p.metrics = fakeMetrics(running, noop.Int64UpDownCounter{}, test.pending)

		ctx := context.WithValue(t.Context(), ctxKey{}, test.name)
		if !p.Submit(ctx, func() {}) {
			t.Errorf("TestRunJob(%s): Submit() == false, want true", test.name)
			root.Close(t.Context())
			continue
		}
		p.Wait()
		root.Close(t.Context())

		var want []fakeAdd
		if test.wantCounted {
			want = []fakeAdd{{value: test.name, incr: 1}, {value: test.name, incr: -1}}
		}
		if diff := pretty.Compare(want, running.got()); diff != "" {
			t.Errorf("TestRunJob(%s): running adds -want/+got:\n%s", test.name, diff)
		}
		if got := p.metrics.StaticRunning.Shadow() + p.metrics.DynamicRunning.Shadow(); got != 0 {
			t.Errorf("TestRunJob(%s): running shadow == %d, want 0", test.name, got)
		}
	}
}

func TestRun(t *testing.T) {
	t.Parallel()

	// The pending cases rely on no provider being installed in this test binary; nothing in package worker installs one.
	if meterstate.Installed() {
		t.Fatalf("TestRun: a meter provider is installed as the OTel global, want none in this test binary")
	}

	tests := []struct {
		name        string
		timeout     time.Duration
		pending     bool
		wantCounted bool
	}{
		{
			name:        "Success: a static runner with live instruments records its exists pair",
			wantCounted: true,
		},
		{
			name:        "Success: a dynamic runner with live instruments records its exists pair",
			timeout:     time.Minute,
			wantCounted: true,
		},
		{
			name:    "Success: a static runner whose instruments wait on the OTel placeholder keeps its exists pair in the shadow",
			pending: true,
		},
		{
			name:    "Success: a dynamic runner whose instruments wait on the OTel placeholder keeps its exists pair in the shadow",
			timeout: time.Minute,
			pending: true,
		},
	}

	for _, test := range tests {
		exists := &fakeCounter{}
		queue := make(chan runArgs)
		r := runner{queue: queue, timeout: test.timeout, goRoutines: &atomic.Int64{}, metrics: fakeMetrics(noop.Int64UpDownCounter{}, exists, test.pending)}
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.run()
		}()
		close(queue) // The runner returns once it sees the closed queue.
		<-done

		var want []fakeAdd
		if test.wantCounted {
			want = []fakeAdd{{incr: 1}, {incr: -1}}
		}
		if diff := pretty.Compare(want, exists.got()); diff != "" {
			t.Errorf("TestRun(%s): exists adds -want/+got:\n%s", test.name, diff)
		}
	}
}

func TestDoWork(t *testing.T) {
	t.Parallel()

	root, err := New(t.Context(), "", WithSize(1))
	if err != nil {
		t.Fatalf("TestDoWork: New() err == %s, want err == nil", err)
	}
	defer root.Close(t.Context())

	limited := root.Limited(t.Context(), "", 1)
	running := &fakeCounter{}
	limited.metrics = fakeMetrics(running, noop.Int64UpDownCounter{}, false)

	// Hold the only slot through a Sub pool that shares limited's semaphore but not its metrics, so the queued job
	// cannot reach the pool until after its submitter's ctx is cancelled.
	release := make(chan struct{})
	if !limited.Sub(t.Context(), "").Submit(t.Context(), func() { <-release }) {
		t.Fatalf("TestDoWork: blocker Submit() == false, want true")
	}

	q := limited.PriorityQueue(1)
	defer q.Close()

	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), ctxKey{}, "queued"))
	var ran atomic.Bool
	if err := q.Submit(ctx, QJob{Work: func() { ran.Store(true) }}); err != nil {
		t.Fatalf("TestDoWork: Queue.Submit() err == %s, want err == nil", err)
	}
	cancel() // The job was accepted; cancelling its submitter must not drop it.
	close(release)

	wctx, wcancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer wcancel()
	if err := q.Wait(wctx); err != nil {
		t.Fatalf("TestDoWork: Queue.Wait() err == %s, want err == nil (the accepted job was dropped)", err)
	}
	limited.Wait()

	if !ran.Load() {
		t.Errorf("TestDoWork: job ran == false, want true")
	}
	want := []fakeAdd{{value: "queued", incr: 1}, {value: "queued", incr: -1}}
	if diff := pretty.Compare(want, running.got()); diff != "" {
		t.Errorf("TestDoWork: running adds -want/+got:\n%s", diff)
	}
}

func TestPop(t *testing.T) {
	t.Parallel()

	q := &queue{}
	for i := 0; i < 3; i++ {
		heap.Push(t.Context(), q, QJob{Priority: uint64(i + 1), Work: func() {}, ctx: t.Context()})
	}
	heap.Pop(t.Context(), q)

	if len(q.jobs) != 2 {
		t.Fatalf("TestPop: len(jobs) == %d, want 2", len(q.jobs))
	}
	vacated := q.jobs[:3][2]
	if vacated.Work != nil || vacated.ctx != nil {
		t.Errorf("TestPop: vacated slot still holds the popped job, want it cleared")
	}
}
