/*
Package worker provides a Pool of goroutines where you can submit Jobs
to be run by an exisiting goroutine instead of spinning off a new goroutine. This pool provides
goroutine reuse in a non-blocking way. The pool will have an always available number of
goroutines equal to the number of CPUs on the machine. Any Submit() calls that cause a queue
block will cause a new goroutine to be created. These extra goroutines will continue to process
jobs until they are idle for a certain amount of time. At that point they will be collected.
This prevents work from being blocked by a queue that is full.

This pool can create other synchronization primitives such as a Limited pool that allows reuse while
limiting the number of concurrent goroutines. You can also create a Group object, an alternative to WaitGroup,
that will allow safe execution of a number of goroutines and then wait for them to finish.

The Pool will also provide metrics on the number of goroutines that have been created and are running.

The Pool is NOT for background processing that has no return values. It is for processing that needs to
be done in the foreground but you don't want to spin off a new goroutine for each job. For background
processing, you should use the base/concurrency/background package.

Normal way of getting a Pool (using the default Pool):

	pool := context.Pool(ctx)

Creating a Pool that has its own metrics:

	pool := context.Pool(ctx).Sub(ctx, "poolNameUniqueToPkg")

Creating a completely separate Pool (rarely needed):

	pool, err := worker.New(ctx, "myPool")
	// Wait for the pool to finish and stop all goroutines. Because we didn't set a deadline
	// this will wait up to 30 seconds. See Close() for details.
	defer p.Close(ctx)

Example of creating and using a Pool:

	ctx := context.Background() // Use base/context package to create a context.

	// Submit a job to the pool.
	// This will be run by an existing goroutine in the pool.
	// If there are no goroutines available, a new one will be created.
	// If the context is canceled before the job is run, the job will not be run.
	// If the context is canceled after the job is run, it is the responsibility of the job to check the context
	// and return if it is canceled.
	pool.Submit(
		ctx,
		func() { fmt.Println("Hello, world!") },
	})

Generally you don't wait for the pool to finish. You can just let it run and submit jobs to it. You can call close,
but it is not necessary. If you need to wait for a specific group of goroutines to finish, you can use the
.Group() method.

Example of using the pool for a WaitGroup effect:

	g := pool.Group()

	// Spin off a goroutine that will run a job.
	g.Go(
		ctx,
		func(ctx context.Context) error {
			fmt.Println("Hello, world!")
			return nil
		},
	)

	// Wait for all goroutines to finish. If ctx is canceled, it will return immediately with an error
	// (which we aren't capturing as we aren't cancelling).
	if err := g.Wait(ctx); err != nil {
		// Do something
	}

If you need to limit the number of concurrent goroutines that can run for something, you can create a Limited
pool from the Pool.

Example of creating and using a Limited pool:

	// Create a Limited pool from the Pool.
	// This will limit the number of concurrent goroutines to 10.
	l, err := p.Limited(ctx, "poolName", 10)
	if err != nil {
		panic(err)
	}

	l.Submit(
		ctx,
		func() { fmt.Println("Hello, world!") },
	)

	l.Wait() // Again, generally we don't wait for the pool to finish.

You can also use the Limited pool with a WaitGroup effect:

	g := l.Group()

	g.Go(
		ctx,
		func() error {
			fmt.Println("Hello, world!")
			return nil
		},
	)

	if err := g.Wait(ctx); err != nil {
		// Do something
	}

We also provide a PriorityQueue for running jobs from pools. It is recommended to use a Limited pool.

	for i, work := range []func() {
		job := QJob{Priority: i, Work: work}
		limitedPool.Submit(ctx, job)
	}

There is package, base/values/generics/promises, that offers a Promise object for submitting a job and getting the
result back. This is useful for when you want to run a job, do some other work, and then get the result back.

	p := NewPromise[string]()

	_ := g.Submit(
		ctx,
		func(ctx) error {
			p.Set(ctx, "Hello, world!", nil)
			return nil
		},
	)

	// Do other work...

	fmt.Println(p.Get().V)
*/
package worker

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	bSync "github.com/gostdlib/base/concurrency/sync"
	internalCtx "github.com/gostdlib/base/internal/context"
	"github.com/gostdlib/base/telemetry/log"
	"github.com/gostdlib/base/telemetry/otel/metrics"
	"github.com/gostdlib/base/telemetry/otel/trace/span"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Pool provides a worker pool that can be used to submit functions to be run by a goroutine. This provides
// goroutine reuse in a non-blocking way. The pool will have an always available number of goroutines equal
// to the number of CPUs on the machine. Any Submit() calls that exceed this number will cause a new goroutine
// to be created that will run until some idle timeout. You can create other synchronization primitives
// such as a Limited pool that allows reuse while limiting the number of concurrent goroutines. You can also
// create a Group object that will allow safe execution of a number of goroutines and then wait for them to
// finish. Generally you only need to use a single Pool for an entire application. If using the
// base/context package, there is a Pool tied to the context that can be used.
type Pool struct {
	// name is the name of the pool used for metrics and logging.
	name string
	// queue is the channel that contains the functions to be run, populated by Submit().
	queue chan runArgs
	opts  poolOpts

	wg         sync.WaitGroup
	running    atomic.Int64
	goRoutines *atomic.Int64
	metrics    *poolMetrics

	// limits is the chain of semaphores a Submit() must acquire before a job can run, ordered from the
	// outermost (root-most) Limited ancestor to this pool's own limit. A Sub() or Limited() pool inherits
	// its ancestors' semaphores so work submitted through a child is still bounded by every parent Limited
	// pool. Empty means this pool is unlimited.
	limits []bSync.Semaphore
	// limitN is the effective concurrency limit for this pool: the smallest capacity in limits. 0 means
	// unlimited.
	limitN int

	// child indicates this pool is not a root pool but one that is created with .Sub().
	child bool
}

type poolOpts struct {
	// size is the number of always available goroutines.
	size int
	// timeout is the time to wait for a job before timing out. If a timeout occurs the goroutine will be
	// collected.
	timeout time.Duration
	// disableLimitedWarn disables warnings when waiting for a limited pool slot.
	disableLimitedWarn bool
}

func (p poolOpts) defaults() poolOpts {
	if p.size < 1 {
		p.size = runtime.NumCPU()
	}
	if p.timeout <= 0 {
		p.timeout = time.Second
	}
	return p
}

// Option is an option for New().
type Option func(poolOpts) (poolOpts, error)

// WithSize sets the amount of goroutines that are always available. By default this is set to the number
// of CPUs on the machine. Any submissions that exceed this number will cause a new goroutine to be created
// and stored in a sync.Pool for reuse. For spikey workloads, the defaults should be sufficient. For constant
// high loads, you may want to increase this number. Remember that increased number of goroutines over the
// number of CPUs will cause context switching and slow down processing if doing data intensive work that doesn't
// require immediate responses.
func WithSize(size int) func(poolOpts) (poolOpts, error) {
	return func(opts poolOpts) (poolOpts, error) {
		if size < 1 {
			return opts, fmt.Errorf("cannot have a Pool with size < 1")
		}
		opts.size = size
		return opts, nil
	}
}

// WithRunnerTimeout sets the time a goroutine runner that is not always available will wait for a job before
// timing out. If a timeout occurs, the goroutine will be collected. If <= 0, there is no timeout which means
// that any new goroutine created will always be available and never be collected. That is usually not a good
// idea that can cause memory leaks via goroutine leaks. Default is 1 second.
func WithRunnerTimeout(timeout time.Duration) func(poolOpts) (poolOpts, error) {
	return func(opts poolOpts) (poolOpts, error) {
		opts.timeout = timeout
		return opts, nil
	}
}

// WithDisableLimitedWarn disables warnings when waiting for a limited pool slot. By default, if a Submit() to a
// Limited pool waits more than 30 seconds to acquire a slot, a warning will be logged. This option
// disables that warning for rare instances where a long wait is expected. This warning is useful to
// catch misconfigurations where you might have child goroutines submitting to the same Limited pool
// causing a deadlock.
func WithDisableLimitedWarn(disable bool) func(poolOpts) (poolOpts, error) {
	return func(opts poolOpts) (poolOpts, error) {
		opts.disableLimitedWarn = disable
		return opts, nil
	}
}

// New creates a new worker pool. The name is used for logging and metrics. The pool will have an always
// available number of goroutines equal to the number of CPUs on the machine. Any Submit() calls that exceed
// this number will cause a new goroutine to be created. The context should
// have the meter provider via our context package to allow for metrics to be emitted.
func New(ctx context.Context, name string, options ...Option) (*Pool, error) {
	opts := poolOpts{}.defaults()
	for _, o := range options {
		var err error
		opts, err = o(opts)
		if err != nil {
			return nil, err
		}
	}

	// HEY YOU, YEAH YOU! NEVER give this buffer, if you do this is going to give you a nasty
	// bug that is impossible to track down.
	queue := make(chan runArgs) // If you put a buffer here, I'll be the girl with the hair in The Ring and you have 7 days before I get you

	var pm *poolMetrics
	if name != "" {
		name = metrics.MeterName(2) + "/" + name
		pm = newPoolMetrics(internalCtx.MeterProvider(ctx), name)
	}

	p := &Pool{
		queue:      queue,
		name:       name,
		opts:       opts,
		metrics:    pm,
		goRoutines: &atomic.Int64{},
	}

	// Start the goroutines that will run forever.
	for i := 0; i < opts.size; i++ {
		r := runner{queue: queue, goRoutines: p.goRoutines, metrics: pm}
		go r.run()
	}

	return p, nil
}

// Close waits for all submitted jobs to stop, then stops all goroutines. It is ALMOST ALWAYS A BAD IDEA
// TO USE THIS. Almost always using this is using a bad pattern. To use this safely you should not use
// .Sub(), .Group(), ... that can use this pool, because then you don't have control of tasks that can take too
// long. The best use case is to set a default pool that Context uses and then make subpools, limited pools and
// groups from this one pool. This gives maximum performance and resource control. And this can live until the
// program dies.
//
// If you really need Close(), it will wait until the passed Context deadline for everything to stop. If the
// deadline is not set, this has a maximum wait time of 30 * time.Second. If the pool is not closed by then,
// it will return. If you need to wait for all jobs to finish no matter how long it takes,
// use Wait() then call Close(). However, this can lead to a deadlock if you are waiting for a job that
// never finishes. If ctx is cancelled, Close will return immediately with the results of context.Cause(ctx).
// Closing a Sub pool will not have any effect on the parent.
func (p *Pool) Close(ctx context.Context) error {
	if p.metrics != nil {
		// Stop waiting for a meter provider so a pool closed before one is installed is not retained.
		p.metrics.group.Close()
	}
	done := make(chan struct{})

	go func() {
		p.wg.Wait() // Wait for execution to finish.
		if !p.child {
			close(p.queue) // Kill all goroutines.
		}
		close(done) // Inform this function that we are done.
	}()

	var timer *time.Timer
	if deadline, ok := ctx.Deadline(); ok {
		timer = time.NewTimer(time.Until(deadline))
	} else {
		timer = time.NewTimer(30 * time.Second)
	}
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-timer.C:
		return fmt.Errorf("timed out waiting for pool to close")
	case <-done:
		return nil
	}
}

// Wait will wait for all goroutines in the pool to finish execution. The pool's goroutines will continue to
// run and be available for reuse. Rarely used. Generally you should use .Group() to wait for a specific group of
// goroutines to finish. If a Sub pool, this will only wait for its running goroutines, not the parent.
// Because this uses a WaitGroup underneath, if you submit to the pool after calling Wait(), this will cause a
// race condition.
func (p *Pool) Wait() {
	p.wg.Wait()
}

// Len returns the current entries in the the channel that distributes to the pool.
func (p *Pool) Len() int {
	return len(p.queue)
}

// Running returns the number of running jobs in the pool. If this is a sub pool, it will only be the
// number for that pool
func (p *Pool) Running() int {
	return int(p.running.Load())
}

// GoRoutines returns the total number of goroutines that are currently in the pool. If this is Sub pool,
// this will be the number in the parent pool.
func (p *Pool) GoRoutines() int {
	return int(p.goRoutines.Load())
}

// StaticPool is the number of goroutines in the static pool in the pool or if a Sub pool, the parent pool.
func (p *Pool) StaticPool() int {
	return int(p.opts.size)
}

// Limit returns the maximum number of jobs that can run concurrently in this pool. This is the size set by
// Limited(), bounded by any parent Limited pool it was derived from. A return of 0 means the pool is unlimited.
func (p *Pool) Limit() int {
	return p.limitN
}

// Submit submits the function to be executed. If the context is canceled before the
// function is enqueued, the function will not be executed. Once enqueued, the function
// will run regardless of context cancellation; it is the responsibility of the function
// to check the context and return if it is canceled. Submit returns true if the function was
// accepted to run and false if it was declined (f is nil or the context was canceled before enqueue).
func (p *Pool) Submit(ctx context.Context, f func()) bool {
	if f == nil {
		return false
	}
	if len(p.limits) > 0 {
		return p.limitedSubmit(ctx, f)
	}
	return p.submit(ctx, f)
}

var warnTimer = 30 * time.Second

// Submit submits function f to be run. Context can be cancelled before submit, however if the function is
// already submitted it is the responsibility of the function to honor/not honor cancellation.
func (p *Pool) limitedSubmit(ctx context.Context, f func()) bool {
	spanner := span.Get(ctx)

	t := time.Now()

	// Fast-fail an already-cancelled context so we don't needlessly acquire/release limit
	// tokens (the actual no-run guarantee is enforced by submit()).
	if ctx.Err() != nil {
		return false
	}

	// Acquire a token from every semaphore in the chain. A nested Limited/Sub pool inherits its ancestors'
	// semaphores, so this bounds the job by this pool's limit and every parent Limited pool's limit.
	//
	// p.limits is ordered root-most first, so we acquire back-to-front: most-specific (narrowest) limit
	// first, broadest parent last. This ensures a submit that blocks waiting for a slot only holds its own
	// narrow tokens, never a broad parent token that a sibling pool needs. Acquiring parent-first would let
	// a submit stalled on a small child limit hog parent capacity and starve siblings.
	for i := len(p.limits) - 1; i >= 0; i-- {
		if !p.acquire(ctx, p.limits[i], t) {
			// Release only the tokens we already acquired (indices i+1..len-1); p.limits[i] was not.
			for j := i + 1; j < len(p.limits); j++ {
				p.limits[j].Release()
			}
			return false
		}
	}

	spanner.Event(
		"worker.Pool:Limited.Submit()",
		attribute.Int64("block_duration_ns", int64(time.Since(t))),
	)

	// Reaching here means we hold a token in every p.limits semaphore, so releaseAll releases exactly what
	// we hold. This avoids allocating a per-Submit slice and closure to track the acquired set.
	wrap := func() {
		defer p.releaseAll()
		f()
	}
	if !p.submit(ctx, wrap) {
		p.releaseAll() // Release the tokens since wrap() will never run.
		return false
	}
	return true
}

// releaseAll releases one token to every semaphore in p.limits. It must be called only on the limitedSubmit
// success path, where a token is held in each of them.
func (p *Pool) releaseAll() {
	for i := 0; i < len(p.limits); i++ {
		p.limits[i].Release()
	}
}

// logName returns p.name for use in log messages, or "unnamed" if the pool has no name.
func (p *Pool) logName() string {
	if p.name == "" {
		return "unnamed"
	}
	return p.name
}

// acquire blocks until a token is acquired from lim or ctx is cancelled, returning true if a token was
// acquired. start is when the enclosing Submit began waiting; unless disableLimitedWarn is set, acquire logs a
// warning at each warnTimer boundary of that total wait, so a submit blocked across several semaphores in the
// chain warns on its cumulative wait rather than resetting the clock per semaphore. Each warning reports the
// total time waited so far.
func (p *Pool) acquire(ctx context.Context, lim bSync.Semaphore, start time.Time) bool {
	// Fast path: try non-blocking acquire to avoid timer allocation in the common case.
	if ctx.Err() != nil {
		return false
	}
	if lim.TryAcquire() {
		return true
	}

	// Slow path: slot is contended, need to wait.
	if p.opts.disableLimitedWarn {
		return lim.AcquireContext(ctx)
	}

	for {
		// Wait until the next warnTimer boundary of total wait since start. A timeout (ctx still live) means
		// the submit has crossed another warnTimer of cumulative wait, so we warn and keep waiting; a
		// cancelled ctx means give up.
		next := warnTimer - time.Since(start)%warnTimer
		tctx, cancel := context.WithTimeout(ctx, next)
		acquired := lim.AcquireContext(tctx)
		cancel()
		if acquired {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		log.Default().Warn(fmt.Sprintf("worker.Pool(%s): waited %v for a limited pool slot", p.logName(), time.Since(start).Round(time.Second)))
	}
}

// submit submits the function to be executed. If the context is canceled before the
// function is enqueued, the function will not be executed. Once enqueued, the function
// will run regardless of context cancellation; it is the responsibility of the function
// to check the context and return if it is canceled.
// Returns true if the job was enqueued, false if ctx was cancelled before enqueue.
func (p *Pool) submit(ctx context.Context, f func()) bool {
	spanner := span.Get(ctx)

	if f == nil {
		return false
	}

	// Honor Submit's documented contract: a context already cancelled before enqueue means the
	// job must not run. Without this, the select below races <-ctx.Done() against p.queue<-args
	// and enqueues (runs) the job a fraction of the time.
	if ctx.Err() != nil {
		return false
	}

	now := time.Now()

	args := p.newRunArgs(ctx, f)

	p.wg.Add(1)
	select {
	// User cancelled before we could submit.
	case <-ctx.Done():
		args.done() // This will decrement the waitgroup.
		return false
	// Try to submit the job.
	case p.queue <- args:
	// We couldn't submit the job because the queue is full. We will create a new goroutine
	// and submit the job to that goroutine. This goroutine will be collected if it sits idle.
	// for too long.
	default:
	tryAgain:
		r := runner{queue: p.queue, timeout: p.opts.timeout, goRoutines: p.goRoutines, metrics: p.metrics}
		go r.run()

		select {
		case <-ctx.Done():
			args.done() // This will decrement the waitgroup.
			return false
		case p.queue <- args:
		// default can happen if the queue fills again with another job before we can submit. In those cases,
		// we will try again to create a new goroutine and submit the job. This is a rare case, but can happen
		// if the number of CPUs is very low.
		default:
			runtime.Gosched()
			goto tryAgain
		}
	}
	p.submitEvent(spanner, now)
	return true
}

var numCPU int

func init() {
	currentMaxProcs := runtime.GOMAXPROCS(-1)
	if currentMaxProcs > 0 && currentMaxProcs < runtime.NumCPU() {
		numCPU = currentMaxProcs
		return
	}
	numCPU = runtime.NumCPU()
}

// Limited creates a Limited pool from the Pool. "size" is the number of goroutines that can execute concurrently.
// If the size is less than 1, it will be set to GOMAXPROCS if that value is less than NumCPU. Otherwise
// NumCPU will be used. If name is not empty, it will be used for its own metrics. The Limited pool will share
// the same underlying queue and goroutines as the parent Pool, but will limit the number of concurrent
// goroutines that can execute at the same time. If the parent is itself a Limited pool, the new pool is also
// bounded by the parent's limit; if the requested size exceeds the parent's limit, a warning is logged and the
// parent's limit is used.
func (p *Pool) Limited(ctx context.Context, name string, size int) *Pool {
	if size < 1 {
		size = numCPU
	}
	s := p.Sub(ctx, name) // Inherits the parent's limits chain and limitN.

	// A Limited pool derived from a Limited parent is bounded by the parent. If the requested size is larger
	// than the parent's limit, the parent's limit is the real ceiling, so we warn and adopt it rather than
	// adding a wider semaphore that could never bind.
	if p.limitN > 0 && size > p.limitN {
		log.Default().Warn(fmt.Sprintf("worker.Pool(%s): Limited() size %d exceeds parent limit %d; using parent limit %d", s.logName(), size, p.limitN, p.limitN))
		return s
	}

	sem := bSync.NewSemaphore(size)
	limits := make([]bSync.Semaphore, len(p.limits), len(p.limits)+1)
	copy(limits, p.limits)
	s.limits = append(limits, sem)
	s.limitN = size
	return s
}

// Default returns the package-level default pool. This is useful when you hold a Limited pool from a Context but
// need a feeder goroutine that runs outside that limit, without coming directly to the worker package to access it.
func (p *Pool) Default() *Pool {
	return Default()
}

// Group returns a sync.Group that can be used to spin off goroutines and then wait for them to finish.
// This will use the Pool. Safer than a sync.Group.
func (p *Pool) Group() bSync.Group {
	return bSync.Group{Pool: p}
}

// PriorityQueue provides a strict priority queue that can be used to submit jobs to the pool.
// You SHOULD use a Limited() pool to control the number of concurrent jobs. maxSize
// is the maximum size of the queue. A size < 1 will panic.
// Note: In a PriorityQueue, jobs are processed in order of priority, with higher priority jobs being
// processed first. This means that low priority jobs can stay in the queue forever as long as
// higher priority jobs continue to enter the queue.
func (p *Pool) PriorityQueue(maxSize int) *Queue {
	return newQueue(maxSize, p)
}

// Sub is used to create a new Pool that is backed by the current pool. This allows having
// shared pools that record different metrics. Running jobs are counted against the submitting pool;
// worker creation and lifetime are counted against the pool that spawned the worker.
// A sub pool cannot use more goroutines than the parent pool.
func (p *Pool) Sub(ctx context.Context, name string) *Pool {
	var pm *poolMetrics
	if name != "" {
		pm = newPoolMetrics(internalCtx.MeterProvider(ctx), metrics.MeterName(2)+"/"+name)
	}

	pool := &Pool{
		name:       name,
		queue:      p.queue,
		opts:       p.opts,
		metrics:    pm,
		wg:         sync.WaitGroup{},
		goRoutines: p.goRoutines,
		child:      true,
		// Inherit the parent's limit chain so a Sub() of a Limited pool stays bounded by the parent's
		// limit. Limited() may extend this chain with its own semaphore.
		limits: p.limits,
		limitN: p.limitN,
	}

	return pool
}

// Meter returns the meter for this pool.
func (p *Pool) Meter() metric.Meter {
	if p.metrics == nil {
		return nil
	}
	return p.metrics.meter
}

func (p *Pool) submitEvent(spanner span.Span, t time.Time) {
	spanner.Event(
		"Pool.Submit()",
		attribute.Int64("submit_latency_ns", int64(time.Since(t))),
	)
}

// runArgs is the arguments for a job to be run.
type runArgs struct {
	// ctx is the context the job was submitted with. It carries the submitter's values (span context, baggage) to
	// the per-job metric updates. It is not used for cancellation once the job is enqueued.
	ctx context.Context
	// f is the function to be run.
	f func()
	// p is the pool that the job is being run in.
	p *Pool
}

// done is called when the job is done.
func (r runArgs) done() {
	// This happens regardless if onDone is nil or not, as this waitgroup is for
	// the pool to know when the job is done.
	defer r.p.wg.Done()
}

// newRunArgs creates a new runArgs that will run f() in pool p, submitted with ctx.
func (p *Pool) newRunArgs(ctx context.Context, f func()) runArgs {
	return runArgs{ctx: ctx, f: f, p: p}
}

// runner is type used to listen for requests to run functions and then execute them one at at time.
// If the queue is empty, the runner will wait for a job to be submitted. If timeout is set, then the
// runner will wait for a job for that amount of time before timing out and being collected. This allows us
// to have a pool of goroutines that are always available and a pool of goroutines that are created on demand
// and then collected if they are idle for too long.
type runner struct {
	// goRoutines is the number of goroutines that are currently running.
	goRoutines *atomic.Int64
	// queue is the channel that contains the functions to be run.
	queue chan runArgs
	// timeout is the time to wait for a job before timing out. If <= 0, there is no timeout which means
	// the runner will always be available and never be collected.
	timeout time.Duration

	metrics *poolMetrics
}

func (r runner) runJob(job runArgs) {
	defer job.done()
	job.p.running.Add(1)
	defer job.p.running.Add(-1)
	if m := job.p.metrics; m != nil {
		running := m.StaticRunning
		if r.timeout > 0 {
			running = m.DynamicRunning
		}
		running.Add(job.ctx, 1)
		defer running.Add(job.ctx, -1)
	}
	job.f()
}

// run is the main loop for the runner. It will wait for a job to be submitted and then run it. If there is a
// timeout, it will wait for that amount of time before timing out and being collected. This should
// be run in a goroutine.
func (r runner) run() {
	// The runner-lifetime counters use context.Background(): a runner outlives the job that caused it to be spawned,
	// so that job's context does not describe it.
	var t *time.Timer
	switch {
	case r.timeout > 0:
		t = time.NewTimer(r.timeout)
		if r.metrics != nil {
			r.metrics.DynamicExists.Add(context.Background(), 1)
			defer r.metrics.DynamicExists.Add(context.Background(), -1)
			r.metrics.DynamicTotal.Add(context.Background(), 1)
		}
	case r.metrics != nil:
		r.metrics.StaticExists.Add(context.Background(), 1)
		defer r.metrics.StaticExists.Add(context.Background(), -1)
	}
	r.goRoutines.Add(1)
	defer r.goRoutines.Add(-1)
	for {
		if r.timeout > 0 {
			if err := r.runTimer(t); err != nil {
				return
			}
			continue
		}
		if err := r.runAlways(); err != nil {
			return
		}
	}
}

// runAlways runs the runner without a timeout. However it can be stopped by closing the queue.
func (r runner) runAlways() error {
	args, ok := <-r.queue
	if !ok {
		return fmt.Errorf("runner canceled")
	}
	r.runJob(args)
	return nil
}

// runTimer runs the runner with a timeout. If the timeout is reached, the runner will be collected.
func (r runner) runTimer(t *time.Timer) error {
	t.Reset(r.timeout)
	defer t.Stop()

	select {
	case args, ok := <-r.queue:
		if !ok {
			return fmt.Errorf("runner canceled")
		}
		r.runJob(args)
		return nil
	case <-t.C:
		return fmt.Errorf("runner timed out")
	}
}
