package trace

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gostdlib/base/env/detect"
	"github.com/gostdlib/base/telemetry/log"
	"github.com/gostdlib/base/values/isset"
	"github.com/kylelemons/godebug/pretty"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdkTrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
)

func TestIniter(t *testing.T) {
	// Sequential: Set() mutates the package-level default trace provider.

	prodEnv := detect.RunEnv{
		IsKubernetes:  true,
		IgnoreTesting: true,
	}
	if prodEnv.Prod() != true {
		panic("wtf")
	}
	nonProdEnv := detect.RunEnv{}

	prodProviderOk := func(ctx context.Context, endpoint string, sampleRate float64) (*sdkTrace.TracerProvider, error) {
		return localProvider(ctx, nil)
	}
	prodProviderErr := func(context.Context, string, float64) (*sdkTrace.TracerProvider, error) {
		return nil, errors.New("error")
	}

	localProviderOk := func(ctx context.Context, w io.Writer) (*sdkTrace.TracerProvider, error) {
		return localProvider(ctx, nil)
	}
	localProviderErr := func(ctx context.Context, w io.Writer) (*sdkTrace.TracerProvider, error) {
		return nil, errors.New("error")
	}

	tests := []struct {
		name          string
		env           detect.RunEnv
		endpoint      string
		disable       bool
		defaultTP     *sdkTrace.TracerProvider
		prodProvider  func(context.Context, string, float64) (*sdkTrace.TracerProvider, error)
		localProvider func(context.Context, io.Writer) (*sdkTrace.TracerProvider, error)

		wantErr bool
		// wantGlobals is true when the provider and propagator should be registered as the OTEL globals.
		wantGlobals bool
	}{
		{
			name:        "Success: a provider set before Init is registered as the global provider",
			defaultTP:   &sdkTrace.TracerProvider{},
			wantGlobals: true,
		},
		{
			name:      "Success: a provider set before Init is not registered when tracing is disabled",
			defaultTP: &sdkTrace.TracerProvider{},
			disable:   true,
		},
		{
			name: "Success: in prod with no endpoint set, no provider is created",
			env:  prodEnv,
		},
		{
			name:         "Error: in prod with an endpoint set, the prod provider fails",
			env:          prodEnv,
			endpoint:     "endpoint",
			prodProvider: prodProviderErr,
			wantErr:      true,
		},
		{
			name:         "Success: in prod with an endpoint set, the prod provider is registered",
			env:          prodEnv,
			endpoint:     "endpoint",
			prodProvider: prodProviderOk,
			wantGlobals:  true,
		},
		{
			name:         "Success: in prod with an endpoint set and tracing disabled, no provider is created",
			env:          prodEnv,
			endpoint:     "endpoint",
			disable:      true,
			prodProvider: prodProviderOk,
		},
		{
			name:    "Success: in non-prod with tracing disabled, no provider is created",
			env:     nonProdEnv,
			disable: true,
		},
		{
			name:          "Error: in non-prod, the local provider fails",
			env:           nonProdEnv,
			localProvider: localProviderErr,
			wantErr:       true,
		},
		{
			name:          "Success: in non-prod, the local provider is registered",
			env:           nonProdEnv,
			localProvider: localProviderOk,
			wantGlobals:   true,
		},
		{
			name:          "Success: in non-prod with an endpoint set, the prod provider is registered",
			env:           nonProdEnv,
			endpoint:      "endpoint",
			prodProvider:  prodProviderOk,
			localProvider: localProviderErr,
			wantGlobals:   true,
		},
	}

	for _, test := range tests {
		var gotTP trace.TracerProvider
		setTrace := func(tp trace.TracerProvider) {
			gotTP = tp
		}
		var gotPropagator propagation.TextMapPropagator
		setPropagator := func(p propagation.TextMapPropagator) {
			gotPropagator = p
		}

		Set(test.defaultTP)

		i := initer{
			endpoint:         test.endpoint,
			env:              test.env,
			disable:          test.disable,
			prodProvider:     test.prodProvider,
			localProvider:    test.localProvider,
			setTraceProvider: setTrace,
			setPropagator:    setPropagator,
		}

		err := i.Init()
		switch {
		case err == nil && test.wantErr:
			t.Errorf("TestIniter(%s): got err == nil, want err != nil", test.name)
			continue
		case err != nil && !test.wantErr:
			t.Errorf("TestIniter(%s): got err != nil, want err == nil: %v", test.name, err)
			continue
		case err != nil:
			continue
		}

		if !test.wantGlobals {
			if gotTP != nil {
				t.Errorf("TestIniter(%s): got global tracer provider registered, want none", test.name)
			}
			if gotPropagator != nil {
				t.Errorf("TestIniter(%s): got global propagator registered, want none", test.name)
			}
			continue
		}

		// The registered global must be the provider Default() returns, whether it came from Set() or was created.
		if gotTP == nil || gotTP != trace.TracerProvider(Default()) {
			t.Errorf("TestIniter(%s): got global tracer provider %p, want Default() %p", test.name, gotTP, Default())
		}
		if _, ok := gotPropagator.(propagation.TraceContext); !ok {
			t.Errorf("TestIniter(%s): got global propagator %T, want propagation.TraceContext", test.name, gotPropagator)
		}
	}
}

func TestNewIniter(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		sampleRate     isset.Float64
		wantSampleRate float64
	}{
		{
			name:           "Success: an unset sample rate uses the default rate",
			wantSampleRate: defaultSampleRate,
		},
		{
			name:           "Success: a sample rate set to zero stays zero",
			sampleRate:     isset.Float64{}.Set(0),
			wantSampleRate: 0,
		},
		{
			name:           "Success: a set sample rate is used as given",
			sampleRate:     isset.Float64{}.Set(0.5),
			wantSampleRate: 0.5,
		},
	}

	for _, test := range tests {
		i := newIniter("", false, test.sampleRate)
		if i.sampleRate != test.wantSampleRate {
			t.Errorf("TestNewIniter(%s): got sampleRate == %v, want sampleRate == %v", test.name, i.sampleRate, test.wantSampleRate)
		}
	}
}

// errorCounter is a slog.Handler that counts records at slog.LevelError or above.
type errorCounter struct {
	n *atomic.Int64
}

func (h errorCounter) Enabled(context.Context, slog.Level) bool { return true }

func (h errorCounter) Handle(_ context.Context, r slog.Record) error {
	if r.Level >= slog.LevelError {
		h.n.Add(1)
	}
	return nil
}

func (h errorCounter) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h errorCounter) WithGroup(string) slog.Handler      { return h }

func TestProdProvider(t *testing.T) {
	// Sequential: mutates the package-level connTimeout and the default logger.
	ctx := t.Context()

	// An address nothing listens on: reserve a port, then release it.
	dead, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatalf("TestProdProvider: net.Listen: %s", err)
	}
	deadAddr := dead.Addr().String()
	dead.Close()

	lis, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatalf("TestProdProvider: net.Listen: %s", err)
	}

	grpcServer := grpc.NewServer()
	go grpcServer.Serve(lis)
	defer grpcServer.Stop()

	origTimeout := connTimeout
	origLog := log.Default()
	t.Cleanup(
		func() {
			connTimeout = origTimeout
			log.Set(origLog)
		},
	)
	connTimeout = 1 * time.Second

	tests := []struct {
		name         string
		endpoint     string
		wantErr      bool
		wantErrorLog bool
	}{
		{
			name:    "Error: empty endpoint",
			wantErr: true,
		},
		{
			name:         "Success: unreachable endpoint still returns a provider and logs an error",
			endpoint:     deadAddr,
			wantErrorLog: true,
		},
		{
			name:     "Success: reachable endpoint",
			endpoint: lis.Addr().String(),
		},
	}

	for _, test := range tests {
		errLogs := &atomic.Int64{}
		log.Set(slog.New(errorCounter{n: errLogs}))

		tp, err := prodProvider(ctx, test.endpoint, 0.1)
		switch {
		case err == nil && test.wantErr:
			t.Errorf("TestProdProvider(%s): got err == nil, want err != nil", test.name)
			continue
		case err != nil && !test.wantErr:
			t.Errorf("TestProdProvider(%s): got err == %v, want err == nil", test.name, err)
			continue
		case err != nil:
			continue
		}
		if tp == nil {
			t.Errorf("TestProdProvider(%s): got nil provider, want non-nil", test.name)
			continue
		}
		tp.Shutdown(ctx)

		if gotErrorLog := errLogs.Load() > 0; gotErrorLog != test.wantErrorLog {
			t.Errorf("TestProdProvider(%s): got error logged == %v, want %v", test.name, gotErrorLog, test.wantErrorLog)
		}
	}
}

type lockedBuilder struct {
	b  *strings.Builder
	mu sync.Mutex
}

func (b *lockedBuilder) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.b.Write(p)
}

func (b *lockedBuilder) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.b.String()
}

func TestLocalProvider(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	buff := &lockedBuilder{b: &strings.Builder{}}

	tp, err := localProvider(context.Background(), buff)
	if err != nil {
		panic(err)
	}

	trace := tp.Tracer("TestLocalProvider")
	ctx, span := trace.Start(ctx, "TestLocalProviderSpan")
	span.AddEvent("testEvent")
	span.End()
	time.Sleep(2 * time.Second)

	if !strings.Contains(buff.String(), "testEvent") {
		t.Errorf("TestLocalProvider: cannot find our testEvent in stderr, got:\n%s", buff.String())
	}
}

func TestResources(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	want, err := resource.New(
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
	if err != nil {
		panic(err)
	}

	got, err := resources(ctx)
	if err != nil {
		t.Fatal("TestResources: error: ", err)
	}

	if diff := pretty.Compare(want, got); diff != "" {
		t.Errorf("TestResources: -want/+got:\n%s", diff)
	}

	for _, k := range []attribute.Key{"process.command_args", "process.owner"} {
		if _, ok := got.Set().Value(k); ok {
			t.Errorf("TestResources: resource must not contain %s", k)
		}
	}
}
