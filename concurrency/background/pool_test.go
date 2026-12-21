package background

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gostdlib/base/concurrency/worker"
	internalCtx "github.com/gostdlib/base/internal/context"
)

// newPools creates n worker pools for a test to install with worker.Set. At cleanup it restores the default pool that
// was current when it was called, then closes the pools.
func newPools(t *testing.T, name string, n int) []*worker.Pool {
	t.Helper()
	orig := worker.Default()
	pools := make([]*worker.Pool, n)
	for i := 0; i < n; i++ {
		p, err := worker.New(t.Context(), "", worker.WithSize(1))
		if err != nil {
			t.Fatalf("%s: worker.New() err == %s, want err == nil", name, err)
		}
		pools[i] = p
	}
	t.Cleanup(func() {
		worker.Set(orig)
		for _, p := range pools {
			p.Close(context.Background())
		}
	})
	return pools
}

// observed is what a handler saw about the Sub pool running it.
type observed struct {
	parent  *worker.Pool
	sub     *worker.Pool
	running int
}

func TestGet(t *testing.T) {
	// Not parallel: worker.Set replaces the package-level default pool, which every manager here resolves.
	ctx := waitContext(t)
	pools := newPools(t, "TestGet", 3)
	a, b, carried := pools[0], pools[1], pools[2]

	// Each handler records the Sub pool its task resolved and whether that Sub pool counts this run as running, which
	// proves the run was submitted through it (and so runs on its parent's workers).
	schedule := func(m *Tasks, name string, seen *observed) *Task {
		// task is assigned before any Fire, and Fire's handoff orders that write before the handler's read.
		var task *Task
		task, err := m.Schedule(ctx, name, Every(time.Hour), func(context.Context) error {
			d := task.pool.cur.Load()
			*seen = observed{parent: d.parent, sub: d.sub, running: d.sub.Running()}
			return nil
		})
		if err != nil {
			t.Fatalf("TestGet: Schedule(%s) err == %s, want err == nil", name, err)
		}
		t.Cleanup(func() { task.Stop(context.Background()) })
		return task
	}

	// The manager is created before any worker.Set, as one built during package initialization would be.
	var early, viaCtx observed
	m := New(ctx)
	earlyTask := schedule(m, "early", &early)
	m2 := New(context.WithValue(ctx, internalCtx.PoolKey{}, carried))
	ctxTask := schedule(m2, "carried", &viaCtx)

	tests := []struct {
		name string
		// set is installed with worker.Set before the run; nil leaves the default unchanged.
		set  *worker.Pool
		task *Task
		seen *observed
		// wantParent is the default pool the run must use.
		wantParent *worker.Pool
		// wantReuse is true when the run must use the same Sub pool as the previous case's run.
		wantReuse bool
	}{
		{
			name:       "Success: a task on a manager created before worker.Set runs on the newly set pool",
			set:        a,
			task:       earlyTask,
			seen:       &early,
			wantParent: a,
		},
		{
			name:       "Success: another run on the same default reuses the cached background Sub pool",
			task:       earlyTask,
			seen:       &early,
			wantParent: a,
			wantReuse:  true,
		},
		{
			name:       "Success: changing the default again moves later runs to the newer pool and a new Sub pool",
			set:        b,
			task:       earlyTask,
			seen:       &early,
			wantParent: b,
		},
		{
			name:       "Success: a pool carried by the manager's context is ignored",
			task:       ctxTask,
			seen:       &viaCtx,
			wantParent: b,
		},
	}

	var prevSub *worker.Pool
	for _, test := range tests {
		if test.set != nil {
			worker.Set(test.set)
		}
		if err := test.task.Fire(); err != nil {
			t.Errorf("TestGet(%s): Fire() err == %s, want err == nil", test.name, err)
			continue
		}
		got := *test.seen
		if got.parent != test.wantParent {
			t.Errorf("TestGet(%s): run's default pool == %p, want %p", test.name, got.parent, test.wantParent)
		}
		if got.running != 1 {
			t.Errorf("TestGet(%s): Sub pool Running() during the run == %d, want 1", test.name, got.running)
		}
		if (got.sub == prevSub) != test.wantReuse {
			t.Errorf("TestGet(%s): reused the previous Sub pool == %t, want %t", test.name, got.sub == prevSub, test.wantReuse)
		}
		prevSub = got.sub
	}
}

func TestAttempt(t *testing.T) {
	// Not parallel: worker.Set replaces the package-level default pool, which every manager here resolves.
	ctx := waitContext(t)
	pools := newPools(t, "TestAttempt", 2)

	const tasks, values = 8, 200
	m := New(ctx)
	counts := make([][]atomic.Int32, tasks)
	chs := make([]chan int, tasks)
	registered := make([]*Task, tasks)
	for i := 0; i < tasks; i++ {
		counts[i] = make([]atomic.Int32, values)
		chs[i] = make(chan int)
		task, err := m.Signal(ctx, "stress", chs[i], func(_ context.Context, v int) error {
			counts[i][v].Add(1)
			return nil
		}, WithInstance(string(rune('a'+i))))
		if err != nil {
			t.Fatalf("TestAttempt: Signal() err == %s, want err == nil", err)
		}
		registered[i] = task
	}

	// Swap the default pool continuously while every task handles its values.
	stop := make(chan struct{})
	setterDone := make(chan struct{})
	go func() {
		defer close(setterDone)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			worker.Set(pools[i%len(pools)])
		}
	}()

	for i := 0; i < tasks; i++ {
		go func() {
			for v := 0; v < values; v++ {
				chs[i] <- v
			}
			close(chs[i])
		}()
	}
	for i, task := range registered {
		if err := task.wait(ctx); err != nil {
			t.Fatalf("TestAttempt: task %d did not finish: %s", i, err)
		}
	}
	close(stop)
	<-setterDone

	for i := 0; i < tasks; i++ {
		for v := 0; v < values; v++ {
			if got := counts[i][v].Load(); got != 1 {
				t.Errorf("TestAttempt: task %d value %d handled %d times, want 1", i, v, got)
			}
		}
	}
}
