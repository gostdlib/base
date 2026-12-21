// Package background manages long-running, scheduled, and channel-driven tasks.
// Every invocation runs on the default worker pool, worker.Default(), resolved when the invocation is submitted, so a
// worker.Set() takes effect for later invocations of tasks that already exist. A pool carried by a context is not used.
// Metrics use the meter from New's context and are labeled by task name and kind;
// use stable names and WithInstance for individual instances. Each invocation
// gets a child span if the registration context has a recording parent.
package background

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/gostdlib/base/concurrency/background/internal/cron"
	"github.com/gostdlib/base/concurrency/worker"
	internalCtx "github.com/gostdlib/base/internal/context"
	"github.com/gostdlib/base/retry/exponential"
	"github.com/gostdlib/base/values/chans"
)

//go:generate go tool github.com/gostdlib/base/values/generators/stringer -type=State -linecomment
type State uint8

const (
	// UnknownState indicates we don't know the state of the task. This is always a programming error.
	UnknownState State = 0 // Unknown
	// Waiting indicates we are in an idle time until the next fire or signal.
	Waiting State = 1
	// Running indicates the task is currently running.
	Running State = 2
	// Backoff indicates the Task failed and is waiting to restart or retry.
	Backoff State = 3
	// Done indicates the Task has finished cleanly and will not run again.
	Done State = 4
	// Failed indicates the Task has stopped due to a permanent error and will not run again.
	Failed State = 5
	// Stopped indicates that Stop() or Close() was called.
	Stopped State = 6
)

// Status is the current state of a registered task.
type Status struct {
	// Name is the task name supplied at registration.
	Name string
	// Instance distinguishes tasks with the same name. It is empty unless set with WithInstance.
	Instance string
	// Kind identifies the task as a daemon, schedule, or signal consumer.
	Kind Kind
	// State is the task's lifecycle state at the time of this snapshot.
	State State
	// Site is the file:line of the call that registered the task.
	Site string
	// Schedule describes the registered schedule. It is empty for daemons and signals.
	Schedule string
	// Registered is the time the task was registered.
	Registered time.Time
	// LastStart is the start time of the most recent handler attempt, or zero if none has started.
	LastStart time.Time
	// LastEnd is the end time of the most recently completed attempt, or zero if none has finished.
	LastEnd time.Time
	// LastErr is the most recently recorded failure, or nil if none has occurred. A successful attempt does not clear it.
	LastErr error
	// Next is the next scheduled tick, or zero if no tick is pending. It is always zero for daemons and signals.
	Next time.Time
	// Runs counts handler attempts that started, including retries and manual fires.
	Runs uint64
	// Failures counts failed handler attempts, including timeouts. Each failed retry counts separately.
	Failures uint64
	// Restarts counts daemon retry attempts that started after a failure. It excludes the initial run.
	Restarts uint64
	// Skipped counts scheduled ticks skipped by WithCoalesce.
	Skipped uint64
}

//go:generate go tool github.com/gostdlib/base/values/generators/stringer -type=Kind -linecomment
type Kind uint8

const (
	UnknownKind Kind = 0 // Unknown
	// KindDaemon indicates a long-running task that is restarted on failure.
	KindDaemon Kind = 1 // Daemon
	// KindSchedule indicates a task that runs on a schedule.
	KindSchedule Kind = 2 // Schedule
	// KindSignal indicates a task that runs on each value sent on a channel.
	KindSignal Kind = 3 // Signal
)

// ErrDone is a sentinel that a task can return to indicate it is finished and should not be restarted.
// It indicates a clean exit.
var ErrDone = errors.New("task is done")

// ErrClosed is returned when registering a task after Close() has been called.
var ErrClosed = errors.New("tasks are closed")

// ErrStopped indicates that a task has stopped. A handler that propagates it
// from another task reports an ordinary failure, not a request to stop itself.
// Use ErrDone to finish a task cleanly from its handler.
var ErrStopped = errors.New("task stopped")

// Func is the body of a Daemon or Schedule task.
type Func func(ctx context.Context) error

// Handler is the body of a Signal task. It receives each value sent on the channel.
type Handler[T any] func(ctx context.Context, v T) error

// Task represents a registered background task. It is safe for concurrent use.
type Task struct {
	// pool resolves the Sub pool of the default worker pool that each invocation is submitted to.
	pool      *subPool
	telemetry taskTelemetry
	options   opts
	fire      chan chan fireResult // Only schedule owners accept fire requests.
	// runCtx is the context passed to the task function. It is canceled when Stop() or Close() is called.
	runCtx context.Context
	// cancel is the cancel function for runCtx.
	cancel context.CancelFunc
	// exit is closed when the task has stopped. It is used to wait for the task to finish.
	exit chan struct{}
	// status is the current status of the task. It is updated atomically.
	status atomic.Pointer[Status]
}

// Status returns the current status of the task. It is safe for concurrent use.
func (t *Task) Status() Status {
	s := t.status.Load()
	if s == nil {
		return Status{
			State: UnknownState,
		}
	}
	return *s
}

type fireResult struct {
	err     error
	exiting bool
}

// Fire requests an extra run of a scheduled task and waits for its result,
// including retries and updates to Next and Skipped. It does not overlap
// another run or replace an already-due tick.
// An ErrStopped result alone does not mean this task has stopped: its handler
// may have returned ErrStopped from another task.
func (t *Task) Fire() error {
	if t.fire == nil {
		return errors.New("background: Fire requires a scheduled task")
	}
	reply := make(chan fireResult)
	select {
	case <-t.runCtx.Done():
		return ErrStopped
	case t.fire <- reply:
		result := <-reply
		if result.exiting {
			<-t.exit // The owner publishes terminal status before closing exit.
		}
		return result.err
	}
}

// Stop cancels the task and waits for its handler to return and unregister.
func (t *Task) Stop(ctx context.Context) error {
	t.cancel()
	return t.wait(ctx)
}

func (t *Task) wait(ctx context.Context) error {
	_, r := chans.Get(ctx, t.exit)
	if r.Closed() {
		return nil
	}
	return ctx.Err()
}

// Tasks manages a set of background tasks. It is safe for concurrent use.
type Tasks struct {
	// pool is the "background" Sub pool of the default worker pool, used by schedules and signals.
	pool *subPool
	// daemonPool is the "background-daemon" Sub pool of the default worker pool, used by daemons.
	daemonPool *subPool
	metrics    *taskMetrics
	tasks      taskMap[taskKey, *Task]
}

type taskKey struct{ name, instance string }

// New creates a new Tasks manager. It is recommended to use Default() instead, which uses a global instance.
// Only the meter provider is taken from ctx; a worker pool carried by ctx is ignored. Every invocation runs on the
// default worker pool, worker.Default(), resolved when the invocation is submitted: schedules and signals through its
// "background" Sub pool, daemons through its "background-daemon" Sub pool, each created once per default pool for
// metrics. After a worker.Set(), later invocations run on the new default; an invocation already running (such as a
// long-lived daemon run) finishes on the pool it started on, and a daemon moves on its next restart.
// Use Tasks.Close to stop and wait for tasks; waiting on a parent pool does not wait for work submitted to its subpools.
func New(ctx context.Context) *Tasks {
	return newTasks(ctx, worker.Default)
}

// newTasks is New with root as the source of the default pool. Tests use it to run tasks on a pool of their own.
func newTasks(ctx context.Context, root func() *worker.Pool) *Tasks {
	// The Sub pools only need the meter provider, so they do not keep ctx (or its cancellation) alive.
	poolCtx := internalCtx.SetMeterProvider(context.Background(), internalCtx.MeterProvider(ctx))
	return &Tasks{
		pool:       &subPool{name: "background", ctx: poolCtx, root: root},
		daemonPool: &subPool{name: "background-daemon", ctx: poolCtx, root: root},
		metrics:    newTaskMetrics(ctx),
	}
}

var defaultTasks atomic.Pointer[Tasks]

// Default returns a global Tasks manager. It is safe for concurrent use. Like every manager, its tasks run on the
// default worker pool current at each invocation (see New), so it does not need replacing after a worker.Set().
func Default() *Tasks {
	if t := defaultTasks.Load(); t != nil {
		return t
	}
	t := New(context.Background())
	if defaultTasks.CompareAndSwap(nil, t) {
		return t
	}
	return defaultTasks.Load()
}

// Set replaces the global Tasks manager. It is safe for concurrent use.
// Existing contexts and tasks keep their previous manager, which is not closed. Replacing the manager is not needed to
// change the worker pool tasks run on; use worker.Set() for that.
func Set(t *Tasks) {
	if t == nil {
		panic("background: nil Tasks")
	}
	defaultTasks.Store(t)
}

// opts holds the settings for a task, set by the Option functions. The zero value runs each invocation once with no
// timeout.
type opts struct {
	// backoff retries a failing invocation. If nil, each invocation is attempted once. Set by WithBackoff().
	backoff *exponential.Backoff
	// timeout bounds each run of the task. Zero means no timeout. Set by WithTimeout().
	timeout time.Duration
	// jitter is the maximum random delay waited before each backoff retry (not the first attempt). It is only used
	// with backoff and cannot be set on Signal tasks. Set by WithJitter().
	jitter time.Duration
	// runAtStart adds an immediate run before the first scheduled fire. Set by WithRunAtStart().
	runAtStart bool
	// coalesce makes a Schedule skip missed runs while the previous run is still running. Ignored for Daemon and
	// Signal tasks. Set by WithCoalesce().
	coalesce bool
	// panicOnFailure panics in the task's goroutine when an invocation fails after any retries. Ignored for Daemon
	// tasks. Set by WithPanicOnFailure().
	panicOnFailure bool
	// instance distinguishes registrations that share a task name. Set by WithInstance().
	instance string
	// onExit runs once when the task exits, before it is unregistered. Set by WithOnExit().
	onExit func()
}

// Option is an optional argument in creation of a Task.
type Option func(Kind, opts) (opts, error)

// WithBackoff retries a failing invocation using b. Without this option,
// each invocation is attempted once.
func WithBackoff(b *exponential.Backoff) Option {
	return func(_ Kind, o opts) (opts, error) {
		if b == nil {
			return o, errors.New("background: backoff cannot be nil")
		}
		o.backoff = b
		return o, nil
	}
}

// WithPanicOnFailure makes a Schedule or Signal panic in the task's goroutine
// if a handler invocation fails after any configured retries. By default only
// that tick or value fails, even when the error wraps exponential.ErrPermanent.
// ErrDone and shutdown remain clean exits. This option has no effect on Daemon.
func WithPanicOnFailure() Option {
	return func(_ Kind, o opts) (opts, error) {
		o.panicOnFailure = true
		return o, nil
	}
}

// WithTimeout sets a timeout for each run of the task. If the task does not complete within the timeout,
// it will be canceled and considered failed.
func WithTimeout(d time.Duration) Option {
	return func(_ Kind, o opts) (opts, error) {
		if d <= 0 {
			return o, errors.New("background: timeout must be positive")
		}
		o.timeout = d
		return o, nil
	}
}

// WithJitter adds a random jitter to the backoff delay. This is useful to avoid thundering herd problems when many
// tasks are failing at the same time. It cannot be used on Signal tasks.
func WithJitter(d time.Duration) Option {
	return func(k Kind, o opts) (opts, error) {
		if k == KindSignal {
			return o, errors.New("background: jitter is not supported for signals")
		}
		if d < 0 {
			return o, errors.New("background: jitter cannot be negative")
		}
		o.jitter = d
		return o, nil
	}
}

// WithRunAtStart adds an immediate run before the first scheduled fire.
// Daemons already start immediately; signals still wait for a value.
func WithRunAtStart() Option {
	return func(_ Kind, o opts) (opts, error) {
		o.runAtStart = true
		return o, nil
	}
}

// WithCoalesce makes a Schedule task skip any missed runs if the previous run is still running. It is ignored for Daemon and Signal tasks.
func WithCoalesce() Option {
	return func(_ Kind, o opts) (opts, error) {
		o.coalesce = true
		return o, nil
	}
}

// WithInstance distinguishes multiple registrations with the same task name.
func WithInstance(id string) Option {
	return func(_ Kind, o opts) (opts, error) {
		o.instance = id
		return o, nil
	}
}

// WithOnExit runs fn once when the task exits, after its last handler invocation has returned and its final Status is
// published. It runs even when Stop or Close ends the task before the handler is ever invoked, and before a failing
// task panics. The task stays registered until fn returns, so Stop and Close wait for it; fn must not wait for the task
// to stop, such as by calling its Stop or its manager's Close.
func WithOnExit(fn func()) Option {
	return func(_ Kind, o opts) (opts, error) {
		if fn == nil {
			return o, errors.New("background: exit function cannot be nil")
		}
		o.onExit = fn
		return o, nil
	}
}

// Daemon starts fn on the "background-daemon" Sub pool of the default worker pool. Each run (the first and each
// restart) uses the default pool at the time it starts.
// A nil return or ErrDone finishes the daemon.
// An unhandled failure panics in the task's goroutine: immediately without
// WithBackoff, or after the configured backoff returns a permanent error.
// Use Stop or Close rather than canceling ctx.
func (t *Tasks) Daemon(ctx context.Context, name string, fn Func, options ...Option) (*Task, error) {
	if fn == nil {
		return nil, errors.New("background: function is required")
	}

	return t.start(ctx, name, KindDaemon, "", options, func(task *Task) error {
		return task.run(fn)
	})
}

// Schedule returns the fire time that follows prev. A zero time means no more fires.
type Schedule interface {
	Next(prev time.Time) time.Time
}

// Every returns a Schedule that fires every d from registration, without
// rounding to whole seconds. For d <= 0 it retains the cron default of
// firing on each whole second.
func Every(d time.Duration) Schedule {
	if d <= 0 {
		return namedSchedule{cron.Every(time.Second), "@every 1s"}
	}
	return namedSchedule{interval(d), "@every " + d.String()}
}

type interval time.Duration

func (d interval) Next(prev time.Time) time.Time { return prev.Add(time.Duration(d)) }

type namedSchedule struct {
	Schedule
	name string
}

func (s namedSchedule) String() string { return s.name }

// fixedInterval reports the spacing between successive ticks, once the first
// tick has been computed by Next (cron may align that tick to a whole second).
func fixedInterval(schedule Schedule) time.Duration {
	s, ok := schedule.(namedSchedule)
	if !ok {
		return 0
	}
	switch d := s.Schedule.(type) {
	case interval:
		return time.Duration(d)
	case cron.ConstantDelaySchedule:
		return d.Delay
	}
	return 0
}

// Schedule registers a task that runs serially on s. A failed tick does not
// prevent future runs unless WithPanicOnFailure is set.
// Use Stop or Close rather than canceling ctx.
func (t *Tasks) Schedule(ctx context.Context, name string, s Schedule, fn Func, options ...Option) (*Task, error) {
	if s == nil || fn == nil {
		return nil, errors.New("background: schedule and function are required")
	}
	return t.start(ctx, name, KindSchedule, fmt.Sprint(s), options, func(task *Task) error {
		return task.scheduled(s, fn, time.Until)
	})
}

// Signal handles channel values in order. WithBackoff retries a failed value
// before receiving another. By default a failed value does not stop the consumer;
// WithPanicOnFailure makes it panic instead. Closing ch finishes the task after
// buffered values drain. If a receive races with Stop or Close, a received
// value is passed to the handler even if its context is already canceled.
// Use Stop or Close rather than canceling ctx.
func (t *Tasks) Signal[T any](ctx context.Context, name string, ch <-chan T, fn Handler[T], options ...Option) (*Task, error) {
	if ch == nil {
		return nil, errors.New("background: channel is required")
	}
	if fn == nil {
		return nil, errors.New("background: handler is required")
	}

	return t.start(ctx, name, KindSignal, "", options, func(task *Task) error {
		for {
			v, r := chans.Get(task.runCtx, ch)
			if r.OK() {
				err := task.run(func(ctx context.Context) error { return fn(ctx, v) })
				if err := task.itemResult(err); err != nil {
					return err
				}
			}
			if r.Closed() {
				return nil
			}
			if r.CanceledOrClosed() {
				return ErrStopped
			}
		}
	})
}

func (t *Tasks) start(ctx context.Context, name string, kind Kind, schedule string, options []Option, loop func(*Task) error) (*Task, error) {
	if name == "" {
		return nil, errors.New("background: name is required")
	}
	var o opts
	for _, option := range options {
		if option == nil {
			return nil, errors.New("background: nil option")
		}
		var err error
		if o, err = option(kind, o); err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	task := &Task{pool: t.pool, options: o, runCtx: ctx, cancel: cancel, exit: make(chan struct{})}
	if kind == KindSchedule {
		task.fire = make(chan chan fireResult)
	}
	const registrationFrame = 3 // caller -> start -> Daemon/Schedule/Signal -> registrant
	task.store(Status{Name: name, Instance: o.instance, Kind: kind, Schedule: schedule,
		State: Waiting, Site: caller(registrationFrame), Registered: time.Now()})
	key := taskKey{name, o.instance}
	if err := t.tasks.Set(key, task); err != nil {
		cancel()
		return nil, err
	}
	// Only the owner goroutine and the handlers it submits read telemetry, so it can be set after publication. Taking
	// it here keeps a rejected registration from creating or retaining a series.
	task.telemetry = t.metrics.acquire(name, kind)
	if kind == KindDaemon {
		task.pool = t.daemonPool
	}
	go func() {
		err := loop(task)
		fatal, panicOnItemFailure := err.(fatalItemError)
		if panicOnItemFailure {
			err = fatal.error
		}
		s := task.Status()
		s.Next = time.Time{}
		switch {
		case panicOnItemFailure:
			s.State, s.LastErr = Failed, err
		case ctx.Err() != nil:
			s.State = Stopped
		case err == nil || errors.Is(err, ErrDone):
			s.State = Done
		default:
			s.State, s.LastErr = Failed, err
		}
		task.store(s)
		cancel()
		task.telemetry.release() // Every handler has returned, so the task no longer adds to the series.
		if o.onExit != nil {
			o.onExit()
		}
		t.tasks.remove(key)
		close(task.exit)
		daemonFailure := kind == KindDaemon && (o.backoff == nil || errors.Is(err, exponential.ErrPermanent))
		if s.State == Failed && (panicOnItemFailure || daemonFailure) {
			panic(err)
		}
	}()
	return task, nil
}

// All iterates over a snapshot of active registrations, keyed by name.
// Tasks with the same name can be distinguished by Status().Instance.
func (t *Tasks) All() iter.Seq2[string, *Task] {
	return func(yield func(string, *Task) bool) {
		for key, task := range t.tasks.All() {
			if !yield(key.name, task) {
				return
			}
		}
	}
}

// Close stops all tasks and waits for them to return. It is safe for concurrent use. After Close() is called,
// no more tasks can be registered.
func (t *Tasks) Close(ctx context.Context) error {
	t.metrics.group.Close() // Stop waiting for a meter provider so a closed manager is not retained.
	t.tasks.close()
	for _, task := range t.tasks.All() {
		task.cancel()
	}
	for _, task := range t.tasks.All() {
		if err := task.wait(ctx); err != nil {
			return err
		}
	}
	return nil
}

// caller returns the file and line number of the caller at the given stack frame.
func caller(stackFrame int) string {
	_, file, line, ok := runtime.Caller(stackFrame)
	if !ok {
		return "unknown"
	}

	return fmt.Sprintf("%s:%d", file, line)
}
