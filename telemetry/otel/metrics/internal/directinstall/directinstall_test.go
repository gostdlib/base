package directinstall

import (
	"strings"
	"testing"

	"github.com/gostdlib/base/concurrency/worker"
	"github.com/gostdlib/base/internal/meterstate"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// TestSetMeterProvider checks that a worker pool created before a provider is installed with otel.SetMeterProvider
// directly, which never calls meterstate.MarkInstalled, catches up on its next measurement.
func TestSetMeterProvider(t *testing.T) {
	// Not parallel: installs the process-wide OTel meter provider, which can happen only once per process.
	if meterstate.Installed() {
		t.Fatalf("TestSetMeterProvider: a meter provider is already installed, want none before this test")
	}
	ctx := t.Context()

	pool, err := worker.New(ctx, "direct", worker.WithSize(2))
	if err != nil {
		t.Fatalf("TestSetMeterProvider: worker.New() err == %s, want err == nil", err)
	}
	defer pool.Close(ctx)
	release := make(chan struct{})
	started := make(chan struct{})
	if !pool.Submit(ctx, func() { close(started); <-release }) {
		t.Fatalf("TestSetMeterProvider: Submit() == false, want true")
	}
	<-started

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer mp.Shutdown(ctx)
	otel.SetMeterProvider(mp)

	// No hook ran, so nothing is reported until the pool's next measurement.
	got := collect(t, reader)
	if v := got["static_exists"]; v != 0 {
		t.Errorf("TestSetMeterProvider: before the next measurement, static_exists == %d, want 0", v)
	}

	// Ending the job records its -1, which finds the provider installed and catches up first.
	close(release)
	pool.Wait()

	got = collect(t, reader)
	if v := got["static_exists"]; v != 2 {
		t.Errorf("TestSetMeterProvider: static_exists == %d, want 2", v)
	}
	if v := got["static_running"] + got["dynamic_running"]; v != 0 {
		t.Errorf("TestSetMeterProvider: static_running + dynamic_running == %d, want 0", v)
	}
	if v := got["dynamic_exists"]; v < 0 {
		t.Errorf("TestSetMeterProvider: dynamic_exists == %d, want >= 0", v)
	}
	if got := meterstate.HookCount(); got != 0 {
		t.Errorf("TestSetMeterProvider: HookCount() == %d, want 0 (the lazy transition fires every pending hook)", got)
	}
}

// collect returns the int64 sums of the "direct" worker pool in reader keyed by metric name.
func collect(t *testing.T, reader *sdkmetric.ManualReader) map[string]int64 {
	t.Helper()
	var data metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &data); err != nil {
		t.Fatalf("TestSetMeterProvider: Collect() err == %s, want err == nil", err)
	}
	got := map[string]int64{}
	for _, scope := range data.ScopeMetrics {
		if !strings.HasSuffix(scope.Scope.Name, "/direct") {
			continue
		}
		for _, m := range scope.Metrics {
			if d, ok := m.Data.(metricdata.Sum[int64]); ok {
				for _, dp := range d.DataPoints {
					got[m.Name] += dp.Value
				}
			}
		}
	}
	return got
}
