package exponential_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/gostdlib/base/retry/exponential"
)

func TestLegacyPermanentError(t *testing.T) {
	legacy := errors.New("permanent error")
	for _, err := range []error{legacy, fmt.Errorf("operation: %w", legacy), errors.Join(errors.New("other"), legacy)} {
		b := exponential.Must(exponential.New(exponential.WithTesting(), exponential.WithErrTransformer(func(error) error { return err })))
		attempts := 0
		got := b.Retry(t.Context(), func(context.Context, exponential.Record) error {
			attempts++
			return errors.New("transient")
		}, exponential.WithMaxAttempts(2))
		if attempts != 1 || !errors.Is(got, err) || !errors.Is(got, legacy) || !errors.Is(got, exponential.ErrPermanent) || got.Error() != err.Error() {
			t.Errorf("Retry(%v) = %v after %d attempts; want both permanent identities after one attempt", err, got, attempts)
		}
	}

	for _, transient := range []error{errors.New("not a permanent error"), exponential.ErrRetryAfter{Time: time.Now()}} {
		b := exponential.Must(exponential.New(exponential.WithTesting()))
		if err := b.Retry(t.Context(), func(_ context.Context, r exponential.Record) error {
			if r.Attempt == 1 {
				return transient
			}
			return nil
		}, exponential.WithMaxAttempts(2)); err != nil {
			t.Errorf("Retry treated %v as a permanent error: %v", transient, err)
		}
	}
}

func TestWithPolicyRejectsBadFloats(t *testing.T) {
	t.Parallel()

	base := exponential.Policy{
		InitialInterval: 10 * time.Millisecond,
		Multiplier:      2,
		MaxInterval:     time.Second,
	}

	tests := []struct {
		name    string
		mod     func(p *exponential.Policy)
		wantErr bool
	}{
		{name: "Success: valid policy", mod: func(p *exponential.Policy) {}},
		{name: "Success: ThirtySecondsRetryPolicy", mod: func(p *exponential.Policy) { *p = exponential.ThirtySecondsRetryPolicy() }},
		{name: "Error: NaN Multiplier", mod: func(p *exponential.Policy) { p.Multiplier = math.NaN() }, wantErr: true},
		{name: "Error: +Inf Multiplier", mod: func(p *exponential.Policy) { p.Multiplier = math.Inf(1) }, wantErr: true},
		{name: "Error: Multiplier overflows MaxInterval", mod: func(p *exponential.Policy) { p.Multiplier = 1e300 }, wantErr: true},
		{name: "Error: NaN RandomizationFactor", mod: func(p *exponential.Policy) { p.RandomizationFactor = math.NaN() }, wantErr: true},
	}

	for _, test := range tests {
		p := base
		test.mod(&p)

		_, err := exponential.New(exponential.WithPolicy(p))
		switch {
		case err == nil && test.wantErr:
			t.Errorf("TestWithPolicyRejectsBadFloats(%s): got err == nil, want err != nil", test.name)
		case err != nil && !test.wantErr:
			t.Errorf("TestWithPolicyRejectsBadFloats(%s): got err == %s, want err == nil", test.name, err)
		}
	}
}

func TestMaxRetryAfter(t *testing.T) {
	t.Parallel()

	errSrv := errors.New("server error")

	tests := []struct {
		name          string
		delay         time.Duration
		wrap          bool
		wantPermanent bool
		wantAttempts  int
	}{
		{name: "Success: delay under the limit is honored", delay: 10 * time.Millisecond, wantAttempts: 2},
		{name: "Success: delay in the past is ignored", delay: -time.Hour, wantAttempts: 2},
		{name: "Error: delay over the limit stops retries", delay: time.Hour, wantPermanent: true, wantAttempts: 1},
		{name: "Error: wrapped delay over the limit stops retries", delay: time.Hour, wrap: true, wantPermanent: true, wantAttempts: 1},
	}

	for _, test := range tests {
		boff := exponential.Must(
			exponential.New(
				exponential.WithTesting(),
				exponential.WithErrTransformer(exponential.MaxRetryAfter(time.Minute)),
			),
		)

		attempts := 0
		err := boff.Retry(context.Background(), func(ctx context.Context, r exponential.Record) error {
			attempts++
			if attempts > 1 {
				return nil
			}
			var err error = exponential.ErrRetryAfter{Time: time.Now().Add(test.delay), Err: errSrv}
			if test.wrap {
				err = fmt.Errorf("call failed: %w", err)
			}
			return err
		})

		if attempts != test.wantAttempts {
			t.Errorf("TestMaxRetryAfter(%s): got %d attempts, want %d", test.name, attempts, test.wantAttempts)
		}
		if got := errors.Is(err, exponential.ErrPermanent); got != test.wantPermanent {
			t.Errorf("TestMaxRetryAfter(%s): got permanent error == %v, want %v (err: %v)", test.name, got, test.wantPermanent, err)
		}
		if test.wantPermanent && !errors.Is(err, errSrv) {
			t.Errorf("TestMaxRetryAfter(%s): returned error does not wrap the Op error: %v", test.name, err)
		}
	}
}
