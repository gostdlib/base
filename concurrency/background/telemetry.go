package background

import (
	"context"
	"fmt"
	"sync"
	"time"

	internalCtx "github.com/gostdlib/base/internal/context"
	"github.com/gostdlib/base/internal/meterstate"
	"github.com/gostdlib/base/telemetry/otel/metrics"
	"github.com/gostdlib/base/telemetry/otel/trace/span"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
)

type taskMetrics struct {
	// group shadows each task's running count while the meter came from the pending OTel placeholder, and emits the
	// net values once a provider is installed. For a meter from any other provider the counts write straight through.
	group    *meterstate.Group
	running  metric.Int64UpDownCounter
	attempts metric.Int64Counter
	failures metric.Int64Counter
	retries  metric.Int64Counter
	skipped  metric.Int64Counter
	duration metric.Float64Histogram

	// mu protects series and each entry's refs.
	mu sync.Mutex
	// series holds one entry per task name and kind with a registered task. Tasks that share a name and kind record
	// the same labeled series, so they share its entry and running counter; the last of them to exit removes it.
	series map[seriesKey]*taskSeries
}

type seriesKey struct {
	name string
	kind Kind
}

// taskSeries is the labeled series shared by the registered tasks with one name and kind.
type taskSeries struct {
	key    seriesKey
	labels metric.MeasurementOption
	// active is the series of the running counter. While the group is pending its shadow holds the handlers running
	// across all of the series' tasks, which the catch-up emits if a provider is installed while they run.
	active *meterstate.Counter
	// refs counts the registered tasks using the series. Protected by taskMetrics.mu.
	refs int
}

func newTaskMetrics(ctx context.Context) *taskMetrics {
	mp := internalCtx.MeterProvider(ctx)
	g := meterstate.NewGroup(mp) // Created before the instruments; see worker.newPoolMetrics.
	m := mp.Meter(metrics.MeterName(1))
	return &taskMetrics{
		group:    g,
		running:  mustInstrument(m.Int64UpDownCounter("background_task_running", metric.WithDescription("Handlers currently executing."))),
		attempts: mustInstrument(m.Int64Counter("background_task_attempts", metric.WithDescription("Handler invocations, including retries."))),
		failures: mustInstrument(m.Int64Counter("background_task_failures", metric.WithDescription("Failed handler invocations."))),
		retries:  mustInstrument(m.Int64Counter("background_task_retries", metric.WithDescription("Retry attempts that started executing."))),
		skipped:  mustInstrument(m.Int64Counter("background_task_skipped", metric.WithDescription("Scheduled ticks skipped by coalescing."))),
		duration: mustInstrument(m.Float64Histogram("background_task_duration", metric.WithUnit("ms"), metric.WithDescription("Execution time of each handler invocation."))),
	}
}

func mustInstrument[T any](instrument T, err error) T {
	if err != nil {
		panic(err)
	}
	return instrument
}

type taskTelemetry struct {
	*taskMetrics
	*taskSeries
}

// acquire returns the telemetry of a registered task. Tasks with the same name and kind share one series, so the
// running counters a pending group retains are bounded by the distinct names and kinds registered at once. Each
// acquire must be paired with a release once the task's handlers have all returned.
func (m *taskMetrics) acquire(name string, kind Kind) taskTelemetry {
	key := seriesKey{name: name, kind: kind}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.series[key]
	if s == nil {
		labels := metric.WithAttributes(attribute.String("task.name", name), attribute.String("task.kind", kind.String()))
		s = &taskSeries{key: key, labels: labels, active: m.group.Counter(m.running, labels)}
		if m.series == nil {
			m.series = make(map[seriesKey]*taskSeries)
		}
		m.series[key] = s
	}
	s.refs++
	return taskTelemetry{taskMetrics: m, taskSeries: s}
}

// release drops the task's share of its series. The last task to release a series removes it and releases its running
// counter, whose shadow is zero by then because every handler that added to it has returned.
func (t taskTelemetry) release() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.refs--; t.refs > 0 {
		return
	}
	delete(t.series, t.key)
	t.active.Release()
}

func (t taskTelemetry) start(ctx context.Context, s Status, retry bool) (context.Context, span.Span) {
	ctx, sp := span.New(ctx, span.WithName("background.task.run"))
	if sp.IsRecording() {
		sp.Span.SetAttributes(attribute.String("task.name", s.Name), attribute.String("task.kind", s.Kind.String()), attribute.Bool("task.retry", retry))
		if s.Instance != "" {
			sp.Span.SetAttributes(attribute.String("task.instance", s.Instance))
		}
	}
	t.active.Add(ctx, 1)
	t.attempts.Add(ctx, 1, t.labels)
	if retry {
		t.retries.Add(ctx, 1, t.labels)
	}
	return ctx, sp
}

func (t taskTelemetry) failed(ctx context.Context, sp span.Span, err error) {
	t.failures.Add(ctx, 1, t.labels)
	if sp.IsRecording() {
		sp.Status(codes.Error, err.Error())
	}
}

// end is deferred directly by the worker so it sees a panic before Span.End
// defaults an unset status to OK.
func (t taskTelemetry) end(ctx context.Context, sp span.Span, start time.Time) {
	p := recover()
	if p != nil {
		t.failed(ctx, sp, fmt.Errorf("handler panicked: %v", p))
	}
	t.duration.Record(ctx, float64(time.Since(start))/float64(time.Millisecond), t.labels)
	t.active.Add(ctx, -1)
	sp.End()
	if p != nil {
		panic(p)
	}
}
