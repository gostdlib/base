package init

import (
	"testing"
	"time"

	"github.com/gostdlib/base/concurrency/background"
	"github.com/gostdlib/base/concurrency/worker"
	"github.com/gostdlib/base/context"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestDefaultsInit(t *testing.T) {
	// Not parallel: Service() replaces the process-wide default worker pool, background manager and meter provider.
	origPool, origTasks := worker.Default(), background.Default()
	t.Cleanup(func() {
		worker.Set(origPool)
		background.Set(origTasks)
	})

	newProvider := func() (*sdkmetric.MeterProvider, *sdkmetric.ManualReader) {
		r := sdkmetric.NewManualReader()
		mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(r))
		t.Cleanup(func() { mp.Shutdown(context.Background()) })
		return mp, r
	}
	base, _ := newProvider()
	other, otherReader := newProvider()

	// Install base first, so every case below runs after a provider is installed, whatever ran before this test.
	Service(InitArgs{Meta: Meta{Service: "test", Build: "v0.0.1"}}, WithMeterProvider(base))

	// The cases run in order: each starts from the defaults the one before it left.
	tests := []struct {
		name string
		// provider is passed with WithMeterProvider when not nil.
		provider metric.MeterProvider
		// reader, when not nil, must see an attempt of a task run on the default background manager afterwards.
		reader *sdkmetric.ManualReader
		// wantRebuild is true when the default pool and background manager must be replaced; otherwise both must be
		// unchanged.
		wantRebuild bool
	}{
		{
			name:     "Success: a repeated Service with the same provider keeps the defaults held by earlier contexts",
			provider: base,
		},
		{
			name: "Success: a repeated Service with no provider when one is installed keeps the defaults",
		},
		{
			name:        "Success: a Service with a different provider rebuilds the default pool and background manager on it",
			provider:    other,
			reader:      otherReader,
			wantRebuild: true,
		},
		{
			name:     "Success: a second Service with the same provider after a rebuild rebuilds nothing",
			provider: other,
		},
	}

	for i, test := range tests {
		// A context created before Service(), as one built at var-init would be.
		pre := context.Background()
		prePool, preTasks := context.Pool(pre), context.Tasks(pre)
		if prePool != worker.Default() || preTasks != background.Default() {
			t.Fatalf("TestDefaultsInit(%s): the context does not hold the current defaults", test.name)
		}

		var options []Option
		if test.provider != nil {
			options = append(options, WithMeterProvider(test.provider))
		}
		Service(InitArgs{Meta: Meta{Service: "test", Build: "v0.0.1"}}, options...)

		gotPool := worker.Default()
		if (gotPool != prePool) != test.wantRebuild {
			t.Errorf("TestDefaultsInit(%s): default pool replaced == %t, want %t", test.name, gotPool != prePool, test.wantRebuild)
		}
		if got := background.Default(); (got != preTasks) != test.wantRebuild {
			t.Errorf("TestDefaultsInit(%s): background manager replaced == %t, want %t", test.name, got != preTasks, test.wantRebuild)
		}
		if got := context.Pool(context.Background()); got != gotPool {
			t.Errorf("TestDefaultsInit(%s): context.Pool(context.Background()) after Service == %p, want %p", test.name, got, gotPool)
		}

		// The pool the earlier context holds must still run work: a replaced pool is not closed (a Submit on a closed
		// pool panics).
		ran := make(chan struct{})
		if !context.Pool(pre).Submit(pre, func() { close(ran) }) {
			t.Errorf("TestDefaultsInit(%s): Submit() on the earlier context's pool == false, want true", test.name)
			continue
		}
		select {
		case <-ran:
		case <-time.After(10 * time.Second):
			t.Errorf("TestDefaultsInit(%s): job on the earlier context's pool did not run", test.name)
		}

		if test.reader != nil {
			if got := taskAttempts(t, background.Default(), test.reader, i); got != 1 {
				t.Errorf("TestDefaultsInit(%s): task attempts on the new provider == %d, want 1", test.name, got)
			}
		}
	}
}

// taskAttempts fires a task named for case i once on tasks and returns the attempts reader recorded for it.
func taskAttempts(t *testing.T, tasks *background.Tasks, reader *sdkmetric.ManualReader, i int) int64 {
	t.Helper()
	name := "poolinit" + string(rune('a'+i))
	task, err := tasks.Schedule(t.Context(), name, background.Every(time.Hour), func(context.Context) error { return nil })
	if err != nil {
		t.Fatalf("TestDefaultsInit: Schedule() err == %s, want err == nil", err)
	}
	defer task.Stop(t.Context())
	if err := task.Fire(); err != nil {
		t.Fatalf("TestDefaultsInit: Fire() err == %s, want err == nil", err)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("TestDefaultsInit: Collect() err == %s, want err == nil", err)
	}
	var total int64
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			sum, ok := m.Data.(metricdata.Sum[int64])
			if m.Name != "background_task_attempts" || !ok {
				continue
			}
			for _, dp := range sum.DataPoints {
				if v, ok := dp.Attributes.Value("task.name"); ok && v.AsString() == name {
					total += dp.Value
				}
			}
		}
	}
	return total
}
