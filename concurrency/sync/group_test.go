package sync

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gostdlib/base/retry/exponential"
)

// TestGroupBackoff checks that a job retried with a backoff is accounted for once and that only its final error is
// recorded. Prior to this, every attempt called wg.Done(), so a job that was retried made Wait() return before the
// other jobs finished and then panicked with a negative WaitGroup counter.
func TestGroupBackoff(t *testing.T) {
	const attempts = 3
	b, err := exponential.New(
		exponential.WithPolicy(
			exponential.Policy{
				InitialInterval: time.Millisecond,
				Multiplier:      1.5,
				MaxInterval:     2 * time.Millisecond,
				MaxAttempts:     attempts,
			},
		),
	)
	if err != nil {
		t.Fatal(err)
	}
	errTransient := errors.New("transient")

	tests := []struct {
		name string
		pool WorkerPool
		// perCall uses WithBackoff() instead of Group.Backoff.
		perCall     bool
		cancelOnErr bool
		// failures is the number of attempts that fail before one succeeds.
		failures int32
		wantErr  bool
	}{
		{name: "Group.Backoff: succeeds on the last attempt", failures: attempts - 1},
		{
			name:     "Group.Backoff with a Pool: succeeds on the last attempt",
			pool:     fakeDecliningPool{},
			failures: attempts - 1,
		},
		{name: "WithBackoff(): succeeds on the last attempt", perCall: true, failures: attempts - 1},
		{
			name:        "Group.Backoff with CancelOnErr: a failed attempt does not cancel",
			cancelOnErr: true,
			failures:    attempts - 1,
		},
		{name: "Group.Backoff: every attempt fails", failures: attempts, wantErr: true},
		{
			name:     "WithBackoff() with a Pool: every attempt fails",
			pool:     fakeDecliningPool{},
			perCall:  true,
			failures: attempts,
			wantErr:  true,
		},
	}

	for _, test := range tests {
		ctx, cancel := context.WithCancel(context.Background())
		grp := Group{Pool: test.pool}
		if test.cancelOnErr {
			grp.CancelOnErr = cancel
		}
		var opts []GoOption
		if test.perCall {
			opts = append(opts, WithBackoff(b))
		} else {
			grp.Backoff = b
		}

		// This job is held open so an extra wg.Done() from the retried job would let Wait() return early.
		release := make(chan struct{})
		grp.Go(ctx, func(ctx context.Context) error {
			<-release
			return nil
		})
		var made atomic.Int32
		lastAttempt := make(chan struct{})
		grp.Go(
			ctx,
			func(ctx context.Context) error {
				n := made.Add(1)
				if n == attempts {
					close(lastAttempt)
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if n <= test.failures {
					return errTransient
				}
				return nil
			},
			opts...,
		)

		waitErr := make(chan error, 1)
		go func() {
			waitErr <- grp.Wait(context.Background())
		}()

		select {
		case <-lastAttempt:
		case <-time.After(5 * time.Second):
			t.Errorf("TestGroupBackoff(%s): job made %d attempts, want %d", test.name, made.Load(), attempts)
			close(release)
			cancel()
			continue
		}
		select {
		case <-waitErr:
			t.Errorf("TestGroupBackoff(%s): Wait() returned before all jobs finished", test.name)
			close(release)
			cancel()
			continue
		case <-time.After(50 * time.Millisecond):
		}
		close(release)

		select {
		case err = <-waitErr:
		case <-time.After(5 * time.Second):
			t.Errorf("TestGroupBackoff(%s): Wait() did not return", test.name)
			cancel()
			continue
		}
		cancel()

		if made.Load() != attempts {
			t.Errorf("TestGroupBackoff(%s): job made %d attempts, want %d", test.name, made.Load(), attempts)
		}
		switch {
		case err == nil && test.wantErr:
			t.Errorf("TestGroupBackoff(%s): got err == nil, want err != nil", test.name)
		case err != nil && !test.wantErr:
			t.Errorf("TestGroupBackoff(%s): got err == %s, want err == nil", test.name, err)
		case err != nil:
			var errs *Errors
			if !errors.As(err, &errs) || len(errs.Errors()) != 1 || !errors.Is(errs.Joined(), errTransient) {
				t.Errorf("TestGroupBackoff(%s): got err == %v, want only the final transient error", test.name, err)
			}
		}
	}
}

// TestGroupReuse checks that each Wait() on a reused Group reports only the errors of its own round, and that an error
// it returned does not change when the Group is used again. Prior to this, Wait() returned the Group's own Errors, which
// were never cleared, so every round reported all earlier errors and the earlier results grew with them.
func TestGroupReuse(t *testing.T) {
	errA := errors.New("a")
	errB := errors.New("b")
	errC := errors.New("c")

	tests := []struct {
		name string
		// rounds lists the errors returned by the jobs of each round. Job i runs WithIndex(i) and nil is a success.
		rounds [][]error
	}{
		{name: "an error then a success", rounds: [][]error{{errA}, {nil}}},
		{name: "errors in every round", rounds: [][]error{{errA, nil}, {nil, errB, errC}, {errA}}},
	}

	for _, test := range tests {
		grp := Group{}
		got := make([]error, len(test.rounds))
		for r, round := range test.rounds {
			for i, err := range round {
				grp.Go(context.Background(), func(context.Context) error { return err }, WithIndex(i))
			}
			got[r] = grp.Wait(context.Background())
		}

		// Checked once every round has run, so a result that a later round changed is caught.
		for r, round := range test.rounds {
			var want []IndexErr
			for i, err := range round {
				if err != nil {
					want = append(want, IndexErr{Index: i, Err: err})
				}
			}
			if want == nil {
				if got[r] != nil {
					t.Errorf("TestGroupReuse(%s): round %d: got err == %v, want err == nil", test.name, r, got[r])
				}
				continue
			}

			var errs *Errors
			if !errors.As(got[r], &errs) {
				t.Errorf("TestGroupReuse(%s): round %d: got err == %v, want *Errors", test.name, r, got[r])
				continue
			}
			var gotErrs []IndexErr
			for _, err := range errs.Errors() {
				ie, _ := err.(IndexErr)
				gotErrs = append(gotErrs, ie)
			}
			slices.SortFunc(gotErrs, func(a, b IndexErr) int { return cmp.Compare(a.Index, b.Index) })
			if !slices.Equal(gotErrs, want) {
				t.Errorf("TestGroupReuse(%s): round %d: got errors %v, want %v", test.name, r, gotErrs, want)
			}
		}
	}
}
