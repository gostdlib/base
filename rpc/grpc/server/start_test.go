package grpc

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pb "github.com/gostdlib/base/errors/example/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/credentials/local"
)

func TestCheckTransport(t *testing.T) {
	t.Parallel()

	certs := []tls.Certificate{{Certificate: [][]byte{{1}}}}
	tlsCreds := credentials.NewTLS(&tls.Config{})
	tlsHTTPServer := func() *http.Server { return &http.Server{TLSConfig: &tls.Config{}} }

	tests := []struct {
		name    string
		opts    []StartOption
		wantErr bool
	}{
		{name: "Error: nothing chosen", wantErr: true},
		{name: "Error: WithTLS() with no certs", opts: []StartOption{WithTLS(nil)}, wantErr: true},
		{name: "Error: WithTransportCredentials(nil)", opts: []StartOption{WithTransportCredentials(nil)}, wantErr: true},
		{name: "Success: WithInsecure()", opts: []StartOption{WithInsecure()}},
		{name: "Success: WithTLS()", opts: []StartOption{WithTLS(certs)}},
		{name: "Success: WithTLSConfig()", opts: []StartOption{WithTLSConfig(&tls.Config{})}},
		{name: "Success: WithTLS() and WithTLSConfig()", opts: []StartOption{WithTLS(certs), WithTLSConfig(&tls.Config{})}},
		{
			name: "Success: WithHTTPServer() with a TLSConfig",
			opts: []StartOption{WithHTTP(http.NotFoundHandler()), WithHTTPServer(tlsHTTPServer())},
		},
		{name: "Success: WithTransportCredentials()", opts: []StartOption{WithTransportCredentials(tlsCreds)}},
		{
			name: "Success: WithInsecure() and server options without grpc.Creds()",
			opts: []StartOption{WithInsecure(), WithServerOptions(grpc.MaxRecvMsgSize(10))},
		},
		{name: "Error: WithInsecure() and WithTLS()", opts: []StartOption{WithInsecure(), WithTLS(certs)}, wantErr: true},
		{
			name:    "Error: WithInsecure() and WithTLSConfig()",
			opts:    []StartOption{WithInsecure(), WithTLSConfig(&tls.Config{})},
			wantErr: true,
		},
		{
			name:    "Error: WithInsecure() and WithHTTPServer() with a TLSConfig",
			opts:    []StartOption{WithInsecure(), WithHTTP(http.NotFoundHandler()), WithHTTPServer(tlsHTTPServer())},
			wantErr: true,
		},
		{
			name:    "Error: WithInsecure() and WithTransportCredentials()",
			opts:    []StartOption{WithInsecure(), WithTransportCredentials(tlsCreds)},
			wantErr: true,
		},
		{
			name:    "Error: WithTLS() and WithTransportCredentials()",
			opts:    []StartOption{WithTLS(certs), WithTransportCredentials(tlsCreds)},
			wantErr: true,
		},
		{
			name:    "Error: WithTransportCredentials() and WithHTTP()",
			opts:    []StartOption{WithTransportCredentials(tlsCreds), WithHTTP(http.NotFoundHandler())},
			wantErr: true,
		},
		{
			name:    "Error: grpc.Creds(TLS) in WithServerOptions()",
			opts:    []StartOption{WithServerOptions(grpc.Creds(tlsCreds))},
			wantErr: true,
		},
		{
			name:    "Error: WithTLS() and grpc.Creds(TLS) in WithServerOptions()",
			opts:    []StartOption{WithTLS(certs), WithServerOptions(grpc.Creds(tlsCreds))},
			wantErr: true,
		},
		{
			name: "Error: WithInsecure() and grpc.Creds(insecure) in WithServerOptions()",
			opts: []StartOption{
				WithInsecure(),
				WithServerOptions(grpc.MaxRecvMsgSize(10), grpc.Creds(insecure.NewCredentials())),
			},
			wantErr: true,
		},
	}

	for _, test := range tests {
		st := &starter{server: &Server{}, options: test.opts}
		var err error
		for _, o := range test.opts {
			if st.opts, err = o(st.opts); err != nil {
				break
			}
		}
		if err == nil {
			_, err = st.checkTransport(t.Context())
		}
		switch {
		case err == nil && test.wantErr:
			t.Errorf("TestCheckTransport(%s): got err == nil, want err != nil", test.name)
		case err != nil && !test.wantErr:
			t.Errorf("TestCheckTransport(%s): got err == %s, want err == nil", test.name, err)
		}
	}
}

// TestHasTLSDialCreds checks that hasTLSDialCreds() reports whether the WithGateway() dial options set transport
// credentials, either directly or with a bundle, that are not plaintext (the last ones set win), and that it fails
// closed: if the credentials cannot be determined, it returns an error instead of false, which would replace them.
func TestHasTLSDialCreds(t *testing.T) {
	t.Parallel()

	tlsCreds := grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{}))
	insecureCreds := grpc.WithTransportCredentials(insecure.NewCredentials())
	tlsBundle := grpc.WithCredentialsBundle(testBundle{credentials.NewTLS(&tls.Config{})})
	insecureBundle := grpc.WithCredentialsBundle(testBundle{insecure.NewCredentials()})
	secureRPC := grpc.WithPerRPCCredentials(testPerRPC{})

	tests := []struct {
		name    string
		opts    []grpc.DialOption
		want    bool
		wantErr bool
		// grpcErr is set if the error grpc.NewClient() returns for opts must be kept.
		grpcErr bool
	}{
		{name: "no options"},
		{name: "no credentials", opts: []grpc.DialOption{grpc.WithBlock(), grpc.WithUserAgent("test")}},
		{name: "insecure credentials", opts: []grpc.DialOption{insecureCreds}},
		{name: "local credentials", opts: []grpc.DialOption{grpc.WithTransportCredentials(local.NewCredentials())}},
		{name: "TLS credentials", opts: []grpc.DialOption{tlsCreds}, want: true},
		{name: "insecure then TLS credentials", opts: []grpc.DialOption{insecureCreds, tlsCreds}, want: true},
		{name: "TLS then insecure credentials", opts: []grpc.DialOption{tlsCreds, insecureCreds}},
		{
			name: "TLS credentials with other options",
			opts: []grpc.DialOption{grpc.WithBlock(), tlsCreds, grpc.WithAuthority("example.com"), grpc.WithUserAgent("test")},
			want: true,
		},
		{name: "TLS credentials bundle", opts: []grpc.DialOption{tlsBundle}, want: true},
		// grpc.NewClient() rejects these opts as is, but they work once the default TLS credentials are appended.
		{name: "no credentials with per-RPC credentials that require security", opts: []grpc.DialOption{secureRPC}},
		{
			name: "insecure credentials with per-RPC credentials that require security",
			opts: []grpc.DialOption{insecureCreds, secureRPC},
		},
		{
			name: "TLS credentials with per-RPC credentials that require security",
			opts: []grpc.DialOption{tlsCreds, secureRPC},
			want: true,
		},
		{
			name: "TLS credentials bundle with per-RPC credentials that require security",
			opts: []grpc.DialOption{tlsBundle, secureRPC},
			want: true,
		},
		// A bundle cannot be used with other transport credentials, so plaintext ones in a bundle cannot be replaced.
		{name: "Error: insecure credentials bundle", opts: []grpc.DialOption{insecureBundle}, wantErr: true},
		{
			name:    "Error: insecure credentials bundle with per-RPC credentials that require security",
			opts:    []grpc.DialOption{insecureBundle, secureRPC},
			wantErr: true,
		},
		// grpc.NewClient() errors for these opts must be returned.
		{
			name:    "Error: credentials bundle and TLS credentials",
			opts:    []grpc.DialOption{tlsBundle, tlsCreds},
			wantErr: true,
			grpcErr: true,
		},
		{
			name:    "Error: credentials bundle and insecure credentials",
			opts:    []grpc.DialOption{insecureCreds, tlsBundle},
			wantErr: true,
			grpcErr: true,
		},
		{
			name:    "Error: credentials bundle without transport credentials",
			opts:    []grpc.DialOption{grpc.WithCredentialsBundle(testBundle{})},
			wantErr: true,
			grpcErr: true,
		},
		{
			name:    "Error: invalid default service config",
			opts:    []grpc.DialOption{tlsCreds, grpc.WithDefaultServiceConfig("not JSON")},
			wantErr: true,
			grpcErr: true,
		},
		// The credentials cannot be determined, but the default TLS credentials, which have no server name, would
		// make these opts valid and replace credentials that verify the server.
		{
			name: "Error: TLS credentials with a server name that conflicts with WithAuthority()",
			opts: []grpc.DialOption{
				grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{ServerName: "a.example"})),
				grpc.WithAuthority("b.example"),
			},
			wantErr: true,
			grpcErr: true,
		},
	}

	for _, test := range tests {
		// Spare capacity checks that the caller's slice is not written to.
		opts := make([]grpc.DialOption, len(test.opts), len(test.opts)+4)
		copy(opts, test.opts)

		got, err := hasTLSDialCreds(opts)
		switch {
		case err == nil && test.wantErr:
			t.Errorf("TestHasTLSDialCreds(%s): got err == nil, want err != nil", test.name)
		case err != nil && !test.wantErr:
			t.Errorf("TestHasTLSDialCreds(%s): got err == %s, want err == nil", test.name, err)
		case err != nil && test.grpcErr:
			cc, grpcErr := grpc.NewClient("passthrough:///test", test.opts...)
			if grpcErr == nil {
				cc.Close()
				t.Fatalf("TestHasTLSDialCreds(%s): grpc.NewClient() accepted the opts, the test is invalid", test.name)
			}
			if !strings.Contains(err.Error(), grpcErr.Error()) {
				t.Errorf("TestHasTLSDialCreds(%s): got err == %s, want it to contain %q", test.name, err, grpcErr)
			}
		case got != test.want:
			t.Errorf("TestHasTLSDialCreds(%s): got %v, want %v", test.name, got, test.want)
		}
		for _, o := range opts[len(opts):cap(opts)] {
			if o != nil {
				t.Errorf("TestHasTLSDialCreds(%s): the caller's slice was written to", test.name)
				break
			}
		}
	}
}

// testBundle is a credentials.Bundle that only has transport credentials.
type testBundle struct {
	creds credentials.TransportCredentials
}

func (b testBundle) TransportCredentials() credentials.TransportCredentials { return b.creds }
func (b testBundle) PerRPCCredentials() credentials.PerRPCCredentials       { return nil }
func (b testBundle) NewWithMode(string) (credentials.Bundle, error)         { return b, nil }

// testPerRPC is a credentials.PerRPCCredentials that requires transport security.
type testPerRPC struct{}

func (testPerRPC) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return nil, nil
}
func (testPerRPC) RequireTransportSecurity() bool { return true }

func TestRouterTLSRejectionReturns(t *testing.T) {
	t.Parallel()

	// Create a starter with TLS certs configured and an httpHandler that would
	// panic if reached after TLS rejection.
	s := &starter{
		server: &Server{},
		opts: startOptions{
			certs: []tls.Certificate{{}},
			httpHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("TestRouterTLSRejectionReturns: httpHandler was called after TLS rejection, want early return")
			}),
		},
	}

	handler := s.router()

	// Send a non-TLS request (r.TLS == nil) to a server that requires TLS.
	req := httptest.NewRequest("GET", "/", nil)
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusUpgradeRequired {
		t.Errorf("TestRouterTLSRejectionReturns: got status %d, want %d", rec.Code, http.StatusUpgradeRequired)
	}
}

func TestListenGRPCOnlyNilsServerAfterStop(t *testing.T) {
	t.Parallel()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("TestListenGRPCOnlyNilsServerAfterStop: failed to listen: %s", err)
	}

	srv := &Server{
		server: grpc.NewServer(),
	}

	st := &starter{
		server: srv,
		lis:    lis,
	}

	_, err = st.listenGRPCOnly(t.Context())
	if err != nil {
		t.Fatalf("TestListenGRPCOnlyNilsServerAfterStop: got err == %s, want err == nil", err)
	}

	// Stop the gRPC server so the goroutine completes.
	srv.server.GracefulStop()

	// Wait for the done channel to close, indicating the goroutine has finished.
	select {
	case <-srv.done:
	case <-time.After(5 * time.Second):
		t.Fatalf("TestListenGRPCOnlyNilsServerAfterStop: timed out waiting for done channel")
	}

	// After the goroutine completes, server.server should be nil.
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.server != nil {
		t.Errorf("TestListenGRPCOnlyNilsServerAfterStop: got server.server != nil, want nil after shutdown")
	}
}

// TestRestart checks that Start() after Stop() works when the serving goroutine of the first Start() only finishes
// after the second Start(). That goroutine must not change the state of the new server.
func TestRestart(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		opts []StartOption
	}{
		{name: "gRPC only"},
		{name: "HTTP", opts: []StartOption{WithHTTP(http.NotFoundHandler())}},
	}

	for _, test := range tests {
		srv := &Server{}
		srv.RegisterService(&pb.Hello_ServiceDesc, pb.UnimplementedHelloServer{})
		start := func() {
			lis, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			if err := srv.Start(t.Context(), lis, append([]StartOption{WithInsecure()}, test.opts...)...); err != nil {
				t.Fatalf("TestRestart(%s): Start(): got err == %s, want err == nil", test.name, err)
			}
		}

		start()
		// Fill the done channel so the serving goroutine blocks when it sends its result, as if it was not scheduled.
		srv.mu.Lock()
		done1 := srv.done
		done1 <- errors.New("filler")
		srv.mu.Unlock()

		if err := srv.Stop(t.Context(), true); err != nil {
			t.Fatalf("TestRestart(%s): first Stop(): got err == %s, want err == nil", test.name, err)
		}
		start()

		timeout := time.After(10 * time.Second)
	drain:
		for {
			select {
			case _, ok := <-done1:
				if !ok {
					break drain
				}
			case <-timeout:
				t.Fatalf("TestRestart(%s): the first serving goroutine did not close its done channel", test.name)
			}
		}

		srv.mu.Lock()
		started := srv.server != nil
		srv.mu.Unlock()
		if !started {
			t.Errorf("TestRestart(%s): the first serving goroutine marked the new server as stopped", test.name)
		}
		if err := srv.Stop(t.Context(), true); err != nil {
			t.Errorf("TestRestart(%s): second Stop(): got err == %s, want err == nil", test.name, err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		if err := srv.Wait(ctx); err != nil {
			t.Errorf("TestRestart(%s): Wait(): got err == %s, want err == nil", test.name, err)
		}
		cancel()
	}
}

// TestServeAfterRestart checks that a serving goroutine that returns after Stop() and a new Start() leaves the
// new server's state alone, and that one returning without Stop() marks its server as stopped before Wait() returns.
func TestServeAfterRestart(t *testing.T) {
	t.Parallel()

	srv := &Server{}
	serve := func(err error) (*grpc.Server, chan struct{}) {
		release := make(chan struct{})
		srv.mu.Lock()
		defer srv.mu.Unlock()
		srv.server = grpc.NewServer()
		(&starter{server: srv}).serve(func() error {
			<-release
			return err
		})
		return srv.server, release
	}

	_, release1 := serve(errors.New("first serve"))
	srv.mu.Lock()
	done1 := srv.done
	srv.mu.Unlock()
	if err := srv.Stop(t.Context(), true); err != nil {
		t.Fatalf("TestServeAfterRestart: Stop(): got err == %s, want err == nil", err)
	}
	errSecond := errors.New("second serve")
	gs2, release2 := serve(errSecond)

	close(release1)
	for range done1 {
	}
	srv.mu.Lock()
	if srv.server != gs2 {
		t.Errorf("TestServeAfterRestart: the first serving goroutine changed the server, want it unchanged")
	}
	srv.mu.Unlock()

	close(release2)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := srv.Wait(ctx); err != errSecond {
		t.Fatalf("TestServeAfterRestart: Wait(): got err == %v, want the second serve error", err)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.server != nil {
		t.Errorf("TestServeAfterRestart: got server != nil after serve returned, want nil")
	}
}

// TestServeClosedHTTPServer checks that Wait() returns an error when an http.Server passed to WithHTTPServer() was
// already shut down, instead of nil as after Stop(), as nothing is being served.
func TestServeClosedHTTPServer(t *testing.T) {
	t.Parallel()

	hs := &http.Server{}
	hs.Close()
	srv := &Server{}
	srv.RegisterService(&pb.Hello_ServiceDesc, pb.UnimplementedHelloServer{})
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	err = srv.Start(t.Context(), lis, WithInsecure(), WithHTTP(http.NotFoundHandler()), WithHTTPServer(hs))
	if err != nil {
		t.Fatalf("TestServeClosedHTTPServer: Start(): got err == %s, want err == nil", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := srv.Wait(ctx); !errors.Is(err, http.ErrServerClosed) {
		t.Errorf("TestServeClosedHTTPServer: Wait(): got err == %v, want http.ErrServerClosed", err)
	}
}
