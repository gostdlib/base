package worker_test

import (
	"path"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/gostdlib/base/concurrency/worker"
	"github.com/gostdlib/base/context"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestSubpoolRunningMetrics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader := sdkmetric.NewManualReader()
		ctx := context.SetMeterProvider(t.Context(), sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
		parent, err := worker.New(ctx, "parent", worker.WithSize(1))
		if err != nil {
			t.Fatal(err)
		}
		defer parent.Close(ctx)
		child := parent.Sub(ctx, "child")
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		block := func() { <-release }

		synctest.Wait() // The parent's static worker is idle.
		child.Submit(ctx, block)
		parent.Submit(ctx, func() {}) // Spawn a dynamic worker owned by the parent.
		parent.Wait()
		synctest.Wait()
		child.Submit(ctx, block) // Reuse the idle dynamic worker.
		synctest.Wait()

		checkRunning := func(want int64) {
			t.Helper()
			var data metricdata.ResourceMetrics
			if err := reader.Collect(ctx, &data); err != nil {
				t.Fatal(err)
			}
			got := make(map[string]int64)
			for _, scope := range data.ScopeMetrics {
				for _, m := range scope.Metrics {
					if m.Name == "static_running" || m.Name == "dynamic_running" {
						got[path.Base(scope.Scope.Name)+"/"+m.Name] = m.Data.(metricdata.Sum[int64]).DataPoints[0].Value
					}
				}
			}
			for _, name := range []string{"static_running", "dynamic_running"} {
				if v, ok := got["child/"+name]; !ok || v != want {
					t.Errorf("child %s = %d (present %t), want %d", name, v, ok, want)
				}
				if v := got["parent/"+name]; v != 0 {
					t.Errorf("parent %s = %d, want 0", name, v)
				}
			}
		}
		checkRunning(1)
		unblock()
		child.Wait()
		checkRunning(0)
	})
}
