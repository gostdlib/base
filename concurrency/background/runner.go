package background

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/gostdlib/base/retry/exponential"
)

// Each published snapshot is immutable. Only the owner (or the worker it is
// synchronously waiting on) writes status.
func (t *Task) store(s Status) { t.status.Store(&s) }

// fatalItemError carries the handler's error to the owner, which unregisters
// the task before panicking. Scheduler errors are not handler failures.
type fatalItemError struct{ error }

func (t *Task) itemResult(err error) error {
	if t.runCtx.Err() != nil {
		return ErrStopped
	}
	if err == nil || errors.Is(err, ErrDone) {
		return err
	}
	if t.options.panicOnFailure {
		return fatalItemError{err}
	}
	// Retry may have wrapped the last attempt's error. Backoff for this item
	// is over; keep its final error without counting another failed attempt.
	s := t.Status()
	s.State, s.LastErr = Waiting, err
	t.store(s)
	return nil
}

func (t *Task) run(fn Func) error {
	if t.options.backoff == nil {
		return t.attempt(t.runCtx, fn, false)
	}
	var result error
	err := t.options.backoff.Retry(t.runCtx, func(ctx context.Context, rec exponential.Record) error {
		if rec.Attempt > 1 && t.options.jitter > 0 {
			timer := time.NewTimer(rand.N(t.options.jitter))
			defer timer.Stop()
			select {
			case <-ctx.Done():
				result = ErrStopped
				return nil
			case <-timer.C:
			}
		}
		result = t.attempt(ctx, fn, rec.Attempt > 1)
		if ctx.Err() != nil || errors.Is(result, ErrDone) {
			return nil // Clean termination is not a retryable failure.
		}
		return result
	})
	if t.runCtx.Err() != nil {
		return ErrStopped
	}
	if err != nil {
		return err
	}
	return result
}

func (t *Task) attempt(ctx context.Context, fn Func, retry bool) error {
	s := t.Status()
	admitCtx := ctx
	if !retry && s.Kind == KindSignal {
		// The receive committed us to one invocation. Only pool admission is
		// detached; the handler still observes Stop, and retries can be canceled.
		admitCtx = context.WithoutCancel(ctx)
	}
	if admitCtx.Err() != nil {
		return ErrStopped
	}
	var result error
	done := make(chan struct{})
	if !t.pool.get().Submit(admitCtx, func() {
		defer close(done)
		if admitCtx.Err() != nil {
			result = ErrStopped
			return
		}
		s.State, s.LastStart = Running, time.Now()
		s.Runs++
		if retry && s.Kind == KindDaemon {
			s.Restarts++
		}
		t.store(s)

		runCtx := ctx
		if t.options.timeout > 0 {
			var cancel context.CancelFunc
			runCtx, cancel = context.WithTimeout(ctx, t.options.timeout)
			defer cancel()
		}
		runCtx, sp := t.telemetry.start(runCtx, s, retry)
		defer t.telemetry.end(runCtx, sp, s.LastStart)
		result = fn(runCtx)
		s.LastEnd = time.Now()
		result = attemptResult(ctx, runCtx, s.LastEnd, result)
		switch {
		case ctx.Err() != nil:
			s.State = Stopped
		case errors.Is(result, ErrDone):
			s.State = Done
		case result != nil:
			s.State, s.LastErr = Waiting, result
			if t.options.backoff != nil {
				s.State = Backoff
			}
			s.Failures++
			t.telemetry.failed(runCtx, sp, result)
		default:
			s.State = Waiting
		}
		t.store(s)
	}) {
		return ErrStopped
	}
	<-done // Even on cancellation, Stop must wait until the handler returns.
	return result
}

func attemptResult(taskCtx, runCtx context.Context, end time.Time, err error) error {
	if taskCtx.Err() != nil {
		return ErrStopped
	}
	// The handler can finish after its deadline but before the timer cancels runCtx.
	deadline, ok := runCtx.Deadline()
	if !ok || end.Before(deadline) {
		return err
	}
	switch {
	case err == nil || errors.Is(err, ErrDone):
		return context.DeadlineExceeded
	case errors.Is(err, context.DeadlineExceeded):
		return err
	default:
		return errors.Join(err, context.DeadlineExceeded)
	}
}

// waitForTick returns nil for a scheduled tick or the reply channel for a manual fire.
func (t *Task) waitForTick(next time.Time, calendar bool, until func(time.Time) time.Duration) (chan fireResult, error) {
	const recheck = time.Minute
	wait := until(next)
	if calendar {
		// Elapsed-time timers do not wake when the wall clock jumps forward.
		wait = min(wait, recheck)
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case <-t.runCtx.Done():
			return nil, ErrStopped
		case reply := <-t.fire:
			return reply, nil
		case <-timer.C:
			if calendar {
				if remaining := until(next); remaining > 0 {
					timer.Reset(min(remaining, recheck))
					continue
				}
			}
			return nil, nil
		}
	}
}

func (t *Task) scheduled(schedule Schedule, fn Func, until func(time.Time) time.Duration) error {
	nextAfter := func(prev time.Time) (time.Time, error) {
		next := schedule.Next(prev)
		if !next.IsZero() && !next.After(prev) {
			return time.Time{}, fmt.Errorf("background: schedule did not advance past %s", prev)
		}
		return next, nil
	}

	period := fixedInterval(schedule)
	next, err := nextAfter(t.Status().Registered)
	if err != nil {
		return err
	}
	setNext := func() {
		s := t.Status()
		s.Next = next
		t.store(s)
	}
	setNext()
	run := func(tick bool) (result, stop error) {
		if tick {
			next, stop = nextAfter(next)
			if stop != nil {
				return nil, stop
			}
			setNext()
		}
		result = t.run(fn)
		stop = t.itemResult(result)
		if stop == nil && t.options.coalesce {
			next, stop = t.skipMissed(next, period, nextAfter)
		}
		return result, stop
	}
	for immediate := t.options.runAtStart; immediate || !next.IsZero(); immediate = false {
		if t.runCtx.Err() != nil {
			return ErrStopped
		}
		var reply chan fireResult
		if !immediate {
			reply, err = t.waitForTick(next, period == 0, until)
			if err != nil {
				return err
			}
			// A manual request can win the select even after the tick is due.
			// Give that tick its normal turn before the manual run can coalesce it.
			if reply != nil && t.options.coalesce && until(next) <= 0 {
				if _, stop := run(true); stop != nil || next.IsZero() {
					reply <- fireResult{err: ErrStopped, exiting: true}
					return stop
				}
			}
		}
		result, stop := run(!immediate && reply == nil)
		if reply != nil {
			reply <- fireResult{err: result, exiting: stop != nil || next.IsZero()}
		}
		if stop != nil {
			return stop
		}
	}
	return nil
}

func (t *Task) skipMissed(next time.Time, period time.Duration, nextAfter func(time.Time) (time.Time, error)) (time.Time, error) {
	s := t.Status()
	var skipped int64
	for !next.IsZero() && !next.After(s.LastEnd) {
		if t.runCtx.Err() != nil {
			return time.Time{}, ErrStopped
		}
		if period > 0 {
			late := s.LastEnd.Sub(next)
			skipped = int64(late/period) + 1
			// Stay on the original tick grid without multiplying skipped by period.
			next = next.Add(late - late%period).Add(period)
			break
		}
		skipped++
		var err error
		next, err = nextAfter(next)
		if err != nil {
			return time.Time{}, err
		}
	}
	if skipped != 0 {
		t.telemetry.skipped.Add(t.runCtx, skipped, t.telemetry.labels)
		s.Skipped += uint64(skipped)
		s.Next = next
		t.store(s)
	}
	return next, nil
}
