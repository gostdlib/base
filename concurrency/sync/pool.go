package sync

import (
	"context"
	"fmt"
	"reflect"
	"runtime"
	"sync"

	internalCtx "github.com/gostdlib/base/internal/context"
	"github.com/gostdlib/base/telemetry/log"
	"github.com/gostdlib/base/telemetry/otel/metrics"
	"go.opentelemetry.io/otel/metric"
)

// Resetter is an interface that can be implemented by a type to allow its values to be reset.
// You can do validations that your resetter is doing what you want in tests using the ./reset package.
type Resetter interface {
	Reset()
}

// Pool is an advanced generics based sync.Pool. The generics make for less verbose code and prevent accidental assignments
// of the wrong type which can cause a panic. This is NOT a drop in replacement for sync.Pool as we need to provide methods
// a context object. A Pool must be created with NewPool(): the zero value has no way to make a value, so its Get panics.
//
// In addition it can provide:
//
// - provides OTEL tracing for the pool.
// - provides OTEL metrics for the pool.
// - If the type T implements the Resetter interface, the Reset() method will be called on the value before it is returned to the pool.
//
// If you have a type implementing Resetter, use the ./reset package to validate your reset in tests.
type Pool[T any] struct {
	p sync.Pool

	// buffer is nil unless WithBuffer() was used.
	buffer *buffer[T]
	// n makes a new value. It is called by Get when neither the buffer nor p has one.
	n func() T

	// reset is resetValueFor[T](): nil when T has no Reset() method. NewOwnedPool replaces it to reset in place.
	reset func(v T) T

	getCalls, putCalls, newAllocated, bufferAllocated metric.Int64Counter

	_ sync.Mutex // Unused on purpose, for CopyLocks error
}

type opts struct {
	meterOpts   []metric.MeterOption
	prefixLevel int

	// bufferSize is the total number of values the buffer holds, see WithBuffer(). <= 0, the default, means there is no
	// buffer and the pool only uses the sync.Pool.
	bufferSize int
}

// Option is an option for constructors in this package.
type Option func(opts) (opts, error)

// WithBuffer sets the buffer for the pool. This is storage for up to size values that, unlike the values in the
// underlying sync.Pool, are never taken away by the garbage collector. If not set or size is <= 0, the pool will only
// use the sync.Pool.
//
// The buffer is split up per P (see runtime.GOMAXPROCS), like the sync.Pool is, so using it does not make the Ps
// contend with each other. A Get looks in the part of the buffer belonging to the P it runs on, then in the sync.Pool,
// then in the rest of the buffer, and only then creates a new value. A Put always attempts to put the value in the
// buffer before putting it in the sync.Pool. Size the buffer to at least the number of Ps: below that the Ps share
// parts of the buffer.
//
// How the buffer is split is decided from the number of Ps when NewPool() is called and is not changed afterwards. The
// pool keeps working if runtime.GOMAXPROCS is changed after that, but the buffer is then split for the wrong number of
// Ps, which makes it slower. If you change GOMAXPROCS yourself, do it before creating pools.
func WithBuffer(size int) Option {
	return func(o opts) (opts, error) {
		o.bufferSize = size
		return o, nil
	}
}

// WithMeterOptions sets the options for a meter.
func WithMeterOptions(meterOpts ...metric.MeterOption) Option {
	return func(o opts) (opts, error) {
		o.meterOpts = meterOpts
		return o, nil
	}
}

// WithMeterPrefixLevel sets the prefix for a meter. This is "[package path]/[package name]" of the caller
// of NewPool. However, occasionally you may want this to be a level higher in the call stack. 0
// will be the same as the default(the caller of NewPool), 1 would be the caller of the function that
// called NewPool, etc.
func WithMeterPrefixLevel(l int) Option {
	return func(o opts) (opts, error) {
		o.prefixLevel = l
		return o, nil
	}
}

// NewPool creates a new Pool for use. A "name" is used to create a new meter with the name:
//
//	"[package path]/[package name]:sync.Pool([type stored])/[name]".
//
// If you are providing a type that implementing Resetter, use the ./reset package to validate your reset in tests.
func NewPool[T any](ctx context.Context, name string, n func() T, options ...Option) *Pool[T] {
	var t T

	opts := opts{}
	var err error
	for _, o := range options {
		opts, err = o(opts)
		if err != nil {
			log.Default().Error(fmt.Sprintf("sync.NewPool(): bad option: %s", err))
		}
	}

	var b *buffer[T]
	if opts.bufferSize > 0 {
		b = newBuffer[T](opts.bufferSize, runtime.GOMAXPROCS(0))
	}

	mn := fmt.Sprintf("%s:sync.Pool(%T)/%s", metrics.MeterName(2+opts.prefixLevel), t, name)
	mp := internalCtx.MeterProvider(ctx)
	m := mp.Meter(mn, opts.meterOpts...)
	gc, err := m.Int64Counter("get_calls", metric.WithDescription("Number of times .Get() was called"))
	if err != nil {
		log.Default().Error(fmt.Sprintf("sync.NewPool(%s): %s", name, err))
	}
	pc, err := m.Int64Counter("put_calls", metric.WithDescription("Number of times .Put() was called"))
	if err != nil {
		log.Default().Error(fmt.Sprintf("sync.NewPool(%s): %s", name, err))
	}
	na, err := m.Int64Counter("new_allocated", metric.WithDescription("Number of times .New() was called"))
	if err != nil {
		log.Default().Error(fmt.Sprintf("sync.NewPool(%s): %s", name, err))
	}
	ba, err := m.Int64Counter("buffer_allocated", metric.WithDescription("Number of times a value was allocated from the buffer"))
	if err != nil {
		log.Default().Error(fmt.Sprintf("sync.NewPool(%s): %s", name, err))
	}

	// p.p.New is left unset on purpose: a Get on an empty sync.Pool then returns nil, which lets Pool.Get look in the
	// rest of the buffer before it creates a value.
	return &Pool[T]{
		buffer:          b,
		n:               n,
		reset:           resetValueFor[T](),
		getCalls:        gc,
		putCalls:        pc,
		newAllocated:    na,
		bufferAllocated: ba,
	}
}

// resetValueFor returns the function that Pool.Put uses to reset a T, or nil when T has no Reset() method. It is
// decided once, when the pool is made, and probes zero values only, so it never calls the pool's New function. The
// function takes the value and returns it, rather than taking a *T: a pointer to Put's argument would move that argument
// to the heap on every Put, for every T, even one that is never reset.
func resetValueFor[T any]() func(v T) T {
	// An interface T can hold values that do and do not implement Resetter, so it is checked per value. Converting an
	// interface value to any does not allocate.
	if reflect.TypeFor[T]().Kind() == reflect.Interface {
		return func(v T) T {
			if r, ok := any(v).(Resetter); ok {
				r.Reset()
			}
			return v
		}
	}
	var zero T
	// T itself implements Resetter: a pointer-shaped type such as *X, which converts to an interface without
	// allocating, or a value type with a value receiver Reset(). This must be checked before *T below: for a value
	// receiver *T implements Resetter too, and taking &v always allocates, where converting a pointer-shaped value such
	// as a struct holding one pointer does not.
	if _, ok := any(zero).(Resetter); ok {
		return func(v T) T {
			any(v).(Resetter).Reset()
			return v
		}
	}
	// Only *T implements Resetter: a value type with a pointer receiver Reset(). Reset() needs the address of v, which
	// moves v to the heap: 1 allocation per Put.
	if _, ok := any(&zero).(Resetter); ok {
		return func(v T) T {
			any(&v).(Resetter).Reset()
			return v
		}
	}
	return nil
}

// Get returns a value from the pool or creates a new one if the pool is empty.
func (p *Pool[T]) Get(ctx context.Context) T {
	if p.getCalls != nil {
		p.getCalls.Add(ctx, 1)
	}

	if p.buffer != nil {
		if v, ok := p.buffer.get(); ok {
			return p.buffered(ctx, v)
		}
	}

	if v := p.p.Get(); v != nil {
		return v.(T)
	}

	// We are about to create a value, so it is now worth looking in the parts of the buffer used by the other Ps.
	if p.buffer != nil {
		if v, ok := p.buffer.steal(); ok {
			return p.buffered(ctx, v)
		}
	}

	if p.n == nil {
		panic("sync.Pool: Get called on a Pool that was not created with NewPool()")
	}
	if p.newAllocated != nil {
		p.newAllocated.Add(ctx, 1)
	}
	return p.n()
}

// buffered records that v came out of the buffer and returns v.
func (p *Pool[T]) buffered(ctx context.Context, v T) T {
	if p.bufferAllocated != nil {
		p.bufferAllocated.Add(ctx, 1)
	}
	return v
}

// Put puts a value back into the pool.
func (p *Pool[T]) Put(ctx context.Context, v T) {
	if p.putCalls != nil {
		p.putCalls.Add(ctx, 1)
	}

	if p.reset != nil {
		v = p.reset(v)
	}

	if p.buffer != nil && p.buffer.put(v) {
		return
	}
	p.p.Put(v)
}

// Cleanup is a wrapper around a pointer to a value can be used with a Pool
// in order to automatically call Pool.Put() on the value.
// It is important to always pass the Cleanup and not the underlying Value. This is because
// the Cleanup is being tracked for going out of scope, not the underlying value.
// Otherwise when Cleanup goes out of scope, the underlying value will return to the Pool
// while is is still in use. Aka, that is bad.
type Cleanup[T any] struct {
	v *T
}

// V returns the value.
func (x Cleanup[T]) V() *T {
	return x.v
}

// NewCleanup creates a new Cleanup where *T will be put in *sync.Pool when Cleanup goes out of scope.
// This is not as efficient as using Pool.Put(), however if the value needs to span multiple functions, this
// is much safer. Read the usage on Cleanup for more information on safe usage.
// Note that due to the slight signature differences of Pool storing non-pointer values and
// Cleanup only allowing pointer values, a NewCleanup call looks like: NewCleanup[int](ctx, &pool)
func NewCleanup[T any](ctx context.Context, pool *Pool[*T]) *Cleanup[T] {
	// Design note: I really wanted to put Cleanup() as a method on Pool, but
	// that would require changing sync.Pool to use *T instead of T. This would diverge
	// from the stdlib, and I don't want to do that. So this can't be a method on Pool.

	x := &Cleanup[T]{v: pool.Get(ctx)}

	runtime.AddCleanup(
		x,
		func(y *T) {
			pool.Put(ctx, y)
		},
		x.v,
	)
	return x
}
