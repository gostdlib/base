package background

import (
	"context"
	"errors"
	"testing"
	"time"

	internalCtx "github.com/gostdlib/base/internal/context"
	"github.com/gostdlib/base/internal/meterstate"
	"github.com/gostdlib/base/retry/exponential"
	basetrace "github.com/gostdlib/base/telemetry/otel/trace"
	"github.com/gostdlib/base/telemetry/otel/trace/span"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func metricContext(ctx context.Context) (context.Context, *sdkmetric.ManualReader) {
	r := sdkmetric.NewManualReader()
	return internalCtx.SetMeterProvider(ctx, sdkmetric.NewMeterProvider(sdkmetric.WithReader(r))), r
}

// For histograms the returned value is the number of observations.
func readTaskMetrics(t *testing.T, r *sdkmetric.ManualReader, name string, kind Kind) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := r.Collect(t.Context(), &rm); err != nil {
		t.Fatal(err)
	}
	want := attribute.NewSet(attribute.String("task.name", name), attribute.String("task.kind", kind.String()))
	result := make(map[string]int64)
	for _, scope := range rm.ScopeMetrics {
		if scope.Scope.Name != "github.com/gostdlib/base/concurrency/background" {
			continue
		}
		for _, m := range scope.Metrics {
			var attrs attribute.Set
			switch a := m.Data.(type) {
			case metricdata.Sum[int64]:
				if len(a.DataPoints) != 1 {
					t.Fatalf("%s: got %d time series", m.Name, len(a.DataPoints))
				}
				result[m.Name], attrs = a.DataPoints[0].Value, a.DataPoints[0].Attributes
			case metricdata.Histogram[float64]:
				if len(a.DataPoints) != 1 || m.Unit != "ms" {
					t.Fatalf("%s: got %d time series, unit %q", m.Name, len(a.DataPoints), m.Unit)
				}
				result[m.Name], attrs = int64(a.DataPoints[0].Count), a.DataPoints[0].Attributes
			default:
				t.Fatalf("unexpected %s aggregation: %T", m.Name, a)
			}
			if !attrs.Equals(&want) {
				t.Fatalf("%s: labels %v, want %v", m.Name, attrs.ToSlice(), want.ToSlice())
			}
		}
	}
	return result
}

func TestPanickingAttemptTelemetry(t *testing.T) {
	ctx, reader := metricContext(t.Context())
	rec := tracetest.NewSpanRecorder()
	tracer := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)).Tracer("test")
	ctx, parent := tracer.Start(context.WithValue(ctx, basetrace.TracerKey, tracer), "registration")
	defer parent.End()
	obs := newTaskMetrics(ctx).acquire("refresh", KindSchedule)
	fail := errors.New("bad refresh")
	func() {
		defer func() {
			if got := recover(); got != fail {
				t.Fatalf("panic = %v, want the original error", got)
			}
		}()
		runCtx, sp := obs.start(ctx, Status{Name: "refresh", Kind: KindSchedule}, false)
		defer obs.end(runCtx, sp, time.Now())
		panic(fail)
	}()
	ended := rec.Ended()
	if len(ended) != 1 || ended[0].Status().Code != codes.Error || ended[0].Status().Description != "handler panicked: bad refresh" {
		t.Fatalf("expected one ended span recording the handler panic, got %v", ended)
	}
	got := readTaskMetrics(t, reader, "refresh", KindSchedule)
	if got["background_task_failures"] != 1 || got["background_task_running"] != 0 || got["background_task_duration"] != 1 {
		t.Fatalf("metrics after panic: %v", got)
	}
}

func TestAttemptTelemetry(t *testing.T) {
	ctx := waitContext(t)
	managerCtx, reader := metricContext(ctx)
	m := New(managerCtx)
	rec := tracetest.NewSpanRecorder()
	tracer := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)).Tracer("test")
	regCtx, parent := tracer.Start(context.WithValue(ctx, basetrace.TracerKey, tracer), "registration")
	started, release := make(chan struct{}), make(chan struct{}, 1)
	defer close(release)
	fail := errors.New("temporary failure")
	var handlerSpans []trace.Span
	task, err := m.Schedule(regCtx, "refresh", Every(time.Hour), func(ctx context.Context) error {
		handlerSpans = append(handlerSpans, span.Get(ctx).Span)
		switch len(handlerSpans) {
		case 1:
			close(started)
			<-release
			return fail
		case 2:
			return nil
		default:
			return ErrDone
		}
	}, WithInstance("replica-42"), WithBackoff(exponential.Must(exponential.New(exponential.WithTesting()))))
	if err != nil {
		t.Fatal(err)
	}
	if task.pool.get().Meter() != internalCtx.MeterProvider(managerCtx).Meter("github.com/gostdlib/base/concurrency/background/background") {
		t.Error("scheduled task did not use the named background subpool meter")
	}
	fired := make(chan error, 1)
	go func() { fired <- task.Fire() }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if got := readTaskMetrics(t, reader, "refresh", KindSchedule); got["background_task_running"] != 1 || got["background_task_attempts"] != 1 {
		t.Fatalf("during first invocation: %v", got)
	}
	release <- struct{}{}
	select {
	case err := <-fired:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	ended := rec.Ended()
	if len(ended) != 2 {
		t.Fatalf("got %d ended attempt spans, want 2", len(ended))
	}
	for i, sp := range ended {
		if sp.Name() != "background.task.run" || sp.Parent().SpanID() != parent.SpanContext().SpanID() || sp.SpanContext().SpanID() != handlerSpans[i].SpanContext().SpanID() {
			t.Fatalf("attempt %d: handler did not receive the child span", i)
		}
		attrs := attribute.NewSet(sp.Attributes()...)
		instance, _ := attrs.Value("task.instance")
		retry, ok := attrs.Value("task.retry")
		if instance.AsString() != "replica-42" || !ok || retry.AsBool() != (i == 1) {
			t.Fatalf("attempt %d: attributes %v", i, sp.Attributes())
		}
	}
	if ended[0].Status().Code != codes.Error || ended[0].Status().Description != fail.Error() || ended[1].Status().Code != codes.Ok {
		t.Fatalf("unexpected attempt statuses: %+v, %+v", ended[0].Status(), ended[1].Status())
	}

	parent.End()
	if err := task.Fire(); !errors.Is(err, ErrDone) {
		t.Fatalf("Fire after registration span ended: %v", err)
	}
	if err := task.wait(ctx); err != nil {
		t.Fatal(err)
	}
	if len(rec.Ended()) != 3 { // Two attempts and the parent, no new root.
		t.Fatal("an attempt after the parent ended started a trace")
	}
	got := readTaskMetrics(t, reader, "refresh", KindSchedule)
	for name, want := range map[string]int64{
		"background_task_running": 0, "background_task_attempts": 3,
		"background_task_failures": 1, "background_task_retries": 1, "background_task_duration": 3,
	} {
		if v, ok := got[name]; !ok || v != want {
			t.Errorf("%s = %d (present %t), want %d", name, v, ok, want)
		}
	}
}

func TestStart(t *testing.T) {
	t.Parallel()

	// The pending case relies on the OTel global still being the placeholder in this test binary; package background
	// tests only use providers carried by the context.
	if meterstate.Installed() {
		t.Fatalf("TestStart: a meter provider is installed as the OTel global, want none in this test binary")
	}

	tests := []struct {
		name string
		// pending builds the group from the OTel placeholder, so the running count is shadowed.
		pending bool
		// wantRunning and wantShadow are the emitted and shadowed running counts between start and end.
		wantRunning int64
		wantShadow  int64
	}{
		{
			name:        "Success: live instruments record the running +1 and the matching -1",
			wantRunning: 1,
		},
		{
			name:       "Success: instruments waiting on the OTel placeholder keep the running count in the shadow",
			pending:    true,
			wantShadow: 1,
		},
	}

	for _, test := range tests {
		ctx, reader := metricContext(t.Context())
		m := newTaskMetrics(ctx)
		if test.pending {
			m.group = meterstate.NewGroup(otel.GetMeterProvider())
		}
		obs := m.acquire("refresh", KindSchedule)

		runCtx, sp := obs.start(ctx, Status{Name: "refresh", Kind: KindSchedule}, false)
		if got := readRunning(t, reader); got != test.wantRunning {
			t.Errorf("TestStart(%s): background_task_running after start == %d, want %d", test.name, got, test.wantRunning)
		}
		if got := obs.active.Shadow(); got != test.wantShadow {
			t.Errorf("TestStart(%s): shadow after start == %d, want %d", test.name, got, test.wantShadow)
		}
		obs.end(runCtx, sp, time.Now())
		if got := readRunning(t, reader); got != 0 {
			t.Errorf("TestStart(%s): background_task_running after end == %d, want 0", test.name, got)
		}
		if got := obs.active.Shadow(); got != 0 {
			t.Errorf("TestStart(%s): shadow after end == %d, want 0", test.name, got)
		}
	}
}

// readRunning returns the summed background_task_running value in r, or 0 if nothing was recorded.
func readRunning(t *testing.T, r *sdkmetric.ManualReader) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := r.Collect(t.Context(), &rm); err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != "background_task_running" {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("background_task_running: unexpected aggregation %T", m.Data)
			}
			for _, dp := range sum.DataPoints {
				total += dp.Value
			}
		}
	}
	return total
}

func TestTaskSeriesRetention(t *testing.T) {
	ctx := waitContext(t)
	// New's context carries no meter provider, so the meter comes from the OTel placeholder and the group retains
	// running counters for the catch-up.
	m := New(ctx)
	if m.metrics.group.Live() {
		t.Fatalf("TestTaskSeriesRetention: want a pending meter group in this test binary")
	}
	check := func(when string, want int) {
		t.Helper()
		m.metrics.mu.Lock()
		series := len(m.metrics.series)
		m.metrics.mu.Unlock()
		if retained := m.metrics.group.Retained(); series != want || retained != want {
			t.Fatalf("TestTaskSeriesRetention(%s): %d series and %d retained counters, want %d", when, series, retained, want)
		}
	}
	fn := func(context.Context) error { return nil }
	handle := func(context.Context, int) error { return nil }

	ch := make(chan int, 1)
	started, release := make(chan struct{}), make(chan struct{})
	busy, err := m.Signal(ctx, "queue", ch, func(context.Context, int) error {
		close(started)
		<-release
		return nil
	}, WithInstance("busy"))
	if err != nil {
		t.Fatal(err)
	}
	idle, err := m.Signal(ctx, "queue", make(chan int), handle, WithInstance("idle"))
	if err != nil {
		t.Fatal(err)
	}
	scheduled, err := m.Schedule(ctx, "queue", Every(time.Hour), fn)
	if err != nil {
		t.Fatal(err)
	}
	check("two signals and a schedule named queue", 2)
	if busy.telemetry.taskSeries != idle.telemetry.taskSeries || busy.telemetry.taskSeries == scheduled.telemetry.taskSeries {
		t.Fatalf("TestTaskSeriesRetention: tasks share a series only when they share a name and kind")
	}

	if _, err := m.Signal(ctx, "queue", ch, handle, WithInstance("idle")); err == nil {
		t.Fatal("TestTaskSeriesRetention: duplicate registration accepted")
	}
	if _, err := m.Daemon(ctx, "invalid", fn, WithOnExit(nil)); err == nil {
		t.Fatal("TestTaskSeriesRetention: invalid option accepted")
	}
	check("rejected registrations", 2)

	ch <- 1
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := idle.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if err := scheduled.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	check("one handler running", 1)
	if got := busy.telemetry.active.Shadow(); got != 1 {
		t.Fatalf("TestTaskSeriesRetention: running shadow == %d, want 1 to emit if a provider is installed", got)
	}

	close(release)
	if err := busy.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	check("every task stopped", 0)

	if err := m.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Daemon(ctx, "late", fn); !errors.Is(err, ErrClosed) {
		t.Fatalf("TestTaskSeriesRetention: registration after Close: %v", err)
	}
	check("a registration after Close", 0)
}
