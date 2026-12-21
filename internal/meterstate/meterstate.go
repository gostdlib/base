// Package meterstate tracks whether a meter provider has been installed as the OpenTelemetry global. It exists so
// packages beneath telemetry/otel/metrics (and those it cannot import without a cycle) can ask that question.
//
// Until otel.SetMeterProvider is first called, the OTel global is a placeholder: instruments created from it drop
// measurements and, on that first call, start forwarding to the installed provider. An UpDownCounter whose +1 is
// dropped before installation and whose -1 is forwarded after it reports a negative value. Code that records +1/-1
// pairs wraps its instruments in a Group: while the instruments are held by the placeholder, the Group keeps each
// counter's net value in a shadow count, and when a provider is installed it emits that value once (a catch-up) and
// sends every later measurement straight to the instruments. A -1 whose +1 went to the shadow is then correct, because
// the catch-up transferred the +1. A pending Group retains its counters for the catch-up, so code that creates
// counters for short-lived owners releases each one once its owner is done with it.
//
// This package uses the standard library context and sync packages because it sits beneath the gostdlib ones.
package meterstate

import (
	"context"
	"reflect"
	"sync"
	"sync/atomic"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
)

// placeholder is the OTel global meter provider as it was when this package initialized. It is nil when that value
// could not be compared safely, in which case only MarkInstalled reports installation.
var placeholder metric.MeterProvider

// installed is set by MarkInstalled, or at init when the OTel global was already replaced before this package ran.
var installed atomic.Bool

func init() {
	p := otel.GetMeterProvider()
	if p == nil || !reflect.TypeOf(p).Comparable() {
		installed.Store(true)
		return
	}
	placeholder = p
}

// MarkInstalled records that a provider has been installed as the OTel global and moves every pending Group to live.
// telemetry/otel/metrics calls it after every otel.SetMeterProvider call it makes.
func MarkInstalled() {
	installed.Store(true)
	fireHooks()
}

// Installed reports whether a provider has been installed as the OTel global, either through
// telemetry/otel/metrics or by a direct otel.SetMeterProvider call. Once true it stays true.
func Installed() bool {
	if installed.Load() {
		return true
	}
	if placeholder == nil || Placeholder(otel.GetMeterProvider()) {
		return false
	}
	// Latch: delegation happens once, so the placeholder keeps forwarding even if it is later set back as the global.
	// The first caller to see a direct otel.SetMeterProvider moves the pending Groups to live.
	if installed.CompareAndSwap(false, true) {
		fireHooks()
	}
	return true
}

// Placeholder reports whether mp is the OTel global placeholder provider.
func Placeholder(mp metric.MeterProvider) bool {
	if placeholder == nil || mp == nil {
		return false
	}
	// placeholder's dynamic type is comparable (checked in init), so this comparison cannot panic: values of a
	// different dynamic type are simply unequal.
	return mp == placeholder
}

// Pending reports whether instruments created from mp now would be held by the OTel placeholder, dropping
// measurements until a provider is installed.
func Pending(mp metric.MeterProvider) bool {
	return Placeholder(mp) && !Installed()
}

// hooks holds the goLive functions of pending Groups, keyed by registration id. A Group removes its hook once it is
// live or closed, so the registry does not retain it.
var hooks = struct {
	mu   sync.Mutex
	next uint64
	m    map[uint64]func()
}{m: map[uint64]func(){}}

// addHook registers f to run when a provider is installed and returns its id for removeHook.
func addHook(f func()) uint64 {
	hooks.mu.Lock()
	defer hooks.mu.Unlock()
	hooks.next++
	hooks.m[hooks.next] = f
	return hooks.next
}

// removeHook removes the hook registered as id. Removing an id that is not registered does nothing.
func removeHook(id uint64) {
	hooks.mu.Lock()
	defer hooks.mu.Unlock()
	delete(hooks.m, id)
}

// fireHooks runs and removes every registered hook. Hooks run outside the registry lock so they may call removeHook.
func fireHooks() {
	hooks.mu.Lock()
	fs := make([]func(), 0, len(hooks.m))
	for id, f := range hooks.m {
		fs = append(fs, f)
		delete(hooks.m, id)
	}
	hooks.mu.Unlock()

	for _, f := range fs {
		f()
	}
}

// HookCount returns the number of pending Groups waiting for a provider to be installed. It is for tests.
func HookCount() int {
	hooks.mu.Lock()
	defer hooks.mu.Unlock()
	return len(hooks.m)
}

// Instrument is the Add method shared by metric.Int64Counter and metric.Int64UpDownCounter.
type Instrument interface {
	Add(ctx context.Context, incr int64, options ...metric.AddOption)
}

// Group defers the measurements of instruments created from one meter provider while that provider is the pending
// OTel placeholder. A Group built from any other provider is live from the start and adds nothing to the hot path
// beyond a check of an immutable field.
type Group struct {
	// pending is set at construction and never changes. When false, Counter.Add goes straight to the instrument.
	pending bool
	// live is set once, by goLive, after the catch-up Adds. Read without the lock on the fast path.
	live atomic.Bool

	// mu is held exclusively by goLive and Counter.Release and shared by Counter.Add while it updates a shadow count,
	// so no shadow count changes during the catch-up or a release and none is updated after the catch-up.
	mu sync.RWMutex
	// counters are the Counters whose shadow counts goLive emits. A released Counter leaves once its shadow is zero.
	// Protected by mu. Nil once live.
	counters map[*Counter]struct{}
	// hook is the registry id of goLive, 0 when not registered. Protected by mu.
	hook uint64
}

// NewGroup returns a Group for instruments created from mp. If mp is the pending OTel placeholder, the Group shadows
// measurements until a provider is installed.
func NewGroup(mp metric.MeterProvider) *Group {
	g := &Group{pending: Pending(mp)}
	if !g.pending {
		return g
	}
	g.mu.Lock()
	g.hook = addHook(g.goLive)
	g.mu.Unlock()
	// A provider installed between Pending and addHook fired the hooks before ours was added.
	if Installed() {
		g.goLive()
	}
	return g
}

// Counter wraps inst, whose measurements always carry options, in a Counter that belongs to g. While g is pending it
// retains the Counter for the catch-up until the Counter is released.
func (g *Group) Counter(inst Instrument, options ...metric.AddOption) *Counter {
	c := &Counter{group: g, inst: inst, options: options}
	if !g.pending {
		return c
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.live.Load() {
		if g.counters == nil {
			g.counters = make(map[*Counter]struct{})
		}
		g.counters[c] = struct{}{}
	}
	return c
}

// Retained returns the number of Counters g keeps for its catch-up. It is for tests.
func (g *Group) Retained() int {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return len(g.counters)
}

// Live reports whether measurements on g's counters now go straight to the instruments.
func (g *Group) Live() bool {
	return !g.pending || g.live.Load()
}

// Close removes g's hook from the registry so a Group whose owner is closed before a provider is installed is not
// retained. Counters keep working: a later Add still reaches the instruments once a provider is installed.
func (g *Group) Close() {
	if !g.pending {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.hook != 0 {
		removeHook(g.hook)
		g.hook = 0
	}
}

// goLive emits each counter's shadow count once and switches g to live. It runs at most once to completion: from the
// install hook, or lazily from Counter.Add when a provider was installed without MarkInstalled.
func (g *Group) goLive() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.live.Load() {
		return
	}
	for c := range g.counters {
		// The catch-up has no single job context; it describes the state accumulated before installation.
		if v := c.shadow.Swap(0); v != 0 {
			c.inst.Add(context.Background(), v, c.options...)
		}
	}
	g.counters = nil
	g.live.Store(true)
	if g.hook != 0 {
		removeHook(g.hook)
		g.hook = 0
	}
}

// Counter is an instrument whose measurements are shadowed while its Group is pending.
type Counter struct {
	group   *Group
	inst    Instrument
	options []metric.AddOption
	// shadow is the net of the measurements made while the Group was not live.
	shadow atomic.Int64
}

// Add records incr. Before the Group is live it is added to the shadow count; after, it goes to the instrument with
// ctx and the Counter's options.
func (c *Counter) Add(ctx context.Context, incr int64) {
	g := c.group
	if !g.pending || g.live.Load() {
		c.inst.Add(ctx, incr, c.options...)
		return
	}
	if Installed() { // Covers a direct otel.SetMeterProvider, which never calls MarkInstalled.
		g.goLive()
		c.inst.Add(ctx, incr, c.options...)
		return
	}
	g.mu.RLock()
	if g.live.Load() {
		g.mu.RUnlock()
		c.inst.Add(ctx, incr, c.options...)
		return
	}
	c.shadow.Add(incr)
	g.mu.RUnlock()
}

// Release reports that c will not be used again, so its Group stops retaining it for the catch-up. A Counter whose
// shadow count is not zero is kept until the catch-up emits it, so no net value is lost. Releasing a Counter more than
// once, or one whose Group is live, does nothing.
func (c *Counter) Release() {
	g := c.group
	if !g.pending {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if c.shadow.Load() == 0 {
		delete(g.counters, c)
	}
}

// Shadow returns the count not yet emitted. It is for tests.
func (c *Counter) Shadow() int64 {
	return c.shadow.Load()
}
