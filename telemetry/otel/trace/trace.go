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

This package defaults to using the OTEL stdout exporter. If the environment variable "TracingEndpoint" is set,
this will be used to send traces to an OTEL collector. Tracing collectors seem to be setup as insecure by default,
so this uses insecure connections unless the environment variable "TracingTLS" is set to true, in which case TLS
with the system root CAs is used. The endpoint is used in every environment when set. If the collector cannot be
reached at startup, an error is logged and startup continues: the connection keeps retrying, and spans are dropped
until the collector is reachable.

If TracingEndpoint is not set and if it is not a production environment, the stdout exporter will be used to
send to stderr. Tracing can be disabled entirely with init.WithDisableTrace().

The default production sampler is a filter based sampler that can be updated to capture certain traces based
on metadata. It has a secondary sampler that is set by init.WithTraceSampleRate(), which defaults to 0.01 or 1%.

The default trace provider can be replaced by using init.WithTraceProvider() or calling Set() before
init.Service() is called. The new trace provider can have a different sampler or other settings.

Whichever provider is used is registered as the OTEL global tracer provider along with the W3C TraceContext
propagator, so instrumentation that uses the globals (such as otelgrpc) sends to it.
*/
package trace

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gostdlib/base/env/detect"
	"github.com/gostdlib/base/internal/envvar"
	"github.com/gostdlib/base/telemetry/log"
	"github.com/gostdlib/base/telemetry/otel/trace/sampler"
	"github.com/gostdlib/base/values/isset"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/stdout/stdouttrace"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdkTrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

// tracerKeyType is the key type for the tracer in the context.
type tracerKeyType int

var TracerKey = tracerKeyType(0)
var TracerNameKey = tracerKeyType(1)

var defaultTP atomic.Pointer[sdkTrace.TracerProvider]
var once sync.Once
var connTimeout = 5 * time.Second

// defaultSampleRate is the sample rate used by the default production sampler when none is set.
const defaultSampleRate = 0.01

// Default returns the default trace provider. Normally not required by an end user.
// TraceProviders are not normally used, instead spans are done via the .../otel/trace/span package
// and taken from a context. If your program does not take input from a base/rpc package,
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
	i := newIniter(os.Getenv(envvar.TracingEndpoint), disable, sampleRate)

	var err error
	once.Do(
		func() {
			err = i.Init()
		},
	)
	return err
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
func newIniter(endpoint string, disable bool, sampleRate isset.Float64) initer {
	rate := defaultSampleRate
	if sampleRate.IsSet() {
		rate = sampleRate.V()
	}

	return initer{
		env:              detect.Env(),
		disable:          disable,
		endpoint:         endpoint,
		sampleRate:       rate,
		prodProvider:     prodProvider,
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

// If the OpenTelemetry Collector is running on a kubernetes cluster (AKS, GKE, EKS, etc.),
// it should be accessible through "opentelemetry-collector.<namespace>.svc.cluster.local:<port>".
func prodProvider(ctx context.Context, endpoint string, sampleRate float64) (*sdkTrace.TracerProvider, error) {
	// If the OpenTelemetry Collector is running on a kubernetes cluster (AKS, GKE, EKS, etc.),
	// it should be accessible through "opentelemetry-collector.<namespace>.svc.cluster.local:<port>".
	if endpoint == "" {
		return nil, fmt.Errorf("trace.prodProvider: endpoint is empty")
	}

	res, err := resources(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to create opentelemetry resource: %w", err)
	}

	creds := insecure.NewCredentials()
	if useTLS, _ := strconv.ParseBool(os.Getenv(envvar.TracingTLS)); useTLS {
		creds = credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})
	}
	conn, err := grpc.NewClient(endpoint, grpc.WithTransportCredentials(creds))
	if err != nil {
		return nil, fmt.Errorf("failed to create gRPC connection to OTEL collector: %w", err)
	}

	// Wait up to connTimeout for the connection to be ready. Not reaching the collector is not fatal: the gRPC
	// client keeps reconnecting with backoff and spans start flowing once the collector is reachable, so we only log.
	waitCtx, cancel := context.WithTimeout(ctx, connTimeout)
	defer cancel()
	conn.Connect()
	for {
		state := conn.GetState()
		if state == connectivity.Ready {
			break
		}
		if !conn.WaitForStateChange(waitCtx, state) {
			break
		}
	}
	if state := conn.GetState(); state != connectivity.Ready {
		log.Default().Error(
			"could not connect to the OTEL collector, traces will be dropped until it is reachable",
			"endpoint", endpoint,
			"waited", connTimeout,
			"state", state.String(),
		)
	}

	// Set up a trace exporter
	exp, err := otlptracegrpc.New(ctx, otlptracegrpc.WithGRPCConn(conn))
	if err != nil {
		return nil, fmt.Errorf("failed to create otel trace exporter: %w", err)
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
