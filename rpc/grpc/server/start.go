package grpc

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	baseContext "github.com/gostdlib/base/context"
	"github.com/gostdlib/base/rpc/grpc/server/internal/interceptors/stream"
	"github.com/gostdlib/base/rpc/grpc/server/internal/interceptors/unary"
	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"

	"github.com/CAFxX/httpcompression"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"
)

func defaultHTTP() http.Server {
	return http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       1 * time.Minute,
		MaxHeaderBytes:    1 << 20,
		ErrorLog:          log.New(io.Discard, "", 0),
		BaseContext: func(net.Listener) context.Context {
			return baseContext.Background()
		},
	}
}

// fn is a function that returns the next state of the statemachine or an error.
// If the next state is nil, the statemachine will stop.
// If the error is not nil, the statemachine will stop and return the error.
type fn func(ctx context.Context) (fn, error)

// starter is a statemachine for starting a server. This allows for easier
// testing of the server startup process by dividing it into states that
// can be tested individually. It also allows for easier extension of the
// startup process by adding new states.
type starter struct {
	server *Server

	lis                net.Listener
	options            []StartOption
	unaryInterceptors  []grpc.UnaryServerInterceptor
	streamInterceptors []stream.Intercept

	opts startOptions
	// tlsCfg is the server TLS configuration. nil means TLS is not enabled.
	tlsCfg *tls.Config
}

// Run runs the statemachine.
func (s *starter) Run(ctx context.Context) error {
	s.server.mu.Lock()
	defer s.server.mu.Unlock()

	var err error
	for _, o := range s.options {
		s.opts, err = o(s.opts)
		if err != nil {
			return err
		}
	}

	for f := s.start; f != nil; {
		f, err = f(ctx)
		if err != nil {
			return err
		}
	}
	return nil
}

// start is the first state of the statemachine.
func (s *starter) start(ctx context.Context) (fn, error) {
	if s.server.server != nil {
		return nil, fmt.Errorf("server already started")
	}

	if len(s.server.registrations) == 0 {
		return nil, fmt.Errorf("no services registered")
	}

	return s.checkTransport, nil
}

// checkTransport makes sure that exactly one kind of transport security was chosen, so that a server never serves
// plaintext unless WithInsecure() was used. s.opts only holds the caller's options at this point.
func (s *starter) checkTransport(ctx context.Context) (fn, error) {
	if len(s.opts.serverOptions) > 0 {
		found, err := hasCreds(s.opts.serverOptions)
		if err != nil {
			return nil, err
		}
		if found {
			return nil, errors.New("grpc.Creds() cannot be passed to WithServerOptions(), use WithTransportCredentials()")
		}
	}

	var chosen []string
	if s.tlsEnabled() {
		chosen = append(chosen, "TLS (WithTLS(), WithTLSConfig() or WithHTTPServer() with a TLSConfig)")
	}
	if s.opts.creds != nil {
		chosen = append(chosen, "WithTransportCredentials()")
	}
	if s.opts.insecure {
		chosen = append(chosen, "WithInsecure()")
	}
	switch len(chosen) {
	case 0:
		return nil, errors.New(
			"no transport security chosen: use WithTLS(), WithTLSConfig() or WithTransportCredentials(), " +
				"or WithInsecure() to serve without TLS",
		)
	case 1:
	default:
		return nil, fmt.Errorf("only one kind of transport security can be used, got %s", strings.Join(chosen, " and "))
	}

	if s.opts.creds != nil && s.httpMode() {
		return nil, errors.New(
			"WithTransportCredentials() cannot be used with WithHTTP() or WithGateway(), use WithTLS() or WithTLSConfig()",
		)
	}
	return s.setOptions, nil
}

// setOptions sets our default server options and then calls the options
// provided by the user.
func (s *starter) setOptions(ctx context.Context) (fn, error) {
	uOpts := []unary.Option{unary.WithIntercept(s.unaryInterceptors...)}
	if s.opts.reqConvertSet {
		uOpts = append(uOpts, unary.WithReqConvert(s.opts.reqConvert))
	}
	ui, err := unary.New(ctx, unary.ErrConvert(s.opts.errConverter), uOpts...)
	if err != nil {
		return nil, err
	}

	si, err := stream.New(ctx, stream.ErrConvert(s.opts.errConverter), stream.WithIntercepts(s.streamInterceptors...))
	if err != nil {
		return nil, err
	}

	// Run() has already applied the options once, so s.opts holds the caller's choices here.
	var otelOpts []otelgrpc.Option
	if s.opts.publicEndpoint {
		otelOpts = append(otelOpts, otelgrpc.WithPublicEndpoint())
	}

	// Setup a base for the options that gets modified.
	s.opts = startOptions{
		serverOptions: []grpc.ServerOption{
			grpc.UnaryInterceptor(ui.Intercept),
			grpc.StreamInterceptor(si.Intercept),
			grpc.StatsHandler(otelgrpc.NewServerHandler(otelOpts...)),
			grpc.KeepaliveParams(defaultKeepalive),
			grpc.MaxConcurrentStreams(defaultMaxConcurrentStreams), // Limit concurrent streams per connection
			grpc.ConnectionTimeout(5 * time.Second),                // Timeout for new connections
		},
		gwDial:    []grpc.DialOption{grpc.WithBlock()},
		gwMaxBody: defaultGatewayMaxBodyBytes,
	}

	for _, o := range s.options {
		s.opts, err = o(s.opts)
		if err != nil {
			return nil, err
		}
	}

	// checkTransport() makes sure that exactly one of these was chosen and that WithServerOptions() has no grpc.Creds().
	s.tlsCfg = s.serverTLSConfig()
	var creds credentials.TransportCredentials
	switch {
	case s.tlsCfg != nil:
		if len(s.tlsCfg.Certificates) == 0 && s.tlsCfg.GetCertificate == nil && s.tlsCfg.GetConfigForClient == nil {
			return nil, fmt.Errorf("TLS is enabled but no certificates were provided")
		}
		creds = credentials.NewTLS(s.tlsCfg)
	case s.opts.creds != nil:
		creds = s.opts.creds
	case s.opts.insecure:
		creds = insecure.NewCredentials()
	default:
		return nil, errors.New("bug: no transport security chosen after checkTransport()")
	}
	s.opts.serverOptions = append(s.opts.serverOptions, grpc.Creds(creds))

	return s.registrations, nil
}

// httpMode reports if the server is served by an http.Server instead of grpc.Server.Serve().
func (s *starter) httpMode() bool {
	return s.opts.gwReg != nil || s.opts.httpHandler != nil
}

// tlsEnabled reports if TLS was enabled by WithTLS(), WithTLSConfig() or an http.Server with a TLSConfig passed to
// WithHTTPServer().
func (s *starter) tlsEnabled() bool {
	if len(s.opts.certs) > 0 || s.opts.tlsConfig != nil {
		return true
	}
	return s.opts.httpServer != nil && s.opts.httpServer.TLSConfig != nil
}

// serverTLSConfig returns the TLS config for the server or nil if TLS is not enabled. WithTLSConfig() is used as
// the base config, otherwise the TLSConfig of the http.Server passed to WithHTTPServer() is. The base config is
// cloned, so the caller's config is never changed. If it has no Certificates, the WithTLS() certificates are used
// when its GetConfigForClient and GetCertificate callbacks, which are always called first, return nil.
func (s *starter) serverTLSConfig() *tls.Config {
	if !s.tlsEnabled() {
		return nil
	}

	var cfg *tls.Config
	switch {
	case s.opts.tlsConfig != nil:
		cfg = s.opts.tlsConfig.Clone()
	case s.opts.httpServer != nil && s.opts.httpServer.TLSConfig != nil:
		cfg = s.opts.httpServer.TLSConfig.Clone()
	default:
		cfg = &tls.Config{}
	}
	if len(cfg.Certificates) > 0 || len(s.opts.certs) == 0 {
		return cfg
	}

	certs := slices.Clone(s.opts.certs)
	if cfg.GetCertificate == nil {
		// crypto/tls always calls GetConfigForClient and only uses this config if it returns nil.
		cfg.Certificates = certs
		return cfg
	}
	// crypto/tls does not call GetCertificate for clients that do not send SNI if Certificates is set, so the
	// certificates are used by GetCertificate instead.
	getCert := cfg.GetCertificate
	cfg.GetCertificate = func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		cert, err := getCert(hello)
		if cert != nil || err != nil {
			return cert, err
		}
		return fallbackCert(certs, hello), nil
	}
	return cfg
}

// fallbackCert returns the certificate in certs, which cannot be empty, for hello. It is chosen the way crypto/tls
// chooses one from tls.Config.Certificates: the first that hello supports, or the first if hello supports none.
func fallbackCert(certs []tls.Certificate, hello *tls.ClientHelloInfo) *tls.Certificate {
	if len(certs) > 1 {
		for i := range certs {
			if hello.SupportsCertificate(&certs[i]) == nil {
				return &certs[i]
			}
		}
	}
	return &certs[0]
}

// gwMux returns the gateway mux, creating it if needed.
func (s *starter) gwMux() *runtime.ServeMux {
	if s.opts.mux == nil {
		s.opts.mux = runtime.NewServeMux(s.opts.gwMuxOpts...)
	}
	return s.opts.mux
}

// registrations registers the services with the server.
func (s *starter) registrations(ctx context.Context) (fn, error) {
	s.server.server = grpc.NewServer(s.opts.serverOptions...)

	for _, reg := range s.server.registrations {
		s.server.server.RegisterService(reg.desc, reg.impl)
	}
	return s.health, nil
}

// health registers the health service with the server.
func (s *starter) health(ctx context.Context) (fn, error) {
	s.server.health = s.opts.health
	if s.server.health == nil {
		s.server.health = health.NewServer()
	}
	grpc_health_v1.RegisterHealthServer(s.server.server, s.server.health)
	return s.reflection, nil
}

// reflection registers the reflection service with the server.
func (s *starter) reflection(ctx context.Context) (fn, error) {
	if !s.opts.noReflection {
		reflection.Register(s.server.server)
	}

	return s.setupGW, nil
}

func (s *starter) setupGW(ctx context.Context) (fn, error) {
	if s.opts.gwReg == nil {
		return s.setupHTTP, nil
	}
	rmux := s.gwMux()

	// Clip so that appending does not write to the slice passed to WithGateway().
	s.opts.gwDial = slices.Clip(s.opts.gwDial)
	if s.tlsCfg != nil {
		secure, err := hasTLSDialCreds(s.opts.gwDial)
		if err != nil {
			return nil, fmt.Errorf("WithGateway(): %w", err)
		}
		if !secure {
			// InsecureSkipVerify is safe here: the gateway is dialing the gRPC server in this process at the
			// address of its own listener. This is appended, so it replaces plaintext credentials, which cannot
			// connect to a TLS server. Other transport credentials passed to WithGateway(), such as ones that
			// present a client certificate or verify the server certificate, are used as is.
			tlsconf := &tls.Config{InsecureSkipVerify: true}
			s.opts.gwDial = append(s.opts.gwDial, grpc.WithTransportCredentials(credentials.NewTLS(tlsconf)))
		}
	}

	if err := s.opts.gwReg(ctx, rmux, s.lis.Addr().String(), s.opts.gwDial); err != nil {
		return nil, err
	}

	return s.setupHTTP, nil
}

// hasTLSDialCreds reports if opts set transport credentials (directly or with a credentials bundle) that are not
// plaintext. It fails closed: if the credentials cannot be determined, such as when opts are invalid or probing them
// times out, or if they are plaintext in a credentials bundle, which cannot be replaced, it returns an error instead
// of false, so that credentials passed to WithGateway() are never replaced by mistake.
func hasTLSDialCreds(opts []grpc.DialOption) (bool, error) {
	if len(opts) == 0 {
		return false, nil
	}
	info, err := dialCreds(opts)
	if err != nil {
		return false, fmt.Errorf("could not determine the transport credentials in the dial options: %w", err)
	}
	if !info.set {
		return false, nil
	}
	switch info.protocol {
	case "insecure", "local":
		if info.bundle {
			return false, fmt.Errorf(
				"the dial options set a credentials bundle with %s transport credentials, which cannot connect "+
					"to a TLS server and cannot be replaced, as a bundle cannot be used with other transport credentials",
				info.protocol,
			)
		}
		return false, nil
	}
	return true, nil
}

var compress, _ = httpcompression.DefaultAdapter()

func (s *starter) setupHTTP(ctx context.Context) (fn, error) {
	if s.opts.httpHandler == nil {
		return s.listen, nil
	}

	s.opts.httpHandler = compress(s.opts.httpHandler)
	return s.listen, nil
}

// listen starts the server listening on the provided listener.
func (s *starter) listen(ctx context.Context) (fn, error) {
	if s.opts.gwReg == nil && s.opts.httpHandler == nil {
		return s.listenGRPCOnly, nil
	}
	return s.listenWithHTTP, nil
}

func (s *starter) listenGRPCOnly(ctx context.Context) (fn, error) {
	gs := s.server.server
	s.serve(func() error { return gs.Serve(s.lis) })
	return nil, nil
}

func (s *starter) listenWithHTTP(ctx context.Context) (fn, error) {
	s.gwMux()

	h := s.buildHTTP(ctx)
	if s.tlsCfg == nil {
		s.serve(func() error { return h.Serve(s.lis) })
		return nil, nil
	}
	s.serve(func() error { return h.ServeTLS(s.lis, "", "") })
	return nil, nil
}

// serve runs serve in a new goroutine and sends its result on a new done channel. It must be called with
// s.server.mu held. When serve returns, the server is marked as stopped unless Stop() was called, which may be
// followed by a new Start(). The goroutine only uses the servers and channel it was started with, so that it does
// not race with or change the state of a later Start().
func (s *starter) serve(serve func() error) {
	srv := s.server
	gs := srv.server
	done := make(chan error, 1)
	srv.done = done

	go func() {
		defer close(done)

		err := serve()

		srv.mu.Lock()
		if srv.server == gs {
			srv.server = nil
			srv.httpServer = nil
		} else {
			err = serveErr(err)
		}
		srv.mu.Unlock()
		done <- err
	}()
}

// serveErr converts the errors that serving returns because Stop() was called to nil. grpc.Server.Serve() returns nil
// if it was already serving and grpc.ErrServerStopped if it was not, http.Server.Serve() returns http.ErrServerClosed.
// These are not converted if Stop() was not called, such as when an http.Server passed to WithHTTPServer() was
// already shut down.
func serveErr(err error) error {
	if errors.Is(err, http.ErrServerClosed) || errors.Is(err, grpc.ErrServerStopped) {
		return nil
	}
	return err
}

// buildHTTP builds the http server supporting gRPC, a gateway if specified, and a handler for other http.
// If TLS is not enabled, HTTP/2 is served without TLS using prior knowledge (h2c).
func (s *starter) buildHTTP(ctx context.Context) *http.Server {
	hServer := s.opts.httpServer
	if hServer == nil {
		h := defaultHTTP()
		hServer = &h
	}
	s.server.httpServer = hServer
	if hServer.HTTP2 == nil {
		// grpc.Server.ServeHTTP() ignores grpc.MaxConcurrentStreams() and grpc.KeepaliveParams(), so apply
		// the defaults at the HTTP/2 layer.
		hServer.HTTP2 = &http.HTTP2Config{
			MaxConcurrentStreams: defaultMaxConcurrentStreams,
			SendPingTimeout:      defaultKeepalive.Time,
			PingTimeout:          defaultKeepalive.Timeout,
		}
	}

	if hServer.Protocols == nil {
		hServer.Protocols = new(http.Protocols)
		hServer.Protocols.SetHTTP1(true)
	}

	if s.tlsCfg == nil {
		// Use net/http's HTTP/2 prior knowledge support instead of x/net/http2/h2c, which hijacks
		// connections so that http.Server.Shutdown()/Close() cannot stop them.
		hServer.Protocols.SetUnencryptedHTTP2(true)
		hServer.Handler = s.router()
		return hServer
	}
	hServer.Protocols.SetHTTP2(true)
	cfg := s.tlsCfg.Clone()
	cfg.NextProtos = appendProto(cfg.NextProtos, "h2", "http/1.1")
	if getConfig := cfg.GetConfigForClient; getConfig != nil {
		cfg.GetConfigForClient = h2ConfigForClient(getConfig, *hServer.Protocols)
	}
	hServer.TLSConfig = cfg
	hServer.Addr = ""
	hServer.Handler = s.router()
	return hServer
}

// h2ConfigForClient wraps getConfig, the GetConfigForClient callback of the server TLS config, so that the configs it
// returns negotiate the protocols of the http.Server, as the server config does. http.Server only sets the
// NextProtos of its own TLSConfig, so a returned config would otherwise not negotiate HTTP/2, which gRPC requires.
// Returned configs are cloned, as they may be shared, and only their NextProtos are changed. A nil config, which
// makes crypto/tls use the server config, and errors are returned as is.
func h2ConfigForClient(
	getConfig func(*tls.ClientHelloInfo) (*tls.Config, error), protos http.Protocols,
) func(*tls.ClientHelloInfo) (*tls.Config, error) {
	return func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		cfg, err := getConfig(hello)
		if err != nil || cfg == nil {
			return cfg, err
		}
		cfg = cfg.Clone()
		cfg.NextProtos = adjustNextProtos(cfg.NextProtos, protos)
		return cfg, nil
	}
}

// adjustNextProtos returns a copy of nextProtos with "h2" and "http/1.1" added or removed according to protos, as
// http.Server does for the NextProtos of its TLSConfig.
func adjustNextProtos(nextProtos []string, protos http.Protocols) []string {
	nextProtos = slices.DeleteFunc(slices.Clone(nextProtos), func(p string) bool {
		return (p == "h2" && !protos.HTTP2()) || (p == "http/1.1" && !protos.HTTP1())
	})
	if protos.HTTP2() {
		nextProtos = appendProto(nextProtos, "h2")
	}
	if protos.HTTP1() {
		nextProtos = appendProto(nextProtos, "http/1.1")
	}
	return nextProtos
}

// appendProto appends protos to nextProtos if they are not already present.
func appendProto(nextProtos []string, protos ...string) []string {
	for _, p := range protos {
		if !slices.Contains(nextProtos, p) {
			nextProtos = append(nextProtos, p)
		}
	}
	return nextProtos
}

// router routes the incoming requests to the appropriate handler.
func (s *starter) router() http.Handler {
	// Capture these so the handler does not read s.server.server, which Stop() sets to nil, without a lock.
	gs := s.server.server
	mux := s.gwMux()
	gw := http.Handler(mux)
	if s.opts.gwMaxBody > 0 {
		gw = maxBody(mux, s.opts.gwMaxBody)
	}
	hh := s.opts.httpHandler
	if hh == nil {
		hh = http.NotFoundHandler()
	}
	tlsRequired := s.tlsCfg != nil || len(s.opts.certs) > 0

	return http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			if tlsRequired && r.TLS == nil {
				http.Error(w, "TLS required", http.StatusUpgradeRequired)
				return
			}
			if r.ProtoMajor == 2 {
				switch r.Header.Get("Content-Type") {
				case "application/grpc":
					gs.ServeHTTP(w, r)
				case "application/grpc-gateway", "application/jsonpb":
					gw.ServeHTTP(w, r)
				default:
					hh.ServeHTTP(w, r)
				}
			} else {
				switch r.Header.Get("Content-Type") {
				case "application/grpc-gateway", "application/jsonpb":
					gw.ServeHTTP(w, r)
				default:
					hh.ServeHTTP(w, r)
				}
			}
		},
	)
}

// maxBody limits the size of request bodies sent to h. The gateway decodes the JSON body in
// process, so grpc.MaxRecvMsgSize() does not protect it.
func maxBody(h http.Handler, n int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > n {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, n)
		}
		h.ServeHTTP(w, r)
	})
}
