/*
Package span provides access to OpenTelemetry Span objects for the purpose of logging events.

OTEL spans are not well defined for scope. So the standard for us will generally be function wide spans.
This means we will create a child span for each function call. This will allow us to track at minimum the timing
of each function call.

Generally you should use this package where you would use the log package to record events or information not
related to security. Security information such as AAA should use the audit package (or be automatically configured
at the RPC service) and errors are automatically logged by the errors package.

In addition, this package is tied with the errors and log packages. An errors.Error will automatically be recorded
for the span with no additional work. The log package will write any usage errors from ths package, as to not
stall or require error checking in the main code.

This code is taken and expand from github.com/gostdlib/internal/trace .

If TracingEndpoint is set, configure the collector transport with init.WithTraceExporterFactory, or supply a custom
provider. The factory receives the endpoint in every environment. Initialization fails if no exporter is configured.

If TracingEndpoint is not set and if it is not a production environment, the stdout exporter will be used to
send to stderr. Tracing can be disabled entirely with init.WithDisableTrace().

The default production sampler is a filter based sampler that can be updated to capture certain traces based
on metadata. It has a secondary sampler that is set by init.WithTraceSampleRate(), which defaults to 0.01 or 1%.

The default trace provider can be replaced by using init.WithTraceProvider() or calling Set() before
init.Service() is called. The new trace provider can have a different sampler or other settings.

Whichever provider is used is registered as the OTEL global tracer provider along with the W3C TraceContext
propagator, so instrumentation that uses the globals sends to it.
*/
package trace

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gostdlib/base/env/detect"
	"github.com/gostdlib/base/internal/envvar"
	"github.com/gostdlib/base/telemetry/log"
	"github.com/gostdlib/base/telemetry/otel/trace/sampler"
	"github.com/gostdlib/base/values/isset"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/stdout/stdouttrace"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdkTrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// tracerKeyType is the key type for the tracer in the context.
type tracerKeyType int

var TracerKey = tracerKeyType(0)
var TracerNameKey = tracerKeyType(1)

var defaultTP atomic.Pointer[sdkTrace.TracerProvider]
var once sync.Once
var initErr error

// ExporterFactory creates an exporter for TracingEndpoint. On success the provider owns it and shuts it down.
type ExporterFactory func(context.Context, string) (sdkTrace.SpanExporter, error)

// defaultSampleRate is the sample rate used by the default production sampler when none is set.
const defaultSampleRate = 0.01

// Default returns the default trace provider. Normally not required by an end user.
// TraceProviders are not normally used, instead spans are done via the .../otel/trace/span package
// and taken from a context. If your program does not receive a span from inbound instrumentation,
// you may use this to supply an initial span to a context.
//
// Example:
//
//	tp := trace.Default()
//	tracer := otel.Tracer("example-tracer")
//	var sp trace.Span
//	ctx, sp := tracer.Start(ctx, opts.name, opts.startOptions...)
func Default() *sdkTrace.TracerProvider {
	return defaultTP.Load()
}

// Set will set the default trace provider. This can be used to override the
// TraceProvider before init.Service() is called. Init() registers it as the OTEL global
// tracer provider. The other use is for testing.
func Set(tp *sdkTrace.TracerProvider) {
	defaultTP.Store(tp)
}

// Init initializes the trace package. This should be called once at the beginning of the program.
// Normally this is done by init.Service(). Can only be called once. If a provider was set with Set(), it is used
// instead of creating one. The provider is registered as the OTEL global tracer provider with the W3C TraceContext
// propagator. If disable is true, no provider is created or registered. If sampleRate is not set, 0.01 is used.
func Init(disable bool, sampleRate isset.Float64) error {
	return InitWithExporter(disable, sampleRate, nil)
}

// InitWithExporter is like Init but can export spans when TracingEndpoint is set. Both share the same initialization.
func InitWithExporter(disable bool, sampleRate isset.Float64, factory ExporterFactory) error {
	once.Do(func() {
		i := newIniter(os.Getenv(envvar.TracingEndpoint), disable, sampleRate, factory)
		initErr = i.Init()
	})
	return initErr
}

// initer is a helper struct to initialize the trace package.
// It is used to allow for testing.
type initer struct {
	env        detect.RunEnv
	disable    bool
	sampleRate float64
	endpoint   string

	prodProvider     func(context.Context, string, float64) (*sdkTrace.TracerProvider, error)
	localProvider    func(context.Context, io.Writer) (*sdkTrace.TracerProvider, error)
	setTraceProvider func(tp trace.TracerProvider)
	setPropagator    func(p propagation.TextMapPropagator)
}

// newIniter creates a new initer.
func newIniter(endpoint string, disable bool, sampleRate isset.Float64, factory ExporterFactory) initer {
	rate := defaultSampleRate
	if sampleRate.IsSet() {
		rate = sampleRate.V()
	}

	return initer{
		env:        detect.Env(),
		disable:    disable,
		endpoint:   endpoint,
		sampleRate: rate,
		prodProvider: func(ctx context.Context, endpoint string, rate float64) (*sdkTrace.TracerProvider, error) {
			return prodProvider(ctx, endpoint, rate, factory)
		},
		localProvider:    localProvider,
		setTraceProvider: otel.SetTracerProvider,
		setPropagator:    otel.SetTextMapPropagator,
	}
}

// Init initializes the trace package. It uses the provider from Set() if there is one, otherwise it creates one
// for the environment. The provider is then registered as the OTEL global along with the TraceContext propagator.
func (i *initer) Init() error {
	if i.disable {
		return nil
	}

	tp := defaultTP.Load()
	if tp == nil {
		var err error
		tp, err = i.newProvider()
		if err != nil {
			return err
		}
		if tp == nil {
			return nil
		}
		defaultTP.Store(tp)
	}

	i.setTraceProvider(tp)
	// Set global propagator to tracecontext (the default is no-op).
	i.setPropagator(propagation.TraceContext{})
	return nil
}

// newProvider creates the trace provider for the environment. It returns a nil provider and nil error if the
// environment should not trace.
func (i *initer) newProvider() (*sdkTrace.TracerProvider, error) {
	ctx := context.Background()

	if i.endpoint != "" {
		return i.prodProvider(ctx, i.endpoint, i.sampleRate)
	}
	if i.env.Prod() {
		log.Default().Error("prod environment detected, but no TracingEndpoint set, tracing disabled")
		return nil, nil
	}

	tp, err := i.localProvider(ctx, os.Stderr)
	if err != nil {
		return nil, fmt.Errorf("could not create a new stdout trace provider: %w", err)
	}
	return tp, nil
}

func prodProvider(ctx context.Context, endpoint string, sampleRate float64, factory ExporterFactory) (*sdkTrace.TracerProvider, error) {
	if factory == nil {
		return nil, fmt.Errorf("TracingEndpoint is set but no exporter is configured; use init.WithTraceExporterFactory or init.WithTraceProvider")
	}

	res, err := resources(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to create opentelemetry resource: %w", err)
	}

	exp, err := factory(ctx, endpoint)
	if err != nil {
		return nil, fmt.Errorf("create trace exporter: %w", err)
	}
	if exp == nil {
		return nil, fmt.Errorf("trace exporter factory returned a nil exporter")
	}

	s := sampler.DefaultSampler(sampleRate)

	bsp := sdkTrace.NewBatchSpanProcessor(exp, sdkTrace.WithBatchTimeout(5*time.Second))
	tp := sdkTrace.NewTracerProvider(
		sdkTrace.WithSampler(s),
		sdkTrace.WithResource(res),
		sdkTrace.WithSpanProcessor(bsp),
	)

	return tp, nil
}

// localProvider creates a new trace provider that writes to stderr. This always samples.
func localProvider(ctx context.Context, w io.Writer) (*sdkTrace.TracerProvider, error) {
	res, err := resources(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to create opentelemetry resource: %w", err)
	}

	exp, err := stdouttrace.New(
		stdouttrace.WithWriter(w),
		stdouttrace.WithPrettyPrint(),
	)
	if err != nil {
		return nil, err
	}

	bsp := sdkTrace.NewBatchSpanProcessor(exp, sdkTrace.WithBatchTimeout(1*time.Second))
	tp := sdkTrace.NewTracerProvider(
		sdkTrace.WithSampler(sdkTrace.AlwaysSample()),
		sdkTrace.WithResource(res),
		sdkTrace.WithSpanProcessor(bsp),
	)

	return tp, nil
}

// resources creates a new resource with global information.
func resources(ctx context.Context) (*resource.Resource, error) {
	// set global information with resource
	// https://opentelemetry.io/docs/languages/go/resources/
	// resource.WithProcess() is not used because it exports the full command line (process.command_args),
	// which can contain secrets passed as flags, and the process owner.
	return resource.New(
		ctx,
		resource.WithTelemetrySDK(),
		resource.WithOS(),
		resource.WithContainer(),
		resource.WithHost(),
		resource.WithProcessPID(),
		resource.WithProcessExecutableName(),
		resource.WithProcessExecutablePath(),
		resource.WithProcessRuntimeName(),
		resource.WithProcessRuntimeVersion(),
		resource.WithProcessRuntimeDescription(),
	)
}

// Close shuts down the trace provider. This should be called at the end of the program.
// Normally this is done by init.Close().
func Close() {
	if tp := defaultTP.Load(); tp != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		tp.Shutdown(ctx)
	}
}
