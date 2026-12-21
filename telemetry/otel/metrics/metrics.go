// Package metrics sets up the OpenTelemetry metrics provider and Prometheus exporter. It also provides a
// Fiber middleware to expose the Prometheus metrics endpoint. The default port is 2223.
// The package also provides a default meter provider that can be used to create meters.
package metrics

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gostdlib/base/internal/meterstate"
	"github.com/gostdlib/base/telemetry/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
)

const defaultPort uint16 = 2223

// defaultProvider is atomic because Set() can run (from tests or before init.Service()) while other
// goroutines read Default().
var defaultProvider atomic.Pointer[provider]

// provider boxes a metric.MeterProvider so providers with differing concrete types can be stored in the
// same atomic.Pointer.
type provider struct {
	p metric.MeterProvider
}

// Default returns the default meter provider: the one passed to Set(), or, if nothing has been Set (or after
// Set(nil)), the OpenTelemetry global provider from otel.GetMeterProvider(). If you want to disable metrics, call
// Set() with a noop.NewMeterProvider() ("go.opentelemetry.io/otel/metric/noop").
//
// Before any provider is installed (usually by init.Service()), the OTel global is a placeholder. Meters,
// instruments and callbacks created from it, such as those of package-level pools built at var-init, attach to the
// FIRST provider installed as the OTel global and report through it from then on. Measurements made before that
// installation are dropped, not replayed. Installing a different provider later does not retarget them; they stay
// with the first one. Close() does not reset the OTel global.
func Default() metric.MeterProvider {
	if p := loadDefault(); p != nil {
		return p
	}
	return otel.GetMeterProvider()
}

// loadDefault returns the provider stored by Set(), which is nil until Set() first runs with a provider and after
// Set(nil).
func loadDefault() metric.MeterProvider {
	b := defaultProvider.Load()
	if b == nil {
		return nil
	}
	return b.p
}

// Set sets the default meter provider and installs it as the OpenTelemetry global with otel.SetMeterProvider(). This
// is only used if trying to use a custom meter provider before calling init.Service(). You can use
// noop.NewMeterProvider() ("go.opentelemetry.io/otel/metric/noop") to disable metrics.
//
// Instruments created from Default() before the first Set() attach to the first provider Set (see Default()); a
// later Set() does not retarget them.
//
// Set(nil) clears the default and installs a noop provider as the OTel global (nil is never passed to OTel), so
// Default() afterwards returns a noop provider. Passing the OTel global placeholder (what Default() returns before
// anything is installed, e.g. a value saved to restore later) clears the default and puts the placeholder back as the
// OTel global, which keeps forwarding to the first installed provider if there was one.
func Set(p metric.MeterProvider) {
	switch {
	case p == nil:
		defaultProvider.Store(nil)
		install(noop.NewMeterProvider())
	case meterstate.Placeholder(p):
		defaultProvider.Store(nil)
		// Setting the placeholder while it is still the global is a no-op that OTel logs as an error.
		if !meterstate.Placeholder(otel.GetMeterProvider()) {
			install(p)
		}
	default:
		defaultProvider.Store(&provider{p: p})
		install(p)
	}
}

// install makes p the OTel global meter provider and records that a provider has been installed. p must not be nil.
func install(p metric.MeterProvider) {
	otel.SetMeterProvider(p)
	meterstate.MarkInstalled()
}

// MeterName returns the import path of the package containing the function calling MeterName().
// If this can't be determined "unknown" will be returned. This is used to create meters with a name
// that is unique to the package. Level is the number of stack frames to go back. If you are calling
// this function from a function that is not the direct caller of the meter, you will need to adjust
// the level. For example, if you are calling this function from a function that is called by the
// function that creates the meter, you will need to set level to 2. Generally this is set to 1.
//
// The returned name will be:
//
// [package path]/[package name]
//
// For example:
// "github.com/user/project/pkgName"
func MeterName(stackFrame int) string {
	pc, _, _, ok := runtime.Caller(stackFrame)
	if !ok {
		return "unknown"
	}

	// Get the details of the caller function
	fn := runtime.FuncForPC(pc)
	if fn == nil {
		return "unknown"
	}

	// Extract the package path from the fully qualified function name
	fullName := fn.Name() // e.g., "github.com/user/project/pkg.subpkg.(*MyStruct).MyMethod"
	lastSlash := strings.LastIndex(fullName, "/")

	// This only happens when I'm running in the playground where we don't really have a path.
	if lastSlash == -1 {
		sp := strings.Split(fullName, ".")
		if len(sp) > 1 {
			return sp[0]
		}
		return fullName
	}

	// Extract the part before the function name, up to the package path
	return fullName[:strings.Index(fullName[lastSlash:], ".")+lastSlash]
}

var mu sync.Mutex
var called bool

// Init initializes the metric provider. This is usually called by init.Service().
// If the default provider is already set, this function will return nil. This will automatically
// provide the runtime and host instrumentation from the contrib set of package. The default
// provider at this time is a Prometheus exporter. Metrics are only enabled if running
// in a K8 environment. If called more than once, this will panic.
func Init(meta *resource.Resource, port uint16) error {
	mu.Lock()
	defer mu.Unlock()

	if called {
		panic("metrics.Init() can only be called once")
	}

	return initer(meta, port, defaultRegistry())
}

var app atomic.Pointer[fiber.App]

// Close closes the metric provider passed to Set() (if it is an SDK provider) and the http server. It does not shut
// down a provider that was only installed directly with otel.SetMeterProvider(), and it does not reset the OTel global.
func Close() {
	p := loadDefault()

	wg := sync.WaitGroup{}

	if p != nil {
		if v, ok := p.(*sdkmetric.MeterProvider); ok {
			wg.Add(1)
			go func() {
				defer wg.Done()
				v.Shutdown(context.Background())
			}()
		}
	}

	a := app.Load()
	if a != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.Shutdown()
			app.CompareAndSwap(a, nil)
		}()
	}

	wg.Wait()
}

// serveMetrics creates a new http server that serves Prometheus metrics
// at 0:<port>/metrics from g. This a blocking function.
func serveMetrics(port uint16, g prometheus.Gatherer) error {
	if port == 0 {
		port = defaultPort
	}

	a := newApp(g)
	if !app.CompareAndSwap(nil, a) {
		if !testing.Testing() {
			panic("metrics http server already started")
		}
	}

	addr := fmt.Sprintf(":%d", port)
	log.Default().Info(fmt.Sprintf("serving metrics at %s/metrics", addr))
	return a.Listen(addr, listenConfig)
}

// listenConfig is the Fiber listen configuration. Fiber v3 moved the startup banner switch here from fiber.Config.
var listenConfig = fiber.ListenConfig{DisableStartupMessage: true}

// newApp returns a Fiber app that serves the metrics in g on GET /metrics.
func newApp(g prometheus.Gatherer) *fiber.App {
	config := fiber.Config{
		// Concurrency limits open connections (not requests) in fasthttp. A small value lets a few idle
		// connections lock out scrapers with 503s. In-flight scrapes are limited by MaxRequestsInFlight below.
		Concurrency:  1024,
		IdleTimeout:  90 * time.Second,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 20 * time.Second,
	}

	a := fiber.New(config)
	a.Get(
		"/metrics",
		adaptor.HTTPHandler(
			promhttp.HandlerFor(
				g,
				promhttp.HandlerOpts{
					MaxRequestsInFlight: 10,
				},
			),
		),
	)
	return a
}
