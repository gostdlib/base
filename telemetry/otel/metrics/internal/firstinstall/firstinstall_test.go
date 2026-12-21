package firstinstall

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	bsync "github.com/gostdlib/base/concurrency/sync"
	"github.com/gostdlib/base/concurrency/worker"
	"github.com/gostdlib/base/context"
	"github.com/gostdlib/base/internal/meterstate"
	"github.com/gostdlib/base/telemetry/otel/metrics"
	"github.com/kylelemons/godebug/pretty"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// upDowns are the worker pool UpDownCounters, which must never report a negative value.
var upDowns = []string{"static_exists", "static_running", "dynamic_exists", "dynamic_running"}

// TestSet checks that instruments created from metrics.Default() before the first metrics.Set() report through the
// provider Set installs, and that a worker pool created before installation reports its exact state after it.
func TestSet(t *testing.T) {
	// Not parallel: installs the process-wide OTel meter provider, which can happen only once per process.
	if meterstate.Installed() {
		t.Fatalf("TestSet: a meter provider is already installed, want none before this test")
	}
	ctx := t.Context()

	// Before installation: a sync.Pool (with a meter option, which NewPool forwards) and an observable gauge with a
	// callback.
	pool := bsync.NewPool(ctx, "early", func() *int { return new(int) }, bsync.WithMeterOptions(metric.WithInstrumentationVersion("v1")))
	meter := metrics.Default().Meter("firstinstall")
	gauge, err := meter.Int64ObservableGauge("early_gauge")
	if err != nil {
		t.Fatalf("TestSet: Int64ObservableGauge() err == %s, want err == nil", err)
	}
	_, err = meter.RegisterCallback(
		func(_ context.Context, o metric.Observer) error {
			o.ObserveInt64(gauge, 7)
			return nil
		},
		gauge,
	)
	if err != nil {
		t.Fatalf("TestSet: RegisterCallback() err == %s, want err == nil", err)
	}

	// A pool with 2 static runners and 3 jobs in flight across the installation, so at least 1 runs on a dynamic
	// runner. A Submit can also spawn a dynamic runner when a static one is not yet waiting, so the exact split is
	// read from the pool. Its runner timeout outlasts the checks made right after installation.
	early := newPool(t, "early", 500*time.Millisecond)
	release := make(chan struct{})
	started := make(chan struct{}, 3)
	for i := 0; i < 3; i++ {
		if !early.Submit(ctx, func() { started <- struct{}{}; <-release }) {
			t.Fatalf("TestSet: Submit() == false, want true")
		}
	}
	for i := 0; i < 3; i++ {
		<-started
	}

	// A pool closed before installation must leave the hook registry and report nothing.
	hooks := meterstate.HookCount()
	closed, err := worker.New(ctx, "closed", worker.WithSize(2)) // Not newPool: it is closed here, not at cleanup.
	if err != nil {
		t.Fatalf("TestSet: worker.New(closed) err == %s, want err == nil", err)
	}
	if got := meterstate.HookCount(); got != hooks+1 {
		t.Fatalf("TestSet: HookCount() after creating a pending pool == %d, want %d", got, hooks+1)
	}
	if err := closed.Close(ctx); err != nil {
		t.Fatalf("TestSet: Close() err == %s, want err == nil", err)
	}
	if got := meterstate.HookCount(); got != hooks {
		t.Errorf("TestSet: HookCount() after Close == %d, want %d", got, hooks)
	}

	// A pool hammered with Submits while the provider is installed.
	hammer := newPool(t, "hammer", 10*time.Millisecond)
	const submitters, jobs = 8, 500
	var ran atomic.Int64
	g := worker.Default().Group()
	for i := 0; i < submitters; i++ {
		g.Go(ctx, func(ctx context.Context) error {
			for j := 0; j < jobs; j++ {
				hammer.Submit(ctx, func() { ran.Add(1) })
			}
			return nil
		})
	}

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer mp.Shutdown(ctx)
	metrics.Set(mp)

	if got := meterstate.HookCount(); got != 0 {
		t.Errorf("TestSet: HookCount() after Set == %d, want 0", got)
	}

	// Right after installation the install hook has reported the in-flight state of the early pool.
	dynamic := int64(early.GoRoutines() - 2)
	got := collect(t, reader)
	checkNonNegative(t, "after Set", got)
	if v := got["early/static_exists"]; v != 2 {
		t.Errorf("TestSet: after Set, early static_exists == %d, want 2", v)
	}
	if v := got["early/static_running"] + got["early/dynamic_running"]; v != 3 {
		t.Errorf("TestSet: after Set, early static_running + dynamic_running == %d, want 3", v)
	}
	if v := got["early/dynamic_exists"]; v != dynamic || v < 1 {
		t.Errorf("TestSet: after Set, early dynamic_exists == %d, want %d (>= 1)", v, dynamic)
	}
	if v := got["early/dynamic_total"]; v < dynamic {
		t.Errorf("TestSet: after Set, early dynamic_total == %d, want >= %d (spawns before installation are caught up)", v, dynamic)
	}

	// The early instruments created outside the worker report too.
	v := pool.Get(ctx)
	pool.Put(ctx, v)

	close(release)
	early.Wait()
	waitGoroutines(t, early, 2)
	if err := g.Wait(ctx); err != nil {
		t.Fatalf("TestSet: submitters err == %s, want err == nil", err)
	}
	hammer.Wait()
	waitGoroutines(t, hammer, 2)
	if got := ran.Load(); got != submitters*jobs {
		t.Errorf("TestSet: hammer ran %d jobs, want %d", got, submitters*jobs)
	}

	got = collect(t, reader)
	checkNonNegative(t, "at the end", got)
	want := map[string]int64{
		"pool/get_calls":     1,
		"pool/put_calls":     1,
		"pool/new_allocated": 1,
		"gauge/early_gauge":  7,

		"early/static_exists":   2,
		"early/static_running":  0,
		"early/dynamic_exists":  0,
		"early/dynamic_running": 0,

		"hammer/static_exists":   2,
		"hammer/static_running":  0,
		"hammer/dynamic_exists":  0,
		"hammer/dynamic_running": 0,

		"closed/static_exists":   0,
		"closed/static_running":  0,
		"closed/dynamic_exists":  0,
		"closed/dynamic_running": 0,
	}
	for k := range got {
		if strings.HasSuffix(k, "/dynamic_total") {
			delete(got, k) // Spawn counts depend on scheduling; early's was checked after Set.
		}
	}
	for k := range want {
		if _, ok := got[k]; !ok && want[k] == 0 {
			got[k] = 0 // A series that was never recorded is equivalent to 0.
		}
	}
	if diff := pretty.Compare(want, got); diff != "" {
		t.Errorf("TestSet: after Set -want/+got:\n%s", diff)
	}
}

// newPool returns a worker pool with 2 static runners and the given dynamic runner timeout, closed at test end.
func newPool(t *testing.T, name string, timeout time.Duration) *worker.Pool {
	t.Helper()
	p, err := worker.New(t.Context(), name, worker.WithSize(2), worker.WithRunnerTimeout(timeout))
	if err != nil {
		t.Fatalf("TestSet: worker.New(%s) err == %s, want err == nil", name, err)
	}
	t.Cleanup(func() { p.Close(t.Context()) })
	return p
}

// waitGoroutines waits for p's dynamic runners to time out, leaving want runners.
func waitGoroutines(t *testing.T, p *worker.Pool, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for p.GoRoutines() > want {
		if time.Now().After(deadline) {
			t.Fatalf("TestSet: GoRoutines() == %d, want %d", p.GoRoutines(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// collect returns the int64 values in reader keyed by "<short scope>/<metric>": "pool" for the sync.Pool, "gauge" for
// the observable gauge, and the worker pool's name for each worker pool.
func collect(t *testing.T, reader *sdkmetric.ManualReader) map[string]int64 {
	t.Helper()
	var data metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &data); err != nil {
		t.Fatalf("TestSet: Collect() err == %s, want err == nil", err)
	}

	got := map[string]int64{}
	for _, scope := range data.ScopeMetrics {
		var prefix string
		switch {
		case strings.HasSuffix(scope.Scope.Name, ":sync.Pool(*int)/early"):
			prefix = "pool/"
			if scope.Scope.Version != "v1" {
				t.Errorf("TestSet: sync.Pool meter version == %q, want %q", scope.Scope.Version, "v1")
			}
		case scope.Scope.Name == "firstinstall":
			prefix = "gauge/"
		case strings.HasSuffix(scope.Scope.Name, "/early"):
			prefix = "early/"
		case strings.HasSuffix(scope.Scope.Name, "/closed"):
			prefix = "closed/"
		case strings.HasSuffix(scope.Scope.Name, "/hammer"):
			prefix = "hammer/"
		default:
			continue
		}
		for _, m := range scope.Metrics {
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, dp := range d.DataPoints {
					got[prefix+m.Name] += dp.Value
				}
			case metricdata.Gauge[int64]:
				for _, dp := range d.DataPoints {
					got[prefix+m.Name] += dp.Value
				}
			}
		}
	}
	return got
}

// checkNonNegative fails the test if any worker pool UpDownCounter in got is negative.
func checkNonNegative(t *testing.T, when string, got map[string]int64) {
	t.Helper()
	for _, pool := range []string{"early", "closed", "hammer"} {
		for _, name := range upDowns {
			if v := got[pool+"/"+name]; v < 0 {
				t.Errorf("TestSet: %s, %s %s == %d, want >= 0", when, pool, name, v)
			}
		}
	}
}
