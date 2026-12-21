package exponential

import (
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/Azure/retry/exponential"
)

// Backoff provides a mechanism for retrying operations with exponential backoff. This can be used in
// tests without a fake/mock interface to simulate retries either by using the WithTesting()
// option or by setting a Policy that works with your test. This keeps code leaner, avoids
// dynamic dispatch, unneeded allocations and is easier to test.
type Backoff = exponential.Backoff

// Options are used to configure the backoff policy.
type Option = exponential.Option

// WithPolicy sets the backoff policy to use. If not specified, then DefaultPolicy is used.
// In addition to the checks done by New(), this rejects a Policy whose Multiplier or RandomizationFactor
// is NaN or infinite, or whose MaxInterval * Multiplier overflows a time.Duration. Such a Policy
// would otherwise produce zero or negative intervals and retry in a tight loop.
func WithPolicy(policy Policy) Option {
	return func(b *Backoff) error {
		if err := checkPolicyFloats(policy); err != nil {
			return err
		}
		return exponential.WithPolicy(policy)(b)
	}
}

// checkPolicyFloats validates the float math in a Policy that the upstream validation does not.
// Range errors (Multiplier <= 1, RandomizationFactor outside [0, 1], ...) are left to New().
func checkPolicyFloats(p Policy) error {
	if math.IsNaN(p.Multiplier) || math.IsInf(p.Multiplier, 0) {
		return errors.New("Policy.Multiplier must be a finite number")
	}
	if math.IsNaN(p.RandomizationFactor) || math.IsInf(p.RandomizationFactor, 0) {
		return errors.New("Policy.RandomizationFactor must be a finite number")
	}
	if float64(p.MaxInterval)*p.Multiplier >= math.MaxInt64 {
		return errors.New("Policy.MaxInterval * Policy.Multiplier overflows time.Duration")
	}
	return nil
}

// and is not used at this time.
type TestOption = exponential.TestOption

// WithTesting invokes the backoff policy with no actual delay.
// Cannot be used outside of a test or this will panic.
func WithTesting(options ...TestOption) Option {
	return exponential.WithTesting(options...)
}

// ErrTransformer is a function that can be used to transform an error before it is returned.
// The typical case is to make an error a permanent error based on some criteria in order to
// stop retries. The other use is to use errors.ErrRetryAfter as a wrapper to specify the minimum
// time the retry must wait based on a response from a service. This type allows packaging of custom
// retry logic in one place for reuse instead of in the Op. As ErrTransformrers are applied in order,
// the last one to change an error will be the error returned.
type ErrTransformer = exponential.ErrTransformer

// WithErrTransformer sets the error transformers to use. If not specified, then no transformers are used.
// Passing multiple transformers will apply them in order. If WithErrTransformer is passed multiple times,
// only the final transformers are used (aka don't do that).
func WithErrTransformer(transformers ...ErrTransformer) Option {
	return exponential.WithErrTransformer(transformers...)
}

// MaxRetryAfter returns an ErrTransformer that bounds how long a server can delay a retry with ErrRetryAfter.
// A server-provided delay is otherwise honored for as long as the Context allows, ignoring Policy.MaxInterval.
// If an ErrRetryAfter in the error asks for a delay longer than limit, retries stop and the error is returned
// wrapped with ErrPermanent. Shorter delays are honored as usual. Use this whenever the delay comes from
// a remote service you do not fully trust, such as a Retry-After header or a gRPC RetryInfo.
func MaxRetryAfter(limit time.Duration) ErrTransformer {
	return func(err error) error {
		// This walks the error chain the same way Backoff does when looking for the longest delay.
		for e := err; e != nil; e = errors.Unwrap(e) {
			var ra ErrRetryAfter
			if !errors.As(e, &ra) {
				break
			}
			if d := time.Until(ra.Time); d > limit {
				return fmt.Errorf("server requested a retry delay of %v which exceeds the maximum of %v: %w: %w", d, limit, err, ErrPermanent)
			}
		}
		return err
	}
}

// New creates a new Backoff instance with the given options.
func New(options ...Option) (*Backoff, error) {
	return exponential.New(options...)
}

// Must returns b if err == nil, otherwise it panics.
// Use: Must(New(options)) .
func Must(b *exponential.Backoff, err error) *exponential.Backoff {
	return exponential.Must(b, err)
}

// Record is the record of a Retry attempt.
type Record = exponential.Record

// Op is a function that can be retried.
type Op = exponential.Op

// RetryOption is an option for the Retry method. Functions that implement RetryOption
// provide an override on a single call.
type RetryOption = exponential.RetryOption

// WithMaxAttempts sets the maximum number of attempts to retry the operation. If not specified,
// the maximum number of attempts is determined by the policy. If the policy has a MaxAttempts
// greater than 0, that is used. If the policy has a MaxAttempts of 0, then there is no limit.
func WithMaxAttempts(max int) RetryOption {
	return exponential.WithMaxAttempts(max)
}
