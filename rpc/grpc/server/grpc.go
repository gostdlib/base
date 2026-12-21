/*
Package grpc provides a wrapper around the google.golang.org/grpc package that integrates features
into our gRPC servers. This takes advantage of all the packages in base/ to ease the developer experience.
Here is a list of some of the features that are integrated:
  - grpc reflection is enabled by default. Use WithoutReflection() to disable it.
  - grpc metrics are collected by default.
  - Tracing is enabled by default and a default span is created at each endpoint ingress for unary RPCs.
  - Tracing is NOT ENABLED for streaming RPCs by default. You will need to use an interceptor to do this.
  - Error logging is enabled to automatically log an error in the RPC path.
  - Context values are attached at the ingress point for all RPCs.
  - Compression is enabled for gzip on gRPC if specified by the client.
  - Compression support for gzip, brotil, defalte and zstd are supported for http.
  - Sets up the default health check service and exposes it via Health() to allow for the user to manipulate.

Start() requires that you choose exactly one kind of transport security: TLS with WithTLS() or WithTLSConfig(),
WithTransportCredentials() for other gRPC credentials, or WithInsecure() to serve without TLS (such as behind a
service mesh sidecar). This keeps a server from serving plaintext by mistake. TLS configs are cloned and never
changed. See WithTLSConfig() for how WithTLS() certificates are used with GetCertificate and GetConfigForClient,
WithHTTPServer() for how configs from GetConfigForClient negotiate HTTP/2 and WithGateway() for the credentials the
gateway connects with.

It also defines some sane defaults for gRPC that can be overridden by passing options to WithServerOptions().
Here is a list:
  - Keepalive is set to 1 minute idle, 10 second ping interval, and 5 second ping timeout.
  - Limit of 100 concurrent streams per connection. There is no limit on the number of connections, use
    a limiting net.Listener (such as golang.org/x/net/netutil.LimitListener) if you need one.
  - Connection timeout of 5 seconds.

When using WithHTTP() or WithGateway(), gRPC is served by an http.Server via grpc.Server.ServeHTTP(), which
ignores the keepalive, connection timeout, max concurrent streams and credentials gRPC server options. In
that mode the http.Server settings apply. Unless the http.Server passed to WithHTTPServer() has HTTP2 set,
HTTP/2 is limited to 100 concurrent streams per connection and pings a connection after 10 seconds without
reading a frame, closing it if there is no reply within 5 seconds. Idle connections are closed by the
http.Server IdleTimeout. Gateway request bodies are limited to 8 MiB by default, see WithGatewayMaxBodyBytes().

It also defines some sane defaults for an HTTP server if not specified by the user. Here is a list:
  - ReadHeaderTimeout is set to 5 seconds.
  - IdleTimeout is set to 1 minute.
  - MaxHeaderBytes is set to 1MB.
  - ErrorLog is set to a /dev/null logger
  - BaseContext is set to our base/context.Background()

This package also offers other ammenities such as:
  - gRPC Gateway integration.
  - HTTP port sharing with gRPC. This avoids CORS issues if your app uses the Gateway.
  - Support for H2C (HTTP/2 Cleartext, prior knowledge only) with port sharing when using non-TLS connections.

To use this package successfully, you must use HTTP headers to indicate the type of request you are making.
Here is the logic for what will process what:

	if r.ProtoMajor == 2 {
		switch r.Header.Get("Content-Type") {
		case "application/grpc":
			s.server.server.ServeHTTP(w, r)
		case "application/grpc-gateway", "application/jsonpb":
			s.opts.mux.ServeHTTP(w, r)
		default:
			s.opts.httpHandler.ServeHTTP(w, r)
		}
	} else {
		switch r.Header.Get("Content-Type") {
		case "application/grpc-gateway", "application/jsonpb":
			s.opts.mux.ServeHTTP(w, r)
		default:
			s.opts.httpHandler.ServeHTTP(w, r)
		}
	}
*/
package grpc

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	grpcContext "github.com/gostdlib/base/context/grpc"
	"github.com/gostdlib/base/rpc/grpc/server/internal/interceptors/stream"

	"github.com/gostdlib/base/errors"
	goinit "github.com/gostdlib/base/init"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"

	_ "google.golang.org/grpc/encoding/gzip"
)

const (
	defaultMaxConcurrentStreams = 100
	defaultGatewayMaxBodyBytes  = 8 << 20
)

var defaultKeepalive = keepalive.ServerParameters{
	MaxConnectionIdle: 1 * time.Minute,  // Close idle connections
	Time:              10 * time.Second, // Ping interval
	Timeout:           5 * time.Second,  // Ping timeout
}

// reg is grpc service registration information.
type reg struct {
	desc *grpc.ServiceDesc
	impl any
}

// Server is a gRPC server. It provides automatic integration with logging, tracing and metrics for gRPC servers.
// It also integrates the base/context package to attach various values to the context.
type Server struct {
	mu                 sync.Mutex
	registrations      []reg
	unaryInterceptors  []grpc.UnaryServerInterceptor
	streamInterceptors []stream.Intercept
	server             *grpc.Server
	httpServer         *http.Server
	health             grpc_health_v1.HealthServer
	done               chan error
}

// Option is an optional argument to New.
type Option func(*Server) error

// WithUnaryInterceptor adds a unary interceptor to the server. These intercept a
// call to a gRPC method and allow you to modify the request or response.
func WithUnaryInterceptors(interceptors ...grpc.UnaryServerInterceptor) Option {
	return func(s *Server) error {
		for _, interceptor := range interceptors {
			if interceptor == nil {
				return fmt.Errorf("interceptor cannot be nil")
			}
		}
		s.unaryInterceptors = interceptors
		return nil
	}
}

// StreamIntercept is a user provided interceptor for a streaming RPC.
// If it returns an error, the call is aborted and the error is returned to the client.
// and the error is returned to the client. It should be noted that interceptors on Send
// are called before the message is sent and interceptors on Recv are called after the
// message is received.
type StreamIntercept = stream.Intercept

// WithStreamInterceptor adds a stream interceptor to the server. These intercept a
// call to a gRPC method and allow you to modify the request or response.
func WithStreamInterceptors(interceptors ...stream.Intercept) Option {
	return func(s *Server) error {
		for _, interceptor := range interceptors {
			if interceptor == nil {
				return fmt.Errorf("interceptor cannot be nil")
			}
		}
		s.streamInterceptors = interceptors
		return nil
	}
}

// New creates a new gRPC server.
func New(options ...Option) (*Server, error) {
	if !goinit.Called() {
		return nil, fmt.Errorf("grpc.New() must be called after goinit.Service()")
	}

	s := &Server{}
	for _, option := range options {
		if err := option(s); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// startOptions holds the settings for Start(), set by the StartOption functions. Exactly one kind of transport
// security must be chosen: certs and/or tlsConfig, creds, or insecure.
type startOptions struct {
	// serverOptions are passed to grpc.NewServer(). They cannot include grpc.Creds(). Set by WithServerOptions().
	serverOptions []grpc.ServerOption
	// gwReg registers the REST gateway. If nil, there is no gateway. Set by WithGateway().
	gwReg GWRegistration
	// gwDial are the dial options the gateway uses to call the gRPC server. Set by WithGateway().
	gwDial []grpc.DialOption
	// httpHandler receives HTTP traffic that is not gRPC or the gateway. Set by WithHTTP().
	httpHandler http.Handler
	// httpServer is the http.Server to serve on. If nil, a default one is used. Set by WithHTTPServer().
	httpServer *http.Server
	// health replaces the default health service. Set by WithHealth().
	health grpc_health_v1.HealthServer
	// certs are the TLS certificates to serve with. Setting them enables TLS. Set by WithTLS().
	certs []tls.Certificate
	// tlsConfig is a clone of the TLS config to serve with, such as for mTLS. Setting it enables TLS. If it has no
	// certificates, certs are used. Set by WithTLSConfig().
	tlsConfig *tls.Config
	// creds are the gRPC transport credentials (such as ALTS). Only valid in gRPC only mode and cannot be combined
	// with TLS or insecure. Set by WithTransportCredentials().
	creds credentials.TransportCredentials
	// insecure serves without TLS, for when TLS is handled outside the server. Cannot be combined with TLS or
	// creds. Set by WithInsecure().
	insecure bool
	// errConverter converts RPC errors to gRPC statuses at egress. If nil, errors are sent as is.
	// Set by WithErrConverter().
	errConverter ErrConverter
	// reqConvert converts a unary request into the logged "Request" attribute. Only used when reqConvertSet is
	// true. A nil value with reqConvertSet true disables request logging. Set by WithRequestLogConverter().
	reqConvert errors.RequestConversion
	// reqConvertSet records that WithRequestLogConverter() was used, so a nil reqConvert means "disabled" rather
	// than "use the default".
	reqConvertSet bool
	// noReflection disables the gRPC reflection service, which is on by default. Set by WithoutReflection().
	noReflection bool
	// gwMaxBody is the maximum gateway request body size in bytes. Defaults to defaultGatewayMaxBodyBytes;
	// <= 0 means no limit. Set by WithGatewayMaxBodyBytes().
	gwMaxBody int64
	// gwMuxOpts are used to create the gateway's runtime.ServeMux. Set by WithGatewayMuxOptions().
	gwMuxOpts []runtime.ServeMuxOption
	// publicEndpoint makes each call start a new trace instead of continuing the caller's.
	// Set by WithPublicEndpoint().
	publicEndpoint bool

	// mux is the gateway's runtime.ServeMux. It is not an option: Start() creates it from gwMuxOpts.
	mux *runtime.ServeMux
}

// StartOption is an optional argument to the Start method.
type StartOption func(startOptions) (startOptions, error)

// WithServerOptions appends the gRPC server options for the server. grpc.Creds() cannot be passed here, Start()
// returns an error if it is. Use WithTLS(), WithTLSConfig(), WithTransportCredentials() or WithInsecure() instead.
func WithServerOptions(options ...grpc.ServerOption) StartOption {
	return func(s startOptions) (startOptions, error) {
		s.serverOptions = append(s.serverOptions, options...)
		return s, nil
	}
}

// WithHTTP sets the http.Handler to be used when starting the server. This allows you to have
// other HTTP services on the same port as the gRPC server. You cab build a Handler out of http.ServerMux
// with whatever http wrappers you want to use. All non-gateway traffic and grpc traffic will be
// passed to the handler.
func WithHTTP(h http.Handler) StartOption {
	return func(s startOptions) (startOptions, error) {
		s.httpHandler = h
		return s, nil
	}
}

// WithHTTPServer sets the http.Server to be used as the server. If using this, the timeouts should
// equal or exceed the grpc timeouts. If not using this, a default http.Server will be used which has
// the defaults listed in the godoc for this package. If the http.Server has a TLSConfig, TLS is enabled and
// a clone of that config is used (with the WithTLS() certificates as a fallback if it has no Certificates, see
// WithTLSConfig()) unless WithTLSConfig() is used. The Handler field is overwritten (and with TLS, TLSConfig and
// Addr), HTTP2 is set if it is nil and Protocols is changed to allow HTTP/2. With TLS, configs returned by the
// GetConfigForClient of the server TLS config are cloned and get "h2" (and "http/1.1" if HTTP/1 is allowed) added
// to their NextProtos, as http.Server only does that for its own TLSConfig and gRPC requires HTTP/2. Nothing else
// about them is changed. Stop() shuts the http.Server down and an http.Server cannot be used after that, so pass a
// new one to each Start().
func WithHTTPServer(h *http.Server) StartOption {
	return func(s startOptions) (startOptions, error) {
		s.httpServer = h
		return s, nil
	}
}

// GWRegistration is a function in your <service>.pb.gw.go file that is used to register a
// GRPC REST gateway to talk to the GRPC service. It is usually named Register<service>HandlerFromEndpoint().
type GWRegistration func(ctx context.Context, mux *runtime.ServeMux, endpoint string, opts []grpc.DialOption) error

// WithGateway enables the gRPC gateway. This allows REST calls to be made to the gRPC server.
// The gateway connects to the gRPC server at the address of the listener passed to Start() using dialOptions.
// If the server uses TLS, transport credentials (or a credentials bundle) in dialOptions are used as is, such as
// ones that present a client certificate when the server requires one (including from GetConfigForClient) or that
// verify the server certificate. If dialOptions have no transport credentials or only plaintext ones
// (insecure.NewCredentials() or local credentials), which cannot connect to a TLS server, TLS credentials that do
// not verify the server certificate are used instead, as the gateway is connecting to this server.
// So if the server requires client certificates, dialOptions must include grpc.WithTransportCredentials() that
// present a client certificate the server accepts. Start() returns an error instead of replacing credentials if it
// cannot determine the transport credentials in dialOptions, such as when grpc rejects dialOptions (for example,
// transport credentials together with a credentials bundle), or if they are plaintext ones in a credentials bundle,
// which cannot be replaced. Without TLS, dialOptions must include transport credentials,
// such as grpc.WithTransportCredentials(insecure.NewCredentials()).
// If WithHTTP() is not used, HTTP requests that are not for gRPC or the gateway get a 404.
func WithGateway(reg GWRegistration, dialOptions ...grpc.DialOption) StartOption {
	return func(s startOptions) (startOptions, error) {
		s.gwReg = reg
		s.gwDial = dialOptions
		return s, nil
	}
}

// WithHealth provides a custom health check service. This allows you to customize the health check service
// that is provided by default. This is useful if you want to add custom health checks to the service.
// Otherwise you can use the default health service to manipulate the health of the server.
// You can get at it via .Health().
func WithHealth(h grpc_health_v1.HealthServer) StartOption {
	return func(s startOptions) (startOptions, error) {
		s.health = h
		return s, nil
	}
}

// WithTLS sets the TLS certificates for the server and enables TLS for both gRPC only and HTTP modes.
// certs cannot be empty. If WithTLSConfig() or WithHTTPServer() with a TLSConfig is also used, certs are only used
// if that config has no Certificates, see WithTLSConfig().
func WithTLS(certs []tls.Certificate) StartOption {
	return func(s startOptions) (startOptions, error) {
		if len(certs) == 0 {
			return s, fmt.Errorf("WithTLS: certs cannot be empty")
		}
		s.certs = certs
		return s, nil
	}
}

// WithTLSConfig sets the TLS config for the server, such as for requiring client certificates (mTLS).
// This enables TLS for both gRPC only and HTTP modes. The config is cloned and is never changed. If it has no
// Certificates, the certificates from WithTLS() are used as a fallback: GetConfigForClient and GetCertificate, if
// set, are still called first for every client (including clients that do not send SNI, for which crypto/tls would
// skip GetCertificate if Certificates was set), and the WithTLS() certificates are used when they return nil.
// Configs returned by GetConfigForClient choose their own certificates and are not changed (with HTTP, they are
// cloned to add HTTP/2, see WithHTTPServer()).
func WithTLSConfig(cfg *tls.Config) StartOption {
	return func(s startOptions) (startOptions, error) {
		if cfg == nil {
			return s, fmt.Errorf("WithTLSConfig: cfg cannot be nil")
		}
		s.tlsConfig = cfg.Clone()
		return s, nil
	}
}

// WithTransportCredentials sets the gRPC transport credentials for the server, such as ALTS or a custom
// credentials.TransportCredentials. This is only supported in gRPC only mode, as grpc.Server.ServeHTTP(), which
// is used with WithHTTP() and WithGateway(), does not use transport credentials. Use WithTLS() or WithTLSConfig()
// in that mode.
func WithTransportCredentials(creds credentials.TransportCredentials) StartOption {
	return func(s startOptions) (startOptions, error) {
		if creds == nil {
			return s, fmt.Errorf("WithTransportCredentials: creds cannot be nil")
		}
		s.creds = creds
		return s, nil
	}
}

// WithInsecure serves without TLS. Use this when TLS is handled outside of the server, such as by a service
// mesh sidecar. Start() returns an error if this is combined with TLS or WithTransportCredentials().
func WithInsecure() StartOption {
	return func(s startOptions) (startOptions, error) {
		s.insecure = true
		return s, nil
	}
}

// WithoutReflection disables registering the gRPC reflection service, which is enabled by default.
func WithoutReflection() StartOption {
	return func(s startOptions) (startOptions, error) {
		s.noReflection = true
		return s, nil
	}
}

// WithGatewayMaxBodyBytes sets the maximum size of a request body sent to the gRPC gateway. The default is 8 MiB.
// If you have raised grpc.MaxRecvMsgSize(), you may need to raise this. n <= 0 removes the limit.
func WithGatewayMaxBodyBytes(n int64) StartOption {
	return func(s startOptions) (startOptions, error) {
		s.gwMaxBody = n
		return s, nil
	}
}

// WithGatewayMuxOptions sets options used to create the gRPC gateway's runtime.ServeMux, such as runtime.WithMiddlewares().
func WithGatewayMuxOptions(opts ...runtime.ServeMuxOption) StartOption {
	return func(s startOptions) (startOptions, error) {
		s.gwMuxOpts = append(s.gwMuxOpts, opts...)
		return s, nil
	}
}

// WithPublicEndpoint is for servers that take calls from outside your trust boundary. Each call starts a
// new trace that links to the caller's trace context instead of continuing it, so a caller cannot pick the
// trace ID that the trace sampler bases its decision on (or otherwise inject itself into your traces).
// The option also applies to gateway calls, though those only carry the caller's trace context if the gateway's
// mux forwards a Grpc-Metadata-Traceparent header, such as with WithGatewayMuxOptions(runtime.WithLegacyHeaderMatching()).
func WithPublicEndpoint() StartOption {
	return func(s startOptions) (startOptions, error) {
		s.publicEndpoint = true
		return s, nil
	}
}

// GRPCErrConverter is a function that converts an error to a gRPC status. This is useful if you want to
// convert the custom errors in your application to gRPC status codes (which can contain errors). This is called
// at the egress point of the gRPC server if there is an error.
type ErrConverter func(ctx context.Context, err errors.Error, md grpcContext.Metadata) (*status.Status, error)

// WithErrConverter sets an error converter for the server. This allows you to convert errors in your application
// to gRPC status codes with whatever message you want. It is called for every error returned by an RPC; errors
// that were not created with errors.E() are wrapped with a nil Category and Type. If fn returns an error, the
// client receives codes.Internal with a generic message. If not used, this sends back the error as is
// (codes.Unknown with Error() as the message), which exposes the error text to clients.
// This is called at the egress point of the gRPC server.
func WithErrConverter(fn ErrConverter) StartOption {
	return func(s startOptions) (startOptions, error) {
		s.errConverter = fn
		return s, nil
	}
}

// WithRequestLogConverter sets the function that converts a unary RPC request into the "Request" attribute
// that is logged when the RPC returns an error. Passing nil disables request logging. By default, proto
// requests are converted with errors.ProtoRequestToStr, which omits fields marked with the debug_redact
// field option and does not convert requests larger than 64 KiB.
func WithRequestLogConverter(fn errors.RequestConversion) StartOption {
	return func(s startOptions) (startOptions, error) {
		s.reqConvert = fn
		s.reqConvertSet = true
		return s, nil
	}
}

// RegisterService registers a grpc service with the server. This is just using the underlying methodology
// that happens when you use the server specific Restister* method. desc is the *_ServiceDesc object generated
// by the package. impl is your implementation of the service. The actually registration will not be done until
// the server is started via Start(). Note that you can call this multiple times for different services you want
// to register.
func (s *Server) RegisterService(desc *grpc.ServiceDesc, impl any) {
	s.registrations = append(
		s.registrations,
		reg{desc: desc, impl: impl},
	)
}

// Start starts the gRPC server. This does not block. If you need it to block, call Wait() afterward.
// Exactly one kind of transport security must be chosen: TLS (WithTLS(), WithTLSConfig() or an http.Server with a
// TLSConfig passed to WithHTTPServer()), WithTransportCredentials() or WithInsecure(). Otherwise this returns an error.
// This returns an error in most cases, however if you called RegisterService with something incorrect,
// this will cause gRPC to panic.
func (s *Server) Start(ctx context.Context, lis net.Listener, options ...StartOption) error {
	start := starter{
		server:             s,
		lis:                lis,
		options:            options,
		unaryInterceptors:  s.unaryInterceptors,
		streamInterceptors: s.streamInterceptors,
	}
	return start.Run(ctx)
}

// Wait blocks until the server is stopped or the context is done.
// It returns the error that caused the server to stop or the context error.
func (s *Server) Wait(ctx context.Context) error {
	done := s.getDone()
	if done == nil {
		return fmt.Errorf("server not started")
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		return err
	}
}

// Stop stops the gRPC server and the HTTP server if WithHTTP() or WithGateway() was used.
// If forced is true, it will stop the server immediately, otherwise it will wait for all connections
// to close before stopping. ctx bounds how long a graceful stop waits for the HTTP server, after which its
// connections are closed and ctx.Err() is returned. This returns an error if the server is not started.
func (s *Server) Stop(ctx context.Context, forced bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.server == nil {
		return fmt.Errorf("server not started")
	}

	defer func() {
		s.server = nil
		s.httpServer = nil
	}()

	var err error
	if s.httpServer != nil {
		if forced {
			err = s.httpServer.Close()
		} else if err = s.httpServer.Shutdown(ctx); err != nil {
			// Shutdown() leaves active connections open when ctx is done, so they would keep being served.
			s.httpServer.Close()
		}
	}

	if forced {
		s.server.Stop()
		return err
	}

	s.server.GracefulStop()
	return err
}

// Health returns the health server for the gRPC server. This allows you to set the status of the server
// and check the status of the server.
func (s *Server) Health() grpc_health_v1.HealthServer {
	return s.health
}

// getDone returns the done channel for the server. This uses a mutex
// to prevent race conditions.
func (s *Server) getDone() <-chan error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done
}
