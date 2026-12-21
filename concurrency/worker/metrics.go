package worker

import (
	"github.com/gostdlib/base/internal/meterstate"
	"go.opentelemetry.io/otel/metric"
)

type poolMetrics struct {
	meter metric.Meter
	// group shadows the counters below while the meter came from the pending OTel placeholder, and emits their net
	// values once a provider is installed. For a meter from any other provider the counters write straight through.
	group *meterstate.Group
	// StaticExists is the number of goroutines that always exist. This can go to 0
	// if the pool is closed.
	StaticExists *meterstate.Counter
	// StaticRunning counts this pool's jobs currently executing on static workers.
	StaticRunning *meterstate.Counter
	// DynamicExist is the number of dynamic goroutines that exist.
	DynamicExists *meterstate.Counter
	// DynamicRunning counts this pool's jobs currently executing on dynamic workers.
	DynamicRunning *meterstate.Counter
	// DynamicTotal is the total number of dynamic goroutines that have been created. Spawns made before a provider is
	// installed are caught up with the others.
	DynamicTotal *meterstate.Counter
}

// newPoolMetrics creates the pool instruments from mp's meter named name.
func newPoolMetrics(mp metric.MeterProvider, name string) *poolMetrics {
	// The group is created first: if a provider is installed while the instruments are being created, the group is
	// pending and goes live at once, which is still exact.
	g := meterstate.NewGroup(mp)
	m := mp.Meter(name)
	se, err := m.Int64UpDownCounter("static_exists", metric.WithDescription("The number of static goroutines that always exist."))
	if err != nil {
		panic(err)
	}
	sr, err := m.Int64UpDownCounter("static_running", metric.WithDescription("Jobs submitted to this pool currently executing on static workers."))
	if err != nil {
		panic(err)
	}
	de, err := m.Int64UpDownCounter("dynamic_exists", metric.WithDescription("The number of dynamic goroutines that exist."))
	if err != nil {
		panic(err)
	}
	dr, err := m.Int64UpDownCounter("dynamic_running", metric.WithDescription("Jobs submitted to this pool currently executing on dynamic workers."))
	if err != nil {
		panic(err)
	}
	dt, err := m.Int64Counter("dynamic_total", metric.WithDescription("The total number of dynamic goroutines that have been created."))
	if err != nil {
		panic(err)
	}
	pm := newPoolCounters(g, se, sr, de, dr, dt)
	pm.meter = m
	return pm
}

// newPoolCounters wraps the static exists/running, dynamic exists/running and dynamic total instruments in Counters
// that belong to g.
func newPoolCounters(g *meterstate.Group, se, sr, de, dr, dt meterstate.Instrument) *poolMetrics {
	return &poolMetrics{
		group:          g,
		StaticExists:   g.Counter(se),
		StaticRunning:  g.Counter(sr),
		DynamicExists:  g.Counter(de),
		DynamicRunning: g.Counter(dr),
		DynamicTotal:   g.Counter(dt),
	}
}
