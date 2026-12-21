package background

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gostdlib/base/concurrency/worker"
	internalCtx "github.com/gostdlib/base/internal/context"
	"github.com/gostdlib/base/retry/exponential"
)

func waitContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestRegistrationSite(t *testing.T) {
	ctx := waitContext(t)
	m := New(ctx)
	defer m.Close(ctx)
	check := func(task *Task, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		_, file, line, _ := runtime.Caller(1) // check and the registration share a source line.
		if got, want := task.Status().Site, fmt.Sprintf("%s:%d", file, line); got != want {
			t.Errorf("%s site = %q, want %q", task.Status().Kind, got, want)
		}
	}
	fn := func(context.Context) error { return nil }
	check(m.Daemon(ctx, "daemon", fn))
	check(m.Schedule(ctx, "schedule", Every(time.Hour), fn))
	check(m.Signal(ctx, "signal", make(chan int), func(context.Context, int) error { return nil }))
}

func TestSignalEvents(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []Option
		want []int
	}{
		{"no retries", nil, []int{1, 2}},
		{"explicit retries before panic", []Option{WithPanicOnFailure(), WithBackoff(exponential.Must(exponential.New(exponential.WithTesting())))}, []int{1, 1, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := waitContext(t)
			m := New(ctx)
			parent, cancel := context.WithCancel(ctx)
			cancel() // Registration must not inherit request cancellation.
			ch := make(chan int, 2)
			ch <- 1
			ch <- 2
			close(ch)
			var got []int
			task, err := m.Signal(parent, "events", ch, func(ctx context.Context, v int) error {
				got = append(got, v)
				if len(got) == 1 {
					<-ctx.Done()
					return nil // Exceeding the timeout still counts as a failure.
				}
				return nil
			}, append(tc.opts, WithTimeout(20*time.Millisecond))...)
			if err != nil {
				t.Fatal(err)
			}
			if err := task.wait(ctx); err != nil {
				t.Fatal(err)
			}
			s := task.Status()
			if !slices.Equal(got, tc.want) || s.State != Done || s.Runs != uint64(len(tc.want)) || s.Failures != 1 || !errors.Is(s.LastErr, context.DeadlineExceeded) {
				t.Fatalf("handled %v, status %+v", got, s)
			}
		})
	}
}

func TestSignalContinuesAfterRetryExhaustion(t *testing.T) {
	ctx := waitContext(t)
	m := New(ctx)
	ch := make(chan int, 2)
	ch <- 1
	ch <- 2
	close(ch)
	p := exponential.FastRetryPolicy()
	p.MaxAttempts = 2
	b := exponential.Must(exponential.New(exponential.WithPolicy(p), exponential.WithTesting()))
	fail := errors.New("bad item")
	var got []int
	task, err := m.Signal(ctx, "queue", ch, func(_ context.Context, v int) error {
		got = append(got, v)
		if v == 1 {
			return fail
		}
		return nil
	}, WithBackoff(b))
	if err != nil {
		t.Fatal(err)
	}
	if err := task.wait(ctx); err != nil {
		t.Fatal(err)
	}
	s := task.Status()
	if !slices.Equal(got, []int{1, 1, 2}) || s.State != Done || s.Failures != 2 || !errors.Is(s.LastErr, fail) || !errors.Is(s.LastErr, exponential.ErrPermanent) {
		t.Fatalf("handled %v, status %+v", got, s)
	}
}

func TestSignalRetriesStoppedDependency(t *testing.T) {
	ctx := waitContext(t)
	m := New(ctx)
	defer m.Close(ctx)
	dep, err := m.Schedule(ctx, "dependency", Every(time.Hour), func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if err := dep.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	ch := make(chan int, 2)
	ch <- 1
	ch <- 2
	close(ch)
	p := exponential.FastRetryPolicy()
	p.MaxAttempts = 2
	b := exponential.Must(exponential.New(exponential.WithPolicy(p), exponential.WithTesting()))
	var got []int
	task, err := m.Signal(ctx, "queue", ch, func(_ context.Context, v int) error {
		got = append(got, v)
		if v == 1 {
			return dep.Fire()
		}
		return nil
	}, WithBackoff(b))
	if err != nil {
		t.Fatal(err)
	}
	if err := task.wait(ctx); err != nil {
		t.Fatal(err)
	}
	if s := task.Status(); !slices.Equal(got, []int{1, 1, 2}) || s.State != Done || s.Failures != 2 || !errors.Is(s.LastErr, ErrStopped) {
		t.Fatalf("handled %v, status %+v", got, s)
	}
}

func TestAttemptDeadlineBeforeTimerDelivery(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	deadline := time.Now().Add(time.Hour)
	runCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	for _, tc := range []struct {
		offset time.Duration
		want   error
	}{
		{-time.Nanosecond, nil},
		{0, context.DeadlineExceeded},
		{time.Nanosecond, context.DeadlineExceeded},
	} {
		if got := attemptResult(ctx, runCtx, deadline.Add(tc.offset), nil); got != tc.want {
			t.Errorf("finish offset %v: got %v, want %v", tc.offset, got, tc.want)
		}
	}
	stop()
	if got := attemptResult(ctx, runCtx, deadline, nil); got != ErrStopped {
		t.Errorf("shutdown at deadline: got %v, want ErrStopped", got)
	}
}

func TestTimeoutPreservesPermanentError(t *testing.T) {
	ctx := waitContext(t)
	m := New(ctx)
	defer m.Close(ctx)
	p := exponential.FastRetryPolicy()
	p.MaxAttempts = 2
	b := exponential.Must(exponential.New(exponential.WithPolicy(p), exponential.WithTesting()))
	fail := fmt.Errorf("invalid item: %w", exponential.ErrPermanent)
	task, err := m.Schedule(ctx, "clock", Every(time.Hour), func(ctx context.Context) error {
		<-ctx.Done()
		return fail
	}, WithTimeout(time.Millisecond), WithBackoff(b))
	if err != nil {
		t.Fatal(err)
	}
	if err := task.Fire(); !errors.Is(err, fail) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Fire() = %v, want the handler error and DeadlineExceeded", err)
	}
	if s := task.Status(); s.Runs != 1 || s.Failures != 1 || s.State != Waiting {
		t.Errorf("after permanent failure: %+v", s)
	}
}

func TestStopDeliversReceivedSignal(t *testing.T) {
	for _, withBackoff := range []bool{false, true} {
		t.Run(fmt.Sprintf("backoff=%t", withBackoff), func(t *testing.T) {
			ctx := waitContext(t)
			limited := worker.Default().Limited(ctx, "signal", 1)
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			if !limited.Submit(ctx, func() { <-release }) {
				t.Fatal("could not occupy the limited pool")
			}
			m := newTasks(ctx, func() *worker.Pool { return limited })
			ch := make(chan int, 1)
			ch <- 1
			var values []int
			var handlerErr error
			var opts []Option
			if withBackoff {
				opts = []Option{WithBackoff(exponential.Must(exponential.New(exponential.WithTesting())))}
			}
			task, err := m.Signal(ctx, "queue", ch, func(ctx context.Context, v int) error {
				values = append(values, v)
				handlerErr = ctx.Err()
				return handlerErr
			}, opts...)
			if err != nil {
				t.Fatal(err)
			}
			select {
			case ch <- 2: // The task has received 1 but has no free worker.
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			expired, cancel := context.WithCancel(ctx)
			cancel()
			if err := task.Stop(expired); !errors.Is(err, context.Canceled) {
				t.Fatalf("Stop before delivery: %v", err)
			}
			unblock()
			if err := task.Stop(ctx); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(values, []int{1}) || !errors.Is(handlerErr, context.Canceled) || len(ch) != 1 {
				t.Fatalf("handled %v with err %v, %d still buffered", values, handlerErr, len(ch))
			}
			if s := task.Status(); s.State != Stopped || s.Runs != 1 || s.Failures != 0 {
				t.Fatalf("after shutdown: %+v", s)
			}
		})
	}
}

func TestRegistrationAndIdleStop(t *testing.T) {
	ctx := waitContext(t)
	m := New(ctx)
	ch := make(chan int)
	fn := func(context.Context, int) error { return nil }
	first, err := m.Signal(ctx, "queue", ch, fn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Signal(ctx, "queue", ch, fn); err == nil {
		t.Fatal("duplicate registration replaced the first task")
	}
	if err := first.Fire(); err == nil {
		t.Fatal("Fire accepted a signal task")
	}
	count := 0
	for name, task := range m.All() {
		count++
		if name != "queue" || task != first {
			t.Fatalf("unexpected snapshot entry: %q, %p", name, task)
		}
		if _, err := m.Signal(ctx, name, ch, fn, WithInstance("second")); err != nil {
			t.Fatal(err)
		}
		if err := task.Stop(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Signal(ctx, name, ch, fn); err != nil {
			t.Fatalf("reuse after Stop: %v", err)
		}
	}
	if s := first.Status(); count != 1 || s.State != Stopped || s.Runs != 0 {
		t.Fatalf("snapshot count %d, status %+v", count, s)
	}
	if err := m.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Signal(ctx, "new", ch, fn); !errors.Is(err, ErrClosed) {
		t.Fatalf("registration after Close: %v", err)
	}
}

func TestCloseCancelsAllBeforeWaiting(t *testing.T) {
	ctx := waitContext(t)
	m := New(ctx)
	started := make(chan context.Context, 2)
	release := make(chan struct{})
	tasks := make([]*Task, 0, cap(started))
	for i := range cap(started) {
		task, err := m.Daemon(ctx, fmt.Sprint(i), func(ctx context.Context) error {
			started <- ctx
			<-release
			return ctx.Err()
		})
		if err != nil {
			t.Fatal(err)
		}
		tasks = append(tasks, task)
	}
	var running []context.Context
	for range tasks {
		select {
		case c := <-started:
			running = append(running, c)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	expired, cancel := context.WithCancel(ctx)
	cancel()
	if err := m.Close(expired); !errors.Is(err, context.Canceled) {
		t.Fatalf("Close returned before handlers exited: %v", err)
	}
	for _, c := range running {
		if c.Err() == nil {
			t.Fatal("Close left a handler uncanceled")
		}
	}
	close(release)
	if err := m.Close(ctx); err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		if s := task.Status(); s.State != Stopped || s.Failures != 0 {
			t.Fatalf("status after Close: %+v", s)
		}
	}
}

func TestDaemonBypassesLimitedPool(t *testing.T) {
	ctx := waitContext(t)
	managerCtx, _ := metricContext(ctx)
	limited := worker.Default().Limited(ctx, "one-worker", 1)
	release := make(chan struct{})
	defer close(release)
	if !limited.Submit(ctx, func() { <-release }) {
		t.Fatal("could not occupy the limited pool")
	}

	m := New(context.WithValue(managerCtx, internalCtx.PoolKey{}, limited))
	task, err := m.Daemon(ctx, "daemon", func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if err := task.wait(ctx); err != nil {
		t.Fatalf("daemon waited on the occupied pool: %v", err)
	}
	if task.pool.get().Meter() != internalCtx.MeterProvider(managerCtx).Meter("github.com/gostdlib/base/concurrency/background/background-daemon") {
		t.Error("daemon did not use the named daemon subpool meter")
	}
}

func TestDaemonCompletion(t *testing.T) {
	for _, retry := range []bool{false, true} {
		ctx := waitContext(t)
		m := New(ctx)
		var options []Option
		if retry {
			options = []Option{WithBackoff(exponential.Must(exponential.New(exponential.WithTesting())))}
		}
		var calls uint64
		task, err := m.Daemon(ctx, "daemon", func(context.Context) error {
			calls++
			if retry && calls == 1 {
				return errors.New("transient")
			}
			return ErrDone
		}, options...)
		if err != nil {
			t.Fatal(err)
		}
		if err := task.wait(ctx); err != nil {
			t.Fatal(err)
		}
		want := uint64(1)
		if retry {
			want = 2
		}
		if s := task.Status(); s.State != Done || s.Runs != want || s.Failures != want-1 || s.Restarts != want-1 {
			t.Fatalf("retry %v: %+v", retry, s)
		}
	}
}

func TestOnExit(t *testing.T) {
	tests := []struct {
		name string
		// admit lets the handler be admitted to the pool; otherwise the pool stays full until the task has exited.
		admit bool
		// end ends the task once it is registered.
		end       func(ctx context.Context, m *Tasks, task *Task) error
		wantState State
		wantRuns  uint64
	}{
		{
			name:      "Success: Stop before the handler is admitted still runs the exit function",
			end:       func(ctx context.Context, _ *Tasks, task *Task) error { return task.Stop(ctx) },
			wantState: Stopped,
		},
		{
			name:      "Success: Close before the handler is admitted still runs the exit function",
			end:       func(ctx context.Context, m *Tasks, _ *Task) error { return m.Close(ctx) },
			wantState: Stopped,
		},
		{
			name:      "Success: a handler that returns runs the exit function",
			admit:     true,
			end:       func(ctx context.Context, _ *Tasks, task *Task) error { return task.wait(ctx) },
			wantState: Done,
			wantRuns:  1,
		},
	}

	for _, test := range tests {
		ctx := waitContext(t)
		limited := worker.Default().Limited(ctx, "on-exit", 1)
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		if !limited.Submit(ctx, func() { <-release }) {
			t.Fatalf("TestOnExit(%s): could not occupy the limited pool", test.name)
		}
		m := newTasks(ctx, func() *worker.Pool { return limited })

		var exits atomic.Int32
		var exitStatus Status
		var registered bool
		var task *Task
		task, err := m.Daemon(ctx, "daemon", func(context.Context) error { return nil }, WithOnExit(func() {
			exits.Add(1)
			exitStatus = task.Status()
			for range m.All() {
				registered = true
			}
		}))
		if err != nil {
			t.Fatalf("TestOnExit(%s): %v", test.name, err)
		}
		if _, err := m.Daemon(ctx, "daemon", func(context.Context) error { return nil }, WithOnExit(func() {
			t.Errorf("TestOnExit(%s): the exit function of a rejected duplicate ran", test.name)
		})); err == nil {
			t.Fatalf("TestOnExit(%s): duplicate registration accepted", test.name)
		}
		if test.admit {
			unblock()
		}

		if err := test.end(ctx, m, task); err != nil {
			t.Fatalf("TestOnExit(%s): %v", test.name, err)
		}
		// Stop, Close and wait return only once the task has exited, so the exit function must already have run.
		if got := exits.Load(); got != 1 {
			t.Errorf("TestOnExit(%s): exit function ran %d times, want 1", test.name, got)
		}
		if !registered {
			t.Errorf("TestOnExit(%s): task was unregistered before its exit function ran", test.name)
		}
		if exitStatus.State != test.wantState || exitStatus.Runs != test.wantRuns {
			t.Errorf("TestOnExit(%s): exit function saw %v after %d runs, want %v after %d", test.name, exitStatus.State, exitStatus.Runs, test.wantState, test.wantRuns)
		}
		if s := task.Status(); s.State != test.wantState || s.Runs != test.wantRuns {
			t.Errorf("TestOnExit(%s): final status %+v", test.name, s)
		}
		unblock()
	}

	if _, err := New(waitContext(t)).Daemon(t.Context(), "daemon", func(context.Context) error { return nil }, WithOnExit(nil)); err == nil {
		t.Errorf("TestOnExit: WithOnExit(nil) accepted, want an error")
	}
}

func TestTaskFailurePanics(t *testing.T) {
	const mode = "BACKGROUND_TEST_TASK_FAILURE"
	if child := os.Getenv(mode); child != "" {
		ctx := t.Context()
		m := New(ctx)
		fail := errors.New("handler failed")
		fn := func(context.Context) error { return fail }
		var err error
		switch child {
		case "daemon":
			_, err = m.Daemon(ctx, "daemon", fn)
		case "daemon-stopped-dependency":
			fail = fmt.Errorf("%w: %w", fail, ErrStopped)
			_, err = m.Daemon(ctx, "daemon", fn)
		case "daemon-permanent":
			fail = fmt.Errorf("%w: %w", fail, exponential.ErrPermanent)
			_, err = m.Daemon(ctx, "daemon", fn, WithBackoff(exponential.Must(exponential.New(exponential.WithTesting()))))
		case "signal":
			ch := make(chan int, 1)
			ch <- 1
			_, err = m.Signal(ctx, "queue", ch, func(context.Context, int) error { return fail }, WithPanicOnFailure())
		case "schedule":
			var calls int
			_, err = m.Schedule(ctx, "clock", Every(time.Hour), func(context.Context) error {
				calls++
				if calls == 1 {
					return errors.New("retry this")
				}
				return fmt.Errorf("%w: %w", fail, exponential.ErrPermanent)
			}, WithRunAtStart(), WithPanicOnFailure(), WithBackoff(exponential.Must(exponential.New(exponential.WithTesting()))))
		}
		if err != nil {
			t.Fatal(err)
		}
		select {} // Only the panic in the task's goroutine should terminate the subprocess.
	}
	for _, child := range []string{"daemon", "daemon-stopped-dependency", "daemon-permanent", "signal", "schedule"} {
		cmd := exec.CommandContext(waitContext(t), os.Args[0], "-test.run=^TestTaskFailurePanics$")
		cmd.Env = append(os.Environ(), mode+"="+child)
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "panic: handler failed") {
			t.Fatalf("%s: expected handler failure panic, got %v\n%s", child, err, out)
		}
	}
}

func TestEveryCadence(t *testing.T) {
	start := time.Unix(0, 900*int64(time.Millisecond))
	for _, d := range []time.Duration{100 * time.Millisecond, 1500 * time.Millisecond, time.Second} {
		s := Every(d)
		first := s.Next(start)
		if got := first.Sub(start); got != d {
			t.Errorf("Every(%v): first tick after %v", d, got)
		}
		if got := s.Next(first).Sub(first); got != d {
			t.Errorf("Every(%v): second tick after %v", d, got)
		}
	}
	for _, s := range []Schedule{Every(0), Every(-time.Second)} {
		first := s.Next(start)
		if !first.Equal(time.Unix(1, 0)) || !s.Next(first).Equal(time.Unix(2, 0)) {
			t.Errorf("%v: expected ticks on whole seconds", s)
		}
	}
}

func TestScheduledRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		p, err := worker.New(ctx, "schedule-test")
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close(ctx)
		managerCtx, reader := metricContext(ctx)
		m := newTasks(managerCtx, func() *worker.Pool { return p })
		fail := fmt.Errorf("bad tick: %w", exponential.ErrPermanent)
		var calls int
		task, err := m.Schedule(ctx, "clock", Every(time.Second), func(context.Context) error {
			calls++
			switch calls {
			case 1: // Manual fire.
				return fail
			case 2: // First scheduled tick; skip the next two while busy.
				time.Sleep(2500 * time.Millisecond)
				return nil
			default:
				return ErrDone
			}
		}, WithCoalesce())
		if err != nil {
			t.Fatal(err)
		}
		if err := task.Fire(); !errors.Is(err, fail) {
			t.Fatalf("Fire: %v", err)
		}
		if s := task.Status(); s.State != Waiting || !errors.Is(s.LastErr, fail) {
			t.Fatalf("after failed tick: %+v", s)
		}
		if err := task.wait(ctx); err != nil {
			t.Fatal(err)
		}
		if s := task.Status(); s.Runs != 3 || s.Skipped != 2 || s.Failures != 1 || s.State != Done {
			t.Fatalf("status: %+v", s)
		}
		if got := readTaskMetrics(t, reader, "clock", KindSchedule)["background_task_skipped"]; got != 2 {
			t.Fatalf("skipped tick count: got %d, want 2", got)
		}
		if err := task.Fire(); !errors.Is(err, ErrStopped) {
			t.Fatalf("Fire after exit: %v", err)
		}
	})
}

func TestFireDoesNotReplaceOverdueTick(t *testing.T) {
	for _, tc := range []struct {
		name      string
		tickError error
		oneShot   bool
	}{
		{name: "tick continues"},
		{name: "tick finishes task", tickError: ErrDone},
		{name: "tick exhausts schedule", oneShot: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				p, err := worker.New(ctx, "overdue")
				if err != nil {
					t.Fatal(err)
				}
				defer p.Close(ctx)
				m := newTasks(ctx, func() *worker.Pool { return p })
				calendar, err := (CronSpec{}).Compile()
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(50 * time.Second)
				due := calendar.Next(time.Now())
				if tc.oneShot {
					calendar = scheduleFunc(func(prev time.Time) time.Time {
						if prev.Before(due) {
							return due
						}
						return time.Time{}
					})
				}
				// The wall clock reaches due before the calendar timer's next recheck.
				until := func(next time.Time) time.Duration {
					if time.Now().Before(due) {
						return time.Minute
					}
					return time.Until(next)
				}
				manualErr := errors.New("manual run")
				var calls int
				task, err := m.start(ctx, "clock", KindSchedule, "", []Option{WithCoalesce()}, func(task *Task) error {
					return task.scheduled(calendar, func(context.Context) error {
						calls++
						if calls == 1 {
							return tc.tickError
						}
						time.Sleep(2 * time.Minute)
						return manualErr
					}, until)
				})
				if err != nil {
					t.Fatal(err)
				}
				defer task.Stop(ctx)
				time.Sleep(20 * time.Second)
				err = task.Fire()
				if tc.tickError == ErrDone || tc.oneShot {
					if s := task.Status(); err != ErrStopped || s.Runs != 1 || s.State != Done || !s.Next.IsZero() {
						t.Fatalf("due tick finished before manual run: Fire = %v, status %+v", err, s)
					}
					return
				}
				if err != manualErr {
					t.Errorf("Fire() = %v, want the manual handler's error", err)
				}
				if s := task.Status(); s.Runs != 2 || s.Skipped != 2 || !s.Next.Equal(due.Add(3*time.Minute)) {
					t.Errorf("after due tick and manual run: %+v", s)
				}
			})
		})
	}
}

type scheduleFunc func(time.Time) time.Time

func (f scheduleFunc) Next(prev time.Time) time.Time { return f(prev) }

func TestFireWaitsForCoalescing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		p, err := worker.New(ctx, "coalescing")
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close(ctx)
		m := newTasks(ctx, func() *worker.Pool { return p })
		registered := time.Now()
		coalescing, release := make(chan struct{}), make(chan struct{})
		schedule := scheduleFunc(func(prev time.Time) time.Time {
			if prev.Equal(registered.Add(time.Second)) {
				close(coalescing)
				<-release
			}
			return prev.Add(time.Second)
		})
		task, err := m.Schedule(ctx, "clock", schedule, func(context.Context) error {
			time.Sleep(2 * time.Second)
			return nil
		}, WithCoalesce())
		if err != nil {
			t.Fatal(err)
		}
		defer task.Stop(ctx)
		fired := make(chan error, 1)
		go func() { fired <- task.Fire() }()
		<-coalescing
		synctest.Wait()
		if len(fired) != 0 {
			t.Error("Fire returned before coalescing finished")
		}
		close(release)
		if err := <-fired; err != nil {
			t.Fatal(err)
		}
		if s := task.Status(); s.Skipped != 2 || !s.Next.Equal(registered.Add(3*time.Second)) {
			t.Errorf("after Fire: %+v", s)
		}
	})
}

func TestScheduledClockChanges(t *testing.T) {
	calendar, err := (CronSpec{Minute: []int{0}, Location: time.UTC}).Compile()
	if err != nil {
		t.Fatal(err)
	}
	const stepAt = 4*time.Minute + 30*time.Second
	for _, tc := range []struct {
		name     string
		schedule Schedule
		step     time.Duration
		earliest time.Duration // elapsed time from registration
		latest   time.Duration
	}{
		{"calendar waits after rollback", calendar, -5 * time.Minute, 65 * time.Minute, 65 * time.Minute},
		{"calendar notices skipped deadline", calendar, 56 * time.Minute, stepAt, stepAt + time.Minute},
		{"interval ignores rollback", Every(time.Hour), -5 * time.Minute, time.Hour, time.Hour},
		{"interval ignores forward jump", Every(time.Hour), 56 * time.Minute, time.Hour, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				p, err := worker.New(ctx, "clock-change")
				if err != nil {
					t.Fatal(err)
				}
				defer p.Close(ctx)
				m := newTasks(ctx, func() *worker.Pool { return p })
				start := time.Now() // synctest starts on a UTC hour boundary.
				until := func(next time.Time) time.Duration {
					now := time.Now()
					if !now.Before(start.Add(stepAt)) {
						now = now.Add(tc.step)
					}
					return next.Sub(now)
				}
				task, err := m.start(ctx, "clock", KindSchedule, "", nil, func(task *Task) error {
					return task.scheduled(tc.schedule, func(context.Context) error { return ErrDone }, until)
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := task.wait(ctx); err != nil {
					t.Fatal(err)
				}
				if got := task.Status().LastStart.Sub(start); got < tc.earliest || got > tc.latest {
					t.Fatalf("handler started after %v, want between %v and %v", got, tc.earliest, tc.latest)
				}
			})
		})
	}
}

func TestCoalesceMissedTicks(t *testing.T) {
	calendar, err := (CronSpec{Minute: []int{1, 3, 7}, Location: time.UTC}).Compile()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		schedule Schedule
		busy     time.Duration
		skipped  uint64
		nextRun  time.Duration // from registration, 250 ms past the hour
	}{
		{"billion ticks ending on boundary", Every(time.Nanosecond), time.Second, 1_000_000_000, time.Second + time.Nanosecond},
		{"fractional interval", Every(1500 * time.Millisecond), 3200 * time.Millisecond, 2, 4500 * time.Millisecond},
		{"whole-second default", Every(0), 3 * time.Second, 3, 3750 * time.Millisecond},
		{"irregular calendar", calendar, 5 * time.Minute, 2, 7*time.Minute - 250*time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				p, err := worker.New(ctx, "coalesce")
				if err != nil {
					t.Fatal(err)
				}
				defer p.Close(ctx)
				m := newTasks(ctx, func() *worker.Pool { return p })
				time.Sleep(250 * time.Millisecond)
				first := true
				task, err := m.Schedule(ctx, "clock", tc.schedule, func(context.Context) error {
					if !first {
						return ErrDone
					}
					first = false
					time.Sleep(tc.busy)
					return nil
				}, WithRunAtStart(), WithCoalesce())
				if err != nil {
					t.Fatal(err)
				}
				if err := task.wait(ctx); err != nil {
					t.Fatal(err)
				}
				s := task.Status()
				if s.Skipped != tc.skipped || s.LastStart.Sub(s.Registered) != tc.nextRun || s.Runs != 2 {
					t.Fatalf("got %d skipped, next run after %v, %d runs; want %d skipped, next after %v, 2 runs",
						s.Skipped, s.LastStart.Sub(s.Registered), s.Runs, tc.skipped, tc.nextRun)
				}
			})
		})
	}
}

func TestSetDefault(t *testing.T) {
	previous := Default()
	t.Cleanup(func() { defaultTasks.Store(previous) })
	m := New(t.Context())
	Set(m)
	if Default() != m {
		t.Fatal("Default replaced the installed manager")
	}
	replacement := New(t.Context())
	Set(replacement)
	if Default() != replacement {
		t.Fatal("Set did not replace the initialized manager")
	}
}
