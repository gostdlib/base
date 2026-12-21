/*
Package chans provides common operations on channels that normally have to be wrapped in select statements. This
does not replace complex select/channel operations, but for the common case of getting, putting and iterating
values on channels while using context or default statements, this package provides a simple interface.
*/
package chans

import (
	"context"
	"fmt"
	"iter"

	"github.com/gostdlib/base/concurrency/worker"
	"github.com/gostdlib/base/values/chans/dynamic"
)

//go:generate go tool github.com/gostdlib/base/values/generators/stringer -type=Result -linecomment

// Result indicates the result of a Get operation.
type Result uint8

const (
	// ResultUnknown indicates a Result that was never set. This always indicates a bug.
	ResultUnknown Result = 0 // Unknown
	// ResultOK indicates that a value was received from the channel and ctx was not done.
	ResultOK Result = 1 // OK
	// ResultOKCanceled indicates that a value was received from the channel and ctx was done by the time Get returned.
	// The value was taken off the channel and must be handled. If the channel is empty, ResultCtxDone is returned instead.
	ResultOKCanceled Result = 2 // OKCanceled
	// ResultClosed indicates that the channel was closed and drained. It is reported even if ctx is done.
	ResultClosed Result = 3 // Closed
	// ResultCtxDone indicates that ctx was done, there were no values on the channel and the channel was not closed.
	ResultCtxDone Result = 4 // CtxDone
)

// OK returns true if a value was received from the channel, even if ctx was done.
func (r Result) OK() bool {
	return r == ResultOK || r == ResultOKCanceled
}

// CanceledOrClosed returns true if ctx was done or the channel was closed. This includes ResultOKCanceled, which
// carries a value that must still be handled, so check OK() before stopping.
func (r Result) CanceledOrClosed() bool {
	return r == ResultOKCanceled || r == ResultClosed || r == ResultCtxDone
}

// Closed returns true if the channel was closed and drained.
func (r Result) Closed() bool {
	return r == ResultClosed
}

// Get returns the next value from ch and r says why it returned. v is only valid when r.OK() is true.
// Get prefers a ready value over a done ctx, so it keeps returning values after cancellation while ch has them; those
// are reported as ResultOKCanceled. A loop that must stop when ctx is done should stop on any result but ResultOK,
// after handling v when r.OK() is true. A loop that stops only on !r.OK() ends once producers stop sending, so use the
// stop-on-cancel pattern if a producer may outlive ctx.
// If ch is nil, it panics.
func Get[T any](ctx context.Context, ch <-chan T) (v T, r Result) {
	if ch == nil {
		panic("cannot receive from a nil channel")
	}
	var ok bool
	select {
	case <-ctx.Done():
		var closed bool
		v, ok, closed = TryGet(ch)
		switch {
		case ok:
			return v, ResultOKCanceled
		case closed:
			return v, ResultClosed
		}
		return v, ResultCtxDone
	case v, ok = <-ch:
		switch {
		case !ok:
			return v, ResultClosed
		case ctx.Err() != nil:
			return v, ResultOKCanceled
		}
		return v, ResultOK
	}
}

type tryGetOpt struct {
	// noPanic makes a nil channel return ok == false and closed == true instead of panicking. Defaults to false,
	// which panics on a nil channel.
	noPanic bool
}

// TryGetOption is an option for TryGet.
type TryGetOption func(tryGetOpt) tryGetOpt

// WithNoPanic sets TryGet to return the zero value of T, ok == false and closed == true if the channel is nil.
// By default, TryGet panics if the channel is nil.
func WithNoPanic() TryGetOption {
	return func(o tryGetOpt) tryGetOpt {
		o.noPanic = true
		return o
	}
}

// TryGet returns the next value from ch if available. ok is true if a value was received. closed is true if ch is
// closed and drained. On closed or empty channels, v is the zero value of T. If ch is nil, it panics unless
// WithNoPanic() is used, in which case it returns the zero value of T, ok == false and closed == true.
func TryGet[T any](ch <-chan T, options ...TryGetOption) (v T, ok, closed bool) {
	opts := tryGetOpt{}
	for _, opt := range options {
		opts = opt(opts)
	}
	if ch == nil {
		if opts.noPanic {
			return v, false, true
		}
		panic("cannot receive from a nil channel")
	}
	select {
	case v, ok = <-ch:
		return v, ok, !ok
	default:
		return v, false, false
	}
}

// Put sends a value to ch. If the context is done, it returns ok == false. If ch is nil, it panics.
func Put[T any](ctx context.Context, ch chan<- T, v T) (ok bool) {
	if ch == nil {
		panic("cannot send to a nil channel")
	}
	select {
	case <-ctx.Done():
		return false
	case ch <- v:
		return true
	}
}

type tryPutOpt struct {
	// noPanic makes a nil channel return false instead of panicking. Defaults to false, which panics on a nil channel.
	noPanic bool
}

// TryPutOption is an option for TryPut.
type TryPutOption func(tryPutOpt) tryPutOpt

// WithTPNoPanic sets TryPut to return false if the channel is nil. By default, TryPut panics if the channel is nil.
func WithTPNoPanic() TryPutOption {
	return func(o tryPutOpt) tryPutOpt {
		o.noPanic = true
		return o
	}
}

// TryPut sends a value to ch if it is not full. It returns true if the value was sent, false if the channel was full.
// If ch is nil, it panics unless WithTPNoPanic() is used, in which case it returns false. If ch is closed, it panics
// regardless of WithTPNoPanic().
func TryPut[T any](ch chan<- T, v T, options ...TryPutOption) (ok bool) {
	opts := tryPutOpt{}
	for _, opt := range options {
		opts = opt(opts)
	}

	if ch == nil {
		if opts.noPanic {
			return false
		}
		panic("cannot send to a nil channel")
	}
	select {
	case ch <- v:
		return true
	default:
		return false
	}
}

// Fill sends values from seq to ch until the context is done or the sequence is exhausted. If the context is done,
// Fill returns the value it pulled from seq but could not deliver and done == false. That value is no
// longer in seq, so a caller that cares about it must handle it. On success it returns the zero value of T and
// done == true.
func Fill[T any](ctx context.Context, ch chan<- T, seq iter.Seq[T]) (undelivered T, done bool) {
	if ch == nil {
		panic("cannot send to a nil channel")
	}
	for v := range seq {
		if ctx.Err() != nil {
			return v, false
		}
		select {
		case <-ctx.Done():
			return v, false
		case ch <- v:
		}
	}
	return undelivered, true
}

// Iter returns a sequence that yields values from ch until the context is done or ch is closed. If ch is nil,
// it panics.
// Check the context for cancellation if you want to know if the iteration was stopped due to context cancellation.
func Iter[T any](ctx context.Context, ch <-chan T) iter.Seq[T] {
	if ch == nil {
		panic("cannot receive from a nil channel")
	}
	return func(yield func(T) bool) {
		for {
			select {
			case <-ctx.Done():
				return
			case v, ok := <-ch:
				if !ok {
					return
				}
				if !yield(v) {
					return
				}
			}
		}
	}
}

type collectOptions struct {
	limit int
}

// CollectOption is an option for Collect.
type CollectOption func(collectOptions) collectOptions

// WithLimit sets a limit on the number of values to collect from the channel. If the limit is less than 1,
// it panics.
func WithLimit(limit int) CollectOption {
	return func(o collectOptions) collectOptions {
		if limit < 1 {
			panic("WithLimit: limit must be >= 1")
		}
		o.limit = limit
		return o
	}
}

// Collect collects all values from ch until it is closed or the context is done. It returns a slice of the collected
// values and done == true if the channel was closed. If done == false either the collection limit was reached
// via WithLimit() or the context was done, in which case it returns the values collected so far.
// Be careful, collecting without a limit or a time limited context can lead to unbounded memory
// usage and potentially deadlock if ch is never closed. If ch is nil, it panics.
func Collect[T any](ctx context.Context, ch <-chan T, options ...CollectOption) (v []T, done bool) {
	if ch == nil {
		panic("cannot receive from a nil channel")
	}
	opts := collectOptions{}
	for _, opt := range options {
		opts = opt(opts)
	}

	var result []T
	for {
		select {
		case <-ctx.Done():
			return result, false
		case v, ok := <-ch:
			if !ok {
				return result, true
			}
			result = append(result, v)
		}
		if opts.limit > 0 && len(result) >= opts.limit {
			return result, false
		}
	}
}

// Merge merges the output of multiple channel outputs into a single channel. The returned channel is closed when
// all input channels are closed. The returned channel must be read until it is closed: if the reader stops
// early, the merging goroutine blocks forever and the input channels are no longer drained. Use MergeContext
// if the reader may stop early, such as when it reads with Iter(ctx, ...).
func Merge[T any](chs ...<-chan T) <-chan T {
	return MergeContext(context.Background(), chs...)
}

// MergeContext is Merge, but it also stops when ctx is done. Once ctx is done, the returned channel is closed
// without waiting for the input channels to close, a value already taken from an input but not yet delivered
// is dropped, and the input channels are no longer drained, so producers must not rely on Merge to unblock them.
func MergeContext[T any](ctx context.Context, chs ...<-chan T) <-chan T {
	if len(chs) == 0 {
		panic("Merge: no channels provided")
	}
	if len(chs) > 65533 {
		panic("Merge: too many channels provided, maximum is 65533")
	}
	for _, ch := range chs {
		if ch == nil {
			panic("Merge: input channel is nil")
		}
	}

	// A channel passed more than once is registered once, so its values are yielded once. AddRecvAll rejects a
	// repeat within a batch, so the collapse happens here explicitly rather than by discarding an error.
	unique := make([]<-chan T, 0, len(chs))
	seen := make(map[<-chan T]bool, len(chs))
	for _, ch := range chs {
		if seen[ch] {
			continue
		}
		seen[ch] = true
		unique = append(unique, ch)
	}

	out := make(chan T, 1)
	s, err := dynamic.New[T](dynamic.WithPreallocate(len(unique)))
	if err != nil {
		panic(err)
	}
	// The Action gets the ctx passed to s.All(), so a send blocked on a reader that went away ends with ctx.
	send := func(ctx context.Context, v T) {
		select {
		case out <- v:
		case <-ctx.Done():
		}
	}
	// One snapshot copy for the whole batch. Registering with AddRecv in a loop is O(len(unique)^2).
	if err := s.AddRecvAll(send, unique...); err != nil {
		panic(fmt.Sprintf("Merge: %s", err))
	}
	// WithoutCancel: Submit declines a job whose ctx is already done, which would leave out open forever.
	_ = worker.Default().Submit(
		context.WithoutCancel(ctx),
		func() {
			defer close(out)
			for range s.All(ctx) {
				if s.Len() == 0 {
					return
				}
			}
		},
	)
	return out
}

// Tee copies values from ch to all output channels. It closes the output channels when ch is closed. Context
// cancellation has no effect on the operation of Tee. A blocked reader will stall the operation of Tee,
// so this is not a good choice for broadcasting to multiple readers, instead use gostdlib/concurrency/broadcast.
// If any channel is nil, Tee panics. If the same output channel is provided multiple times,
// Tee will panic when it tries to close the channel multiple times.
func Tee[T any](ch <-chan T, out ...chan<- T) {
	ctx := context.Background()
	if ch == nil {
		panic("Tee: input channel is nil")
	}
	if len(out) == 0 {
		panic("Tee: no output channels provided")
	}
	for _, o := range out {
		if o == nil {
			panic("Tee: output channel is nil")
		}
	}

	_ = worker.Default().Submit(
		ctx,
		func() {
			for v := range ch {
				for _, o := range out {
					o <- v
				}
			}
			for _, o := range out {
				close(o)
			}
		},
	)
}
