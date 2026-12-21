package etoe

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	grpcContext "github.com/gostdlib/base/context/grpc"
	"github.com/gostdlib/base/errors"
	pb "github.com/gostdlib/base/errors/example/proto"
	goinit "github.com/gostdlib/base/init"
	grpc "github.com/gostdlib/base/rpc/grpc/server"
	tlog "github.com/gostdlib/base/telemetry/log"
	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
	grpclib "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
)

var initArgs = goinit.InitArgs{
	Meta: goinit.Meta{
		Service: "base/rpc/grpc/server/testing/etoe",
		Build:   "test",
	},
}

func init() {
	goinit.Service(initArgs)
}

type helloService struct {
	pb.UnimplementedHelloServer
}

func (s *helloService) Hello(ctx context.Context, req *pb.HelloReq) (*pb.HelloResp, error) {
	if req.Name == "" {
		return nil, errors.E(ctx, Category(codes.Internal), nil, fmt.Errorf("name is empty"))
	}
	return &pb.HelloResp{Msg: fmt.Sprintf("Hello, %s!", req.Name)}, nil
}

type restClient struct {
	endpoint string
	client   *http.Client
	useTLS   bool
}

func newREST(endpoint string, useTLS bool) *restClient {
	tlsconf := &tls.Config{InsecureSkipVerify: true}

	client := &http.Client{}
	if useTLS {
		transport := &http.Transport{
			TLSClientConfig: tlsconf,
		}
		client.Transport = transport
	}
	return &restClient{
		endpoint: endpoint,
		client:   client,
		useTLS:   useTLS,
	}
}

func (r *restClient) close() {
	r.client.CloseIdleConnections()
}

func (r *restClient) restGRPCCall(ctx context.Context, req *pb.HelloReq) (*pb.HelloResp, error) {
	if req == nil {
		return nil, fmt.Errorf("req is nil")
	}

	scheme := "http"
	if r.useTLS {
		scheme = "https"
	}

	u := url.URL{
		Scheme: scheme,
		Host:   r.endpoint,
		Path:   "/api/v1/hello",
	}

	b, _ := protojson.Marshal(req)
	hreq := &http.Request{
		Method: "POST",
		URL:    &u,
		Header: http.Header{"Content-Type": []string{"application/grpc-gateway"}},
		Body:   io.NopCloser(bytes.NewReader(b)),
	}

	hresp, err := r.client.Do(hreq)
	if err != nil {
		return nil, err
	}
	defer hresp.Body.Close()

	if hresp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code: %d", hresp.StatusCode)
	}

	b, _ = io.ReadAll(hresp.Body)

	var resp pb.HelloResp
	if err := protojson.Unmarshal(b, &resp); err != nil {
		return nil, err
	}

	return &resp, nil
}

// Category represents the category of the error.
type Category uint32

// Category returns the error category as a string.
func (c Category) Category() string {
	return codes.Code(c).String()
}

func errConverter(ctx context.Context, err errors.Error, md grpcContext.Metadata) (*status.Status, error) {
	if n, ok := err.Category.(Category); ok {
		return status.New(codes.Code(n), err.Error()), nil
	}
	return status.New(codes.Unknown, err.Error()), nil
}

func TestMostOptions(t *testing.T) {
	cert, err := generateSelfSignedCert()
	if err != nil {
		panic(err)
	}

	tests := []struct {
		name     string
		tlsCerts tls.Certificate
	}{
		{
			name: "insecure",
		},
		{
			name:     "secure",
			tlsCerts: cert,
		},
	}

	for _, test := range tests {
		server, err := grpc.New()
		if err != nil {
			t.Fatal(err)
		}

		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			panic(err)
		}

		server.RegisterService(&pb.Hello_ServiceDesc, &helloService{})

		opts := []grpc.StartOption{
			grpc.WithGateway(pb.RegisterHelloHandlerFromEndpoint, grpclib.WithTransportCredentials(insecure.NewCredentials())),
			grpc.WithHTTPServer(&http.Server{}),
			grpc.WithHTTP(handleHelloWorld{}),
			grpc.WithErrConverter(errConverter),
			//grpc.WithHealth(hs),
			grpc.WithServerOptions(grpclib.MaxConcurrentStreams(10)),
		}
		if test.tlsCerts.Certificate != nil {
			opts = append(opts, grpc.WithTLS([]tls.Certificate{test.tlsCerts}))
		} else {
			opts = append(opts, grpc.WithInsecure())
		}

		err = server.Start(
			context.Background(),
			lis,
			opts...,
		)
		if err != nil {
			t.Fatalf("TestMostOptions(%s): %s", test.name, err)
		}
		defer server.Stop(context.Background(), false)

		time.Sleep(1 * time.Second) // Wait for server startup

		gDialOpt := []grpclib.DialOption{grpclib.WithBlock()}
		if test.tlsCerts.Certificate == nil {
			gDialOpt = append(gDialOpt, grpclib.WithInsecure())
		} else {
			tlsconf := &tls.Config{InsecureSkipVerify: true}
			creds := credentials.NewTLS(tlsconf)
			gDialOpt = append(gDialOpt, grpclib.WithTransportCredentials(creds))
		}
		log.Println("dial grpc")
		clientConn, err := grpclib.NewClient(lis.Addr().String(), gDialOpt...)
		if err != nil {
			panic(err)
		}

		// Test GRPC.
		client := pb.NewHelloClient(clientConn)

		resp, err := client.Hello(context.Background(), &pb.HelloReq{Name: "John"})
		if err != nil {
			t.Fatalf("TestMostOptions(%s)(grpc call): %s", test.name, err)
		}
		if resp.Msg != "Hello, John!" {
			t.Fatalf("TestMostOptions(%s)(grpc call): expected %q, got %q", "Hello, John!", test.name, resp.Msg)
		}

		// Test err conversion works.
		resp, err = client.Hello(context.Background(), &pb.HelloReq{})
		if err == nil {
			t.Fatalf("TestMostOptions(%s)(grpc call): expected err, got nil", test.name)
		}
		if status.Code(err) != codes.Internal {
			t.Fatalf("TestMostOptions(%s)(grpc call): want err code %v, got %v", test.name, codes.Internal, status.Code(err))
		}

		// Test GRPC Gateway.
		log.Println("dial rest")
		rest := newREST(lis.Addr().String(), test.tlsCerts.Certificate != nil)
		defer rest.close()

		resp, err = rest.restGRPCCall(context.Background(), &pb.HelloReq{Name: "John"})
		if err != nil {
			t.Fatalf("TestMostOptions(%s)(rest call): %s", test.name, err)
		}

		if resp.Msg != "Hello, John!" {
			t.Fatalf("TestMostOptions(%s)(rest call): expected %q, got %q", "Hello, John!", test.name, resp.Msg)
		}

		// Test HTTP.
		log.Println("dial http")
		hClient := &http.Client{}
		scheme := "http"
		if test.tlsCerts.Certificate != nil {
			scheme = "https"
			hClient.Transport = &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
			}
		}
		req, err := http.NewRequest("GET", fmt.Sprintf("%s://%s", scheme, lis.Addr().String()), nil)
		if err != nil {
			t.Fatalf("TestMostOptions(%s)(http call): %s", test.name, err)
		}
		hResp, err := hClient.Do(req)
		if err != nil {
			t.Fatalf("TestMostOptions(%s)(http call): %s", test.name, err)
		}
		defer hResp.Body.Close()
		b, _ := io.ReadAll(hResp.Body)
		if string(b) != "Hello, World!" {
			t.Fatalf("TestMostOptions(%s)(http call): expected %q, got %q", "Hello, World!", test.name, string(b))
		}
	}
}

// TestTransportSecurity checks that the transport security chosen with the Start() options is what is used on the
// wire. Prior to this, WithTLS() was ignored in gRPC only mode and the server served plaintext.
func TestTransportSecurity(t *testing.T) {
	cert, err := generateSelfSignedCert()
	if err != nil {
		t.Fatal(err)
	}
	certs := []tls.Certificate{cert}
	httpMode := grpc.WithHTTP(handleHelloWorld{})
	tlsCreds := credentials.NewTLS(&tls.Config{Certificates: certs})
	tlsHTTPServer := &http.Server{TLSConfig: &tls.Config{Certificates: certs}}

	tests := []struct {
		name    string
		opts    []grpc.StartOption
		wantTLS bool
	}{
		{name: "gRPC only: WithTLS()", opts: []grpc.StartOption{grpc.WithTLS(certs)}, wantTLS: true},
		{
			name:    "gRPC only: WithTLSConfig()",
			opts:    []grpc.StartOption{grpc.WithTLSConfig(&tls.Config{Certificates: certs})},
			wantTLS: true,
		},
		{
			name:    "gRPC only: WithTransportCredentials()",
			opts:    []grpc.StartOption{grpc.WithTransportCredentials(tlsCreds)},
			wantTLS: true,
		},
		{name: "gRPC only: WithInsecure()", opts: []grpc.StartOption{grpc.WithInsecure()}},
		{name: "HTTP: WithTLS()", opts: []grpc.StartOption{httpMode, grpc.WithTLS(certs)}, wantTLS: true},
		{
			name:    "HTTP: WithHTTPServer() with a TLSConfig",
			opts:    []grpc.StartOption{httpMode, grpc.WithHTTPServer(tlsHTTPServer)},
			wantTLS: true,
		},
		{name: "HTTP: WithInsecure()", opts: []grpc.StartOption{httpMode, grpc.WithInsecure()}},
	}

	plaintext := insecure.NewCredentials()
	tlsClient := credentials.NewTLS(&tls.Config{InsecureSkipVerify: true})

	for _, test := range tests {
		server, err := grpc.New()
		if err != nil {
			t.Fatal(err)
		}
		server.RegisterService(&pb.Hello_ServiceDesc, &helloService{})

		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		if err := server.Start(context.Background(), lis, test.opts...); err != nil {
			t.Errorf("TestTransportSecurity(%s): Start(): %s", test.name, err)
			continue
		}

		addr := lis.Addr().String()
		plainErr := helloCall(addr, plaintext)
		tlsErr := helloCall(addr, tlsClient)
		server.Stop(context.Background(), true)

		if test.wantTLS {
			if plainErr == nil {
				t.Errorf("TestTransportSecurity(%s): plaintext call succeeded, want it to fail", test.name)
			}
			if tlsErr != nil {
				t.Errorf("TestTransportSecurity(%s): TLS call: got err == %s, want err == nil", test.name, tlsErr)
			}
			continue
		}
		if plainErr != nil {
			t.Errorf("TestTransportSecurity(%s): plaintext call: got err == %s, want err == nil", test.name, plainErr)
		}
		if tlsErr == nil {
			t.Errorf("TestTransportSecurity(%s): TLS call succeeded, want it to fail", test.name)
		}
	}
}

// TestServerTLSConfig checks that the server TLS config is used as given, so client certificate (mTLS) and minimum
// version requirements are enforced. Prior to this, in HTTP mode the TLSConfig of the http.Server passed to
// WithHTTPServer() was replaced with one that only had the certificates, so these requirements were silently dropped.
func TestServerTLSConfig(t *testing.T) {
	serverCert, err := generateSelfSignedCert()
	if err != nil {
		t.Fatal(err)
	}
	clientCert, err := generateClientCert()
	if err != nil {
		t.Fatal(err)
	}
	serverCerts := []tls.Certificate{serverCert}
	clientCerts := []tls.Certificate{clientCert}
	clientCAs := x509.NewCertPool()
	clientCAs.AddCert(clientCert.Leaf)

	// mtlsConfig returns a server config that requires TLS 1.3 and a client certificate from clientCAs.
	mtlsConfig := func(certs []tls.Certificate) *tls.Config {
		return &tls.Config{
			Certificates: certs,
			ClientAuth:   tls.RequireAndVerifyClientCert,
			ClientCAs:    clientCAs,
			MinVersion:   tls.VersionTLS13,
		}
	}
	httpMode := grpc.WithHTTP(handleHelloWorld{})
	// The gateway dials the gRPC server, so it must also present a client certificate.
	gwCreds := credentials.NewTLS(&tls.Config{InsecureSkipVerify: true, Certificates: clientCerts})
	gateway := grpc.WithGateway(pb.RegisterHelloHandlerFromEndpoint, grpclib.WithTransportCredentials(gwCreds))

	tests := []struct {
		name     string
		opts     []grpc.StartOption
		httpMode bool
	}{
		{
			name: "HTTP: WithTLS() and WithHTTPServer() with a TLSConfig",
			opts: []grpc.StartOption{
				httpMode,
				gateway,
				grpc.WithTLS(serverCerts),
				grpc.WithHTTPServer(&http.Server{TLSConfig: mtlsConfig(nil)}),
			},
			httpMode: true,
		},
		{
			name: "HTTP: WithHTTPServer() with a TLSConfig",
			opts: []grpc.StartOption{
				httpMode,
				gateway,
				grpc.WithHTTPServer(&http.Server{TLSConfig: mtlsConfig(serverCerts)}),
			},
			httpMode: true,
		},
		{
			name:     "HTTP: WithTLSConfig()",
			opts:     []grpc.StartOption{httpMode, gateway, grpc.WithTLSConfig(mtlsConfig(serverCerts))},
			httpMode: true,
		},
		{
			name: "gRPC only: WithTLSConfig()",
			opts: []grpc.StartOption{grpc.WithTLSConfig(mtlsConfig(serverCerts))},
		},
	}

	clients := []struct {
		name    string
		cfg     *tls.Config
		wantErr bool
	}{
		{
			name:    "no client certificate",
			cfg:     &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13},
			wantErr: true,
		},
		{
			name:    "TLS 1.2",
			cfg:     &tls.Config{InsecureSkipVerify: true, Certificates: clientCerts, MaxVersion: tls.VersionTLS12},
			wantErr: true,
		},
		{
			name: "valid client certificate",
			cfg:  &tls.Config{InsecureSkipVerify: true, Certificates: clientCerts},
		},
	}

	calls := []struct {
		name string
		call func(addr string, cfg *tls.Config) error
	}{
		{name: "gRPC", call: func(addr string, cfg *tls.Config) error { return helloCall(addr, credentials.NewTLS(cfg)) }},
		{name: "gateway", call: restHelloCall},
		{name: "HTTP", call: httpHelloCall},
	}

	for _, test := range tests {
		server, err := grpc.New()
		if err != nil {
			t.Fatal(err)
		}
		server.RegisterService(&pb.Hello_ServiceDesc, &helloService{})

		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		if err := server.Start(context.Background(), lis, test.opts...); err != nil {
			t.Errorf("TestServerTLSConfig(%s): Start(): %s", test.name, err)
			continue
		}

		addr := lis.Addr().String()
		testCalls := calls
		if !test.httpMode {
			testCalls = calls[:1]
		}
		for _, client := range clients {
			for _, c := range testCalls {
				name := fmt.Sprintf("%s)(%s)(%s", test.name, client.name, c.name)
				err := c.call(addr, client.cfg)
				switch {
				case client.wantErr && err == nil:
					t.Errorf("TestServerTLSConfig(%s): call succeeded, want it to fail", name)
				case !client.wantErr && err != nil:
					t.Errorf("TestServerTLSConfig(%s): got err == %s, want err == nil", name, err)
				}
			}
		}
		server.Stop(context.Background(), true)
	}
}

// helloCall makes a single Hello RPC to addr using creds.
func helloCall(addr string, creds credentials.TransportCredentials) error {
	conn, err := grpclib.NewClient(addr, grpclib.WithTransportCredentials(creds))
	if err != nil {
		return err
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = pb.NewHelloClient(conn).Hello(ctx, &pb.HelloReq{Name: "John"})
	return err
}

// countingHello is a Hello service that counts its calls.
type countingHello struct {
	pb.UnimplementedHelloServer
	calls atomic.Int64
}

func (s *countingHello) Hello(ctx context.Context, req *pb.HelloReq) (*pb.HelloResp, error) {
	s.calls.Add(1)
	return &pb.HelloResp{Msg: "Hello"}, nil
}

// TestGatewayMaxBody checks that request bodies sent to the gateway are limited. The gateway decodes the JSON body in
// process, before the gRPC message size limit applies, so prior to this there was no limit on the memory a request used.
func TestGatewayMaxBody(t *testing.T) {
	limit := func(n int64) []grpc.StartOption { return []grpc.StartOption{grpc.WithGatewayMaxBodyBytes(n)} }
	gateway := grpc.WithGateway(
		pb.RegisterHelloHandlerFromEndpoint,
		grpclib.WithTransportCredentials(insecure.NewCredentials()),
	)

	tests := []struct {
		name       string
		opts       []grpc.StartOption
		nameLen    int
		chunked    bool
		wantStatus int
	}{
		{name: "Success: body under the limit", opts: limit(1 << 10), nameLen: 100, wantStatus: http.StatusOK},
		{
			name:       "Error: Content-Length over the limit",
			opts:       limit(1 << 10),
			nameLen:    2 << 10,
			wantStatus: http.StatusRequestEntityTooLarge,
		},
		{
			name:       "Error: chunked body over the limit",
			opts:       limit(1 << 10),
			nameLen:    2 << 10,
			chunked:    true,
			wantStatus: http.StatusBadRequest,
		},
		{name: "Error: body over the 8 MiB default", nameLen: 9 << 20, wantStatus: http.StatusRequestEntityTooLarge},
		{
			name:       "Success: n <= 0 removes the limit",
			opts:       append(limit(0), grpc.WithServerOptions(grpclib.MaxRecvMsgSize(16<<20))),
			nameLen:    9 << 20,
			wantStatus: http.StatusOK,
		},
	}

	for _, test := range tests {
		server, err := grpc.New()
		if err != nil {
			t.Fatal(err)
		}
		svc := &countingHello{}
		server.RegisterService(&pb.Hello_ServiceDesc, svc)

		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		opts := append([]grpc.StartOption{gateway, grpc.WithHTTP(handleHelloWorld{}), grpc.WithInsecure()}, test.opts...)
		if err := server.Start(context.Background(), lis, opts...); err != nil {
			t.Errorf("TestGatewayMaxBody(%s): Start(): %s", test.name, err)
			continue
		}

		body, err := protojson.Marshal(&pb.HelloReq{Name: strings.Repeat("a", test.nameLen)})
		if err != nil {
			t.Fatal(err)
		}
		code, err := gatewayPost(lis.Addr().String(), body, test.chunked)
		server.Stop(context.Background(), true)

		switch {
		case err != nil:
			t.Errorf("TestGatewayMaxBody(%s): got err == %s, want err == nil", test.name, err)
			continue
		case code != test.wantStatus:
			t.Errorf("TestGatewayMaxBody(%s): got status %d, want %d", test.name, code, test.wantStatus)
		}
		var wantCalls int64
		if test.wantStatus == http.StatusOK {
			wantCalls = 1
		}
		if got := svc.calls.Load(); got != wantCalls {
			t.Errorf("TestGatewayMaxBody(%s): got %d calls to the service, want %d", test.name, got, wantCalls)
		}
	}
}

// gatewayPost sends body to the Hello gateway endpoint at addr and returns the status code. If chunked, the body is
// sent without a Content-Length.
func gatewayPost(addr string, body []byte, chunked bool) (int, error) {
	var r io.Reader = bytes.NewReader(body)
	if chunked {
		r = io.MultiReader(r) // http.NewRequest() cannot get the length of this.
	}
	req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/api/v1/hello", r)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/grpc-gateway")

	client := &http.Client{Timeout: 10 * time.Second}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

// failingHello is a Hello service that always returns an error.
type failingHello struct {
	pb.UnimplementedHelloServer
}

func (s *failingHello) Hello(ctx context.Context, req *pb.HelloReq) (*pb.HelloResp, error) {
	return nil, errors.E(ctx, Category(codes.Internal), nil, fmt.Errorf("failed"))
}

// syncBuffer is a bytes.Buffer that is safe for concurrent use.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestRequestLogConverter checks that WithRequestLogConverter() sets how the request of a failed RPC is logged.
func TestRequestLogConverter(t *testing.T) {
	// Do not do t.Parallel(), this replaces the default logger.

	prev := tlog.Default()
	t.Cleanup(func() { tlog.Set(prev) })

	custom := func(ctx context.Context, v any) string { return "custom-request" }
	tests := []struct {
		name string
		opts []grpc.StartOption
		// want is the request text that should be logged once. If empty, no request should be logged.
		want string
	}{
		{name: "Success: default converter", want: "log-me"},
		{
			name: "Success: custom converter",
			opts: []grpc.StartOption{grpc.WithRequestLogConverter(custom)},
			want: "custom-request",
		},
		{name: "Success: nil disables request logging", opts: []grpc.StartOption{grpc.WithRequestLogConverter(nil)}},
	}

	for _, test := range tests {
		server, err := grpc.New()
		if err != nil {
			t.Fatal(err)
		}
		server.RegisterService(&pb.Hello_ServiceDesc, &failingHello{})

		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		opts := append([]grpc.StartOption{grpc.WithInsecure()}, test.opts...)
		if err := server.Start(context.Background(), lis, opts...); err != nil {
			t.Errorf("TestRequestLogConverter(%s): Start(): %s", test.name, err)
			continue
		}

		buff := &syncBuffer{}
		tlog.Set(slog.New(slog.NewJSONHandler(buff, nil)))
		callErr := func() error {
			conn, err := grpclib.NewClient(lis.Addr().String(), grpclib.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				return err
			}
			defer conn.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err = pb.NewHelloClient(conn).Hello(ctx, &pb.HelloReq{Name: "log-me"})
			return err
		}()
		server.Stop(context.Background(), true)
		got := buff.String()

		if callErr == nil {
			t.Errorf("TestRequestLogConverter(%s): got err == nil, want err != nil", test.name)
		}
		wantRequests := 0
		if test.want != "" {
			wantRequests = 1
		}
		if n := strings.Count(got, `"Request":`); n != wantRequests {
			t.Errorf(
				"TestRequestLogConverter(%s): got %d Request attributes in %s, want %d",
				test.name, n, got, wantRequests,
			)
		}
		if test.want != "" && !strings.Contains(got, test.want) {
			t.Errorf(
				"TestRequestLogConverter(%s): got %s, want the logged request to contain %q",
				test.name, got, test.want,
			)
		}
		if test.want == "" && strings.Contains(got, "log-me") {
			t.Errorf("TestRequestLogConverter(%s): got %s, want the request not logged", test.name, got)
		}
	}
}

// restHelloCall makes a single Hello call through the gateway at addr over HTTPS using cfg.
func restHelloCall(addr string, cfg *tls.Config) error {
	rest := &restClient{
		endpoint: addr,
		client:   &http.Client{Transport: &http.Transport{TLSClientConfig: cfg.Clone()}, Timeout: 5 * time.Second},
		useTLS:   true,
	}
	defer rest.close()

	_, err := rest.restGRPCCall(context.Background(), &pb.HelloReq{Name: "John"})
	return err
}

// httpHelloCall makes a single request to the handleHelloWorld handler at addr over HTTPS using cfg.
func httpHelloCall(addr string, cfg *tls.Config) error {
	_, err := httpsPeerCert(addr, cfg)
	return err
}

type handleHelloWorld struct {
}

func (h handleHelloWorld) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Write([]byte("Hello, World!"))
}

// panicHello is a Hello service that panics when the name is "panic".
type panicHello struct {
	pb.UnimplementedHelloServer
}

func (s *panicHello) Hello(ctx context.Context, req *pb.HelloReq) (*pb.HelloResp, error) {
	if req.Name == "panic" {
		panic("handler panic with secret=hunter2")
	}
	return &pb.HelloResp{Msg: "Hello"}, nil
}

// TestHandlerPanic checks that a panic in a handler is returned to the client as codes.Internal without the panic
// text, and that the server keeps serving. Prior to this, a panic crashed the process.
func TestHandlerPanic(t *testing.T) {
	gateway := grpc.WithGateway(
		pb.RegisterHelloHandlerFromEndpoint,
		grpclib.WithTransportCredentials(insecure.NewCredentials()),
	)
	tests := []struct {
		name string
		opts []grpc.StartOption
		rest bool
	}{
		{name: "gRPC only"},
		{name: "gRPC with HTTP", opts: []grpc.StartOption{grpc.WithHTTP(handleHelloWorld{})}},
		{name: "gateway", opts: []grpc.StartOption{gateway}, rest: true},
	}

	for _, test := range tests {
		server, err := grpc.New()
		if err != nil {
			t.Fatal(err)
		}
		server.RegisterService(&pb.Hello_ServiceDesc, &panicHello{})
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		if err := server.Start(context.Background(), lis, append(test.opts, grpc.WithInsecure())...); err != nil {
			t.Fatalf("TestHandlerPanic(%s): Start(): %s", test.name, err)
		}

		for _, name := range []string{"panic", "after panic"} {
			var err error
			code, body := http.StatusOK, ""
			if test.rest {
				code, body, err = gatewayHello(lis.Addr().String(), name, nil)
			} else {
				err = helloNameCall(context.Background(), lis.Addr().String(), name)
			}

			switch {
			case name != "panic":
				if err != nil || code != http.StatusOK {
					t.Errorf("TestHandlerPanic(%s): call after the panic: got err == %v, status %d, want success",
						test.name, err, code)
				}
			case test.rest:
				if err != nil || code != http.StatusInternalServerError || strings.Contains(body, "hunter2") {
					t.Errorf("TestHandlerPanic(%s): got err == %v, status %d, body %q, want 500 without the panic text",
						test.name, err, code, body)
				}
			case status.Code(err) != codes.Internal || strings.Contains(err.Error(), "hunter2"):
				t.Errorf("TestHandlerPanic(%s): got err == %v, want codes.Internal without the panic text", test.name, err)
			}
		}
		server.Stop(context.Background(), true)
	}
}

// helloNameCall makes a single Hello RPC with name to addr without TLS.
func helloNameCall(ctx context.Context, addr string, name string) error {
	conn, err := grpclib.NewClient(addr, grpclib.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err = pb.NewHelloClient(conn).Hello(ctx, &pb.HelloReq{Name: name})
	return err
}

// TestGatewayWithoutHTTP checks that, with a gateway and no WithHTTP() handler, other HTTP requests get a 404.
// Prior to this, they called a nil handler, which panicked.
func TestGatewayWithoutHTTP(t *testing.T) {
	server, err := grpc.New()
	if err != nil {
		t.Fatal(err)
	}
	server.RegisterService(&pb.Hello_ServiceDesc, &helloService{})
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gateway := grpc.WithGateway(
		pb.RegisterHelloHandlerFromEndpoint,
		grpclib.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err := server.Start(context.Background(), lis, gateway, grpc.WithInsecure()); err != nil {
		t.Fatalf("TestGatewayWithoutHTTP: Start(): %s", err)
	}
	defer server.Stop(context.Background(), true)

	client := &http.Client{Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	resp, err := client.Get("http://" + lis.Addr().String() + "/")
	if err != nil {
		t.Fatalf("TestGatewayWithoutHTTP: got err == %s, want err == nil", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("TestGatewayWithoutHTTP: got status %d, want %d", resp.StatusCode, http.StatusNotFound)
	}

	rest := newREST(lis.Addr().String(), false)
	defer rest.close()
	if _, err := rest.restGRPCCall(context.Background(), &pb.HelloReq{Name: "John"}); err != nil {
		t.Errorf("TestGatewayWithoutHTTP: gateway call: got err == %s, want err == nil", err)
	}
}

// TestStopHTTP checks that Stop() stops the http.Server used by WithHTTP(), closing its listener and connections.
// Prior to this, Stop() only stopped the gRPC server and HTTP kept being served.
func TestStopHTTP(t *testing.T) {
	for _, forced := range []bool{true, false} {
		server, err := grpc.New()
		if err != nil {
			t.Fatal(err)
		}
		server.RegisterService(&pb.Hello_ServiceDesc, &helloService{})
		if err := server.Stop(context.Background(), forced); err == nil {
			t.Errorf("TestStopHTTP(forced=%v): Stop() before Start(): got err == nil, want err != nil", forced)
		}
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		err = server.Start(context.Background(), lis, grpc.WithHTTP(handleHelloWorld{}), grpc.WithInsecure())
		if err != nil {
			t.Fatalf("TestStopHTTP(forced=%v): Start(): %s", forced, err)
		}
		addr := lis.Addr().String()

		// Keep an HTTP/1.1 connection open across Stop().
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		br := bufio.NewReader(conn)
		get := func() error {
			if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: test\r\n\r\n"); err != nil {
				return err
			}
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			_, err = io.Copy(io.Discard, resp.Body)
			return err
		}
		if err := get(); err != nil {
			t.Fatalf("TestStopHTTP(forced=%v): request before Stop(): %s", forced, err)
		}

		if err := server.Stop(context.Background(), forced); err != nil {
			t.Errorf("TestStopHTTP(forced=%v): Stop(): got err == %s, want err == nil", forced, err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err = server.Wait(ctx)
		cancel()
		if err != nil {
			t.Errorf("TestStopHTTP(forced=%v): Wait(): got err == %s, want err == nil", forced, err)
		}
		if c, err := net.Dial("tcp", addr); err == nil {
			c.Close()
			t.Errorf("TestStopHTTP(forced=%v): new connection after Stop() succeeded, want it refused", forced)
		}
		conn.SetDeadline(time.Now().Add(10 * time.Second))
		if err := get(); err == nil {
			t.Errorf("TestStopHTTP(forced=%v): request on an open connection after Stop() succeeded, want error", forced)
		}
		if err := server.Stop(context.Background(), forced); err == nil {
			t.Errorf("TestStopHTTP(forced=%v): second Stop(): got err == nil, want err != nil", forced)
		}
	}
}

// TestStopGracefulTimeout checks that when the ctx passed to Stop() is done before HTTP requests finish, Stop()
// returns the ctx error and closes the connections, so the requests are not left being served.
func TestStopGracefulTimeout(t *testing.T) {
	server, err := grpc.New()
	if err != nil {
		t.Fatal(err)
	}
	server.RegisterService(&pb.Hello_ServiceDesc, &helloService{})
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	canceled := make(chan struct{})
	block := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(canceled)
	})
	if err := server.Start(context.Background(), lis, grpc.WithHTTP(block), grpc.WithInsecure()); err != nil {
		t.Fatalf("TestStopGracefulTimeout: Start(): %s", err)
	}

	client := &http.Client{}
	defer client.CloseIdleConnections()
	go func() {
		resp, err := client.Get("http://" + lis.Addr().String() + "/")
		if err == nil {
			resp.Body.Close()
		}
	}()
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := server.Stop(ctx, false); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("TestStopGracefulTimeout: got err == %v, want context.DeadlineExceeded", err)
	}
	select {
	case <-canceled:
	case <-time.After(10 * time.Second):
		t.Fatalf("TestStopGracefulTimeout: the request was not canceled after Stop() returned")
	}
}

// TestHTTP2Defaults checks that when gRPC is served by an http.Server, the HTTP/2 connections have the same stream
// limit and keepalive pings as gRPC only mode. grpc.Server.ServeHTTP() ignores the gRPC server options for these.
func TestHTTP2Defaults(t *testing.T) {
	cert, err := generateSelfSignedCert()
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		opt  grpc.StartOption
		dial func(addr string) (net.Conn, error)
	}{
		{
			name: "h2c",
			opt:  grpc.WithInsecure(),
			dial: func(addr string) (net.Conn, error) { return net.Dial("tcp", addr) },
		},
		{
			name: "TLS",
			opt:  grpc.WithTLS([]tls.Certificate{cert}),
			dial: func(addr string) (net.Conn, error) {
				return tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2"}})
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// The keepalive PING is sent after 10 seconds and the connection closed 5 seconds later, so run in parallel.
			t.Parallel()

			server, err := grpc.New()
			if err != nil {
				t.Fatal(err)
			}
			server.RegisterService(&pb.Hello_ServiceDesc, &helloService{})
			lis, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			if err := server.Start(context.Background(), lis, grpc.WithHTTP(handleHelloWorld{}), test.opt); err != nil {
				t.Fatalf("TestHTTP2Defaults(%s): Start(): %s", test.name, err)
			}
			defer server.Stop(context.Background(), true)

			conn, err := test.dial(lis.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(30 * time.Second))

			// Send the client preface and an empty SETTINGS frame.
			preface := "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n\x00\x00\x00\x04\x00\x00\x00\x00\x00"
			if _, err := io.WriteString(conn, preface); err != nil {
				t.Fatal(err)
			}
			const (
				frameSettings = 0x4
				framePing     = 0x6
				flagAck       = 0x1
				maxStreams    = 0x3
			)

			gotSettings := false
			for {
				typ, flags, payload, err := readFrame(conn)
				if err != nil {
					t.Fatalf("TestHTTP2Defaults(%s): did not get a PING from the server: %s", test.name, err)
				}
				if typ == framePing && flags&flagAck == 0 {
					break
				}
				if typ != frameSettings || flags&flagAck != 0 {
					continue
				}
				gotSettings = true
				streams := -1
				for i := 0; i+6 <= len(payload); i += 6 {
					if int(payload[i])<<8|int(payload[i+1]) == maxStreams {
						streams = int(payload[i+2])<<24 | int(payload[i+3])<<16 | int(payload[i+4])<<8 | int(payload[i+5])
					}
				}
				if streams != 100 {
					t.Errorf("TestHTTP2Defaults(%s): got SETTINGS_MAX_CONCURRENT_STREAMS %d, want 100", test.name, streams)
				}
				// Acknowledge the settings, which is the last frame the server reads.
				if _, err := conn.Write([]byte{0, 0, 0, frameSettings, flagAck, 0, 0, 0, 0}); err != nil {
					t.Fatal(err)
				}
			}
			if !gotSettings {
				t.Errorf("TestHTTP2Defaults(%s): did not get SETTINGS from the server", test.name)
			}

			// The PING is not answered, so the server should close the connection.
			for {
				if _, _, _, err = readFrame(conn); err != nil {
					break
				}
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				t.Errorf("TestHTTP2Defaults(%s): the connection was not closed after an unanswered PING", test.name)
			}
		})
	}
}

// readFrame reads an HTTP/2 frame from r.
func readFrame(r io.Reader) (typ, flags byte, payload []byte, err error) {
	var hdr [9]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, 0, nil, err
	}
	payload = make([]byte, int(hdr[0])<<16|int(hdr[1])<<8|int(hdr[2]))
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, 0, nil, err
	}
	return hdr[3], hdr[4], payload, nil
}

// TestPublicEndpoint checks that WithPublicEndpoint() makes each call start a new trace that links to the caller's
// trace context, so that a caller cannot choose the trace ID that the sampler decides on. Without it, the caller's
// trace is continued. The gateway only forwards a Grpc-Metadata-Traceparent header if its mux is told to.
func TestPublicEndpoint(t *testing.T) {
	// Do not do t.Parallel(), this replaces the global TracerProvider and propagator.
	prevTP, prevProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { tp.Shutdown(context.Background()) })
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})

	gateway := grpc.WithGateway(
		pb.RegisterHelloHandlerFromEndpoint,
		grpclib.WithTransportCredentials(insecure.NewCredentials()),
	)
	modes := []struct {
		name string
		opts []grpc.StartOption
		rest bool
		// noForward is set if the caller's trace context never reaches the gRPC server.
		noForward bool
	}{
		{name: "gRPC only"},
		{name: "gRPC with HTTP", opts: []grpc.StartOption{grpc.WithHTTP(handleHelloWorld{})}},
		{name: "gateway", opts: []grpc.StartOption{gateway}, rest: true, noForward: true},
		{
			name: "gateway with legacy header matching",
			opts: []grpc.StartOption{gateway, grpc.WithGatewayMuxOptions(runtime.WithLegacyHeaderMatching())},
			rest: true,
		},
	}

	for i, mode := range modes {
		for _, public := range []bool{false, true} {
			name := fmt.Sprintf("%s, public=%v", mode.name, public)
			// Each case uses its own caller trace so that the spans of other cases are not matched.
			caller := oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
				TraceID:    oteltrace.TraceID{0xca, 0x11, 0xe7, byte(i), byte(len(name)), 1},
				SpanID:     oteltrace.SpanID{0xca, 0x11, 0xe7, byte(i), 1},
				TraceFlags: oteltrace.FlagsSampled,
				Remote:     true,
			})
			traceparent := fmt.Sprintf("00-%s-%s-01", caller.TraceID(), caller.SpanID())

			server, err := grpc.New()
			if err != nil {
				t.Fatal(err)
			}
			server.RegisterService(&pb.Hello_ServiceDesc, &helloService{})
			lis, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			opts := append([]grpc.StartOption{grpc.WithInsecure()}, mode.opts...)
			if public {
				opts = append(opts, grpc.WithPublicEndpoint())
			}
			if err := server.Start(context.Background(), lis, opts...); err != nil {
				t.Fatalf("TestPublicEndpoint(%s): Start(): %s", name, err)
			}

			before := len(serverSpans(rec))
			if mode.rest {
				var code int
				hdr := map[string]string{"Grpc-Metadata-Traceparent": traceparent}
				code, _, err = gatewayHello(lis.Addr().String(), "John", hdr)
				if err == nil && code != http.StatusOK {
					err = fmt.Errorf("got status %d, want %d", code, http.StatusOK)
				}
			} else {
				ctx := metadata.AppendToOutgoingContext(context.Background(), "traceparent", traceparent)
				err = helloNameCall(ctx, lis.Addr().String(), "John")
			}
			server.Stop(context.Background(), false)
			if err != nil {
				t.Errorf("TestPublicEndpoint(%s): call: got err == %s, want err == nil", name, err)
				continue
			}
			// The server span ends after the response is sent, so it might not have ended yet.
			for deadline := time.Now().Add(10 * time.Second); len(serverSpans(rec)) == before; {
				if time.Now().After(deadline) {
					t.Fatalf("TestPublicEndpoint(%s): the call did not record a server span", name)
				}
				time.Sleep(10 * time.Millisecond)
			}

			for _, s := range rec.Ended() {
				if (public || mode.noForward) && s.SpanContext().TraceID() == caller.TraceID() {
					t.Errorf("TestPublicEndpoint(%s): got span %q in the caller's trace, want none", name, s.Name())
				}
			}
			span := callerServerSpan(rec, caller)
			if mode.noForward {
				if span != nil {
					t.Errorf("TestPublicEndpoint(%s): got a server span related to the caller's trace, want none", name)
				}
				continue
			}
			if span == nil {
				t.Errorf("TestPublicEndpoint(%s): no server span continues or links to the caller's trace", name)
				continue
			}
			traceID, parent := span.SpanContext().TraceID(), span.Parent()
			switch {
			case !public && (traceID != caller.TraceID() || parent.SpanID() != caller.SpanID()):
				t.Errorf(
					"TestPublicEndpoint(%s): got server span trace %s parent %s, want the caller's trace %s span %s",
					name, traceID, parent.SpanID(), caller.TraceID(), caller.SpanID(),
				)
			case public && (traceID == caller.TraceID() || parent.IsValid()):
				t.Errorf(
					"TestPublicEndpoint(%s): got server span trace %s parent %v, want a new root",
					name, traceID, parent,
				)
			}
		}
	}
}

// serverSpans returns the gRPC server spans that rec has recorded.
func serverSpans(rec *tracetest.SpanRecorder) []sdktrace.ReadOnlySpan {
	var spans []sdktrace.ReadOnlySpan
	for _, s := range rec.Ended() {
		if s.SpanKind() == oteltrace.SpanKindServer {
			spans = append(spans, s)
		}
	}
	return spans
}

// callerServerSpan returns the gRPC server span that continues the caller's trace or has a link to it.
func callerServerSpan(rec *tracetest.SpanRecorder, caller oteltrace.SpanContext) sdktrace.ReadOnlySpan {
	for _, s := range serverSpans(rec) {
		if s.SpanContext().TraceID() == caller.TraceID() {
			return s
		}
		for _, l := range s.Links() {
			if l.SpanContext.TraceID() == caller.TraceID() && l.SpanContext.SpanID() == caller.SpanID() {
				return s
			}
		}
	}
	return nil
}

// gatewayHello makes a Hello call with name through the gateway at addr with the headers in hdr. It returns the
// HTTP status code and the response body.
func gatewayHello(addr, name string, hdr map[string]string) (int, string, error) {
	body, err := protojson.Marshal(&pb.HelloReq{Name: name})
	if err != nil {
		return 0, "", err
	}
	req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/api/v1/hello", bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/grpc-gateway")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}

	client := &http.Client{Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), err
}

// TestTLSCertFallback checks that when the server TLS config has no Certificates but a GetCertificate or
// GetConfigForClient callback, the callback is called first for every client, including clients that do not send
// SNI, and the WithTLS() certificates are used when it returns nil. Prior to this, the WithTLS() certificates were
// ignored when the config had a callback, so the handshake failed when the callback returned nil.
func TestTLSCertFallback(t *testing.T) {
	var fallback, callback, sni tls.Certificate
	for _, c := range []*tls.Certificate{&fallback, &callback, &sni} {
		var err error
		if *c, err = generateSelfSignedCert(); err != nil {
			t.Fatal(err)
		}
	}
	const sniName = "sni.example"

	configs := []struct {
		name string
		cfg  func() *tls.Config
		// wantNoSNI and wantSNI are the certificates that clients without and with SNI get. nil means the handshake
		// fails.
		wantNoSNI *tls.Certificate
		wantSNI   *tls.Certificate
	}{
		{
			name: "GetCertificate returns nil without SNI",
			cfg: func() *tls.Config {
				return &tls.Config{GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
					if hello.ServerName == sniName {
						return &sni, nil
					}
					return nil, nil
				}}
			},
			wantNoSNI: &fallback,
			wantSNI:   &sni,
		},
		{
			name: "GetCertificate returns a certificate without SNI",
			cfg: func() *tls.Config {
				return &tls.Config{GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
					return &callback, nil
				}}
			},
			wantNoSNI: &callback,
			wantSNI:   &callback,
		},
		{
			name: "GetCertificate returns an error",
			cfg: func() *tls.Config {
				return &tls.Config{GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
					return nil, fmt.Errorf("no certificate")
				}}
			},
		},
		{
			name: "GetConfigForClient returns nil without SNI",
			cfg: func() *tls.Config {
				return &tls.Config{GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
					if hello.ServerName == sniName {
						return &tls.Config{Certificates: []tls.Certificate{sni}}, nil
					}
					return nil, nil
				}}
			},
			wantNoSNI: &fallback,
			wantSNI:   &sni,
		},
		{
			name: "GetConfigForClient returns an error",
			cfg: func() *tls.Config {
				return &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
					return nil, fmt.Errorf("no config")
				}}
			},
		},
	}

	// The gateway dials the server's IP address with its default credentials, so it does not send SNI.
	gateway := grpc.WithGateway(pb.RegisterHelloHandlerFromEndpoint)
	modes := []struct {
		name string
		opts func(cfg *tls.Config) []grpc.StartOption
		http bool
	}{
		{
			name: "gRPC only: WithTLSConfig()",
			opts: func(cfg *tls.Config) []grpc.StartOption { return []grpc.StartOption{grpc.WithTLSConfig(cfg)} },
		},
		{
			name: "HTTP: WithTLSConfig()",
			opts: func(cfg *tls.Config) []grpc.StartOption {
				return []grpc.StartOption{grpc.WithTLSConfig(cfg), grpc.WithHTTP(handleHelloWorld{}), gateway}
			},
			http: true,
		},
		{
			name: "HTTP: WithHTTPServer()",
			opts: func(cfg *tls.Config) []grpc.StartOption {
				return []grpc.StartOption{
					grpc.WithHTTPServer(&http.Server{TLSConfig: cfg}), grpc.WithHTTP(handleHelloWorld{}), gateway,
				}
			},
			http: true,
		},
	}

	noSNI := &tls.Config{InsecureSkipVerify: true}
	withSNI := &tls.Config{InsecureSkipVerify: true, ServerName: sniName}
	for _, config := range configs {
		for _, mode := range modes {
			name := fmt.Sprintf("%s)(%s", config.name, mode.name)
			cfg := config.cfg()
			hasGetCert, hasGetConfig := cfg.GetCertificate != nil, cfg.GetConfigForClient != nil

			server, err := grpc.New()
			if err != nil {
				t.Fatal(err)
			}
			server.RegisterService(&pb.Hello_ServiceDesc, &helloService{})
			lis, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			opts := append([]grpc.StartOption{grpc.WithTLS([]tls.Certificate{fallback})}, mode.opts(cfg)...)
			if err := server.Start(context.Background(), lis, opts...); err != nil {
				t.Errorf("TestTLSCertFallback(%s): Start(): %s", name, err)
				continue
			}
			addr := lis.Addr().String()

			checkPeerCert(t, "TestTLSCertFallback("+name+")(gRPC without SNI)", config.wantNoSNI)(grpcPeerCert(addr, noSNI))
			checkPeerCert(t, "TestTLSCertFallback("+name+")(gRPC with SNI)", config.wantSNI)(grpcPeerCert(addr, withSNI))
			if mode.http {
				checkPeerCert(t, "TestTLSCertFallback("+name+")(HTTP without SNI)", config.wantNoSNI)(httpsPeerCert(addr, noSNI))
				checkPeerCert(t, "TestTLSCertFallback("+name+")(HTTP with SNI)", config.wantSNI)(httpsPeerCert(addr, withSNI))
				err := restHelloCall(addr, noSNI)
				switch {
				case config.wantNoSNI == nil && err == nil:
					t.Errorf("TestTLSCertFallback(%s)(gateway): call succeeded, want it to fail", name)
				case config.wantNoSNI != nil && err != nil:
					t.Errorf("TestTLSCertFallback(%s)(gateway): got err == %s, want err == nil", name, err)
				}
			}
			server.Stop(context.Background(), true)

			if cfg.Certificates != nil || cfg.NextProtos != nil || (cfg.GetCertificate != nil) != hasGetCert ||
				(cfg.GetConfigForClient != nil) != hasGetConfig {
				t.Errorf("TestTLSCertFallback(%s): the caller's TLS config was changed", name)
			}
		}
	}
}

// TestGetConfigForClientHTTP checks that with HTTP, a config returned by the GetConfigForClient of the server TLS
// config negotiates HTTP/2, so gRPC works, while its certificates and client authentication are used as is and it
// is not changed. Prior to this, http.Server only added "h2" to the NextProtos of its own TLSConfig, so gRPC calls
// failed.
func TestGetConfigForClientHTTP(t *testing.T) {
	serverCert, err := generateSelfSignedCert()
	if err != nil {
		t.Fatal(err)
	}
	fallback, err := generateSelfSignedCert()
	if err != nil {
		t.Fatal(err)
	}
	clientCert, err := generateClientCert()
	if err != nil {
		t.Fatal(err)
	}
	clientCAs := x509.NewCertPool()
	clientCAs.AddCert(clientCert.Leaf)
	clientCerts := []tls.Certificate{clientCert}

	tests := []struct {
		name     string
		returned *tls.Config
		gwDial   []grpclib.DialOption
		// mtls is set if clients must present a client certificate.
		mtls bool
	}{
		{name: "returned config", returned: &tls.Config{Certificates: []tls.Certificate{serverCert}}},
		{
			name: "returned config requires client certificates",
			returned: &tls.Config{
				Certificates: []tls.Certificate{serverCert},
				ClientAuth:   tls.RequireAndVerifyClientCert,
				ClientCAs:    clientCAs,
			},
			gwDial: []grpclib.DialOption{grpclib.WithTransportCredentials(
				credentials.NewTLS(&tls.Config{InsecureSkipVerify: true, Certificates: clientCerts}),
			)},
			mtls: true,
		},
	}

	noCert := &tls.Config{InsecureSkipVerify: true}
	withCert := &tls.Config{InsecureSkipVerify: true, Certificates: clientCerts}
	for _, test := range tests {
		server, err := grpc.New()
		if err != nil {
			t.Fatal(err)
		}
		server.RegisterService(&pb.Hello_ServiceDesc, &helloService{})
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		returned := test.returned
		cfg := &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) { return returned, nil }}
		err = server.Start(
			context.Background(),
			lis,
			grpc.WithTLS([]tls.Certificate{fallback}),
			grpc.WithTLSConfig(cfg),
			grpc.WithHTTP(handleHelloWorld{}),
			grpc.WithGateway(pb.RegisterHelloHandlerFromEndpoint, test.gwDial...),
		)
		if err != nil {
			t.Fatalf("TestGetConfigForClientHTTP(%s): Start(): %s", test.name, err)
		}
		addr := lis.Addr().String()

		conn, err := tls.Dial("tcp", addr, &tls.Config{
			InsecureSkipVerify: true, Certificates: clientCerts, NextProtos: []string{"h2", "http/1.1"},
		})
		if err != nil {
			t.Errorf("TestGetConfigForClientHTTP(%s): tls.Dial(): %s", test.name, err)
		} else {
			if p := conn.ConnectionState().NegotiatedProtocol; p != "h2" {
				t.Errorf("TestGetConfigForClientHTTP(%s): got negotiated protocol %q, want %q", test.name, p, "h2")
			}
			conn.Close()
		}

		want := &serverCert
		checkPeerCert(t, "TestGetConfigForClientHTTP("+test.name+")(gRPC)", want)(grpcPeerCert(addr, withCert))
		checkPeerCert(t, "TestGetConfigForClientHTTP("+test.name+")(HTTP)", want)(httpsPeerCert(addr, withCert))
		if err := restHelloCall(addr, withCert); err != nil {
			t.Errorf("TestGetConfigForClientHTTP(%s)(gateway): got err == %s, want err == nil", test.name, err)
		}
		if !test.mtls {
			want = &serverCert
		} else {
			want = nil
		}
		checkPeerCert(t, "TestGetConfigForClientHTTP("+test.name+")(gRPC without a client certificate)", want)(
			grpcPeerCert(addr, noCert),
		)
		checkPeerCert(t, "TestGetConfigForClientHTTP("+test.name+")(HTTP without a client certificate)", want)(
			httpsPeerCert(addr, noCert),
		)
		server.Stop(context.Background(), true)

		if returned.NextProtos != nil {
			t.Errorf(
				"TestGetConfigForClientHTTP(%s): got returned config NextProtos %v, want them unchanged",
				test.name, returned.NextProtos,
			)
		}
	}
}

// TestGatewayDialCreds checks that with TLS, transport credentials passed to WithGateway() are used as is, while
// plaintext ones are replaced, as they cannot connect to a TLS server. Prior to this, the gateway's default TLS
// credentials replaced the ones passed unless the server config statically required client certificates, so
// credentials that verified the server or presented a client certificate to a GetConfigForClient were ignored.
// It also checks that Start() fails, instead of replacing them, if the credentials cannot be determined.
func TestGatewayDialCreds(t *testing.T) {
	serverCert, err := generateSelfSignedCert()
	if err != nil {
		t.Fatal(err)
	}
	otherCert, err := generateSelfSignedCert()
	if err != nil {
		t.Fatal(err)
	}
	clientCert, err := generateClientCert()
	if err != nil {
		t.Fatal(err)
	}
	serverCerts := []tls.Certificate{serverCert}
	clientCerts := []tls.Certificate{clientCert}
	roots := x509.NewCertPool()
	roots.AddCert(serverCert.Leaf)
	otherRoots := x509.NewCertPool()
	otherRoots.AddCert(otherCert.Leaf)
	clientCAs := x509.NewCertPool()
	clientCAs.AddCert(clientCert.Leaf)

	creds := func(cfg *tls.Config) []grpclib.DialOption {
		return []grpclib.DialOption{grpclib.WithTransportCredentials(credentials.NewTLS(cfg))}
	}
	plaintext := []grpclib.DialOption{grpclib.WithTransportCredentials(insecure.NewCredentials())}
	verify := creds(&tls.Config{RootCAs: roots})
	verifyOther := creds(&tls.Config{RootCAs: otherRoots})
	mtls := creds(&tls.Config{RootCAs: roots, Certificates: clientCerts})
	mtlsOther := creds(&tls.Config{RootCAs: otherRoots, Certificates: clientCerts})
	bundle := func(cfg *tls.Config) grpclib.DialOption {
		return grpclib.WithCredentialsBundle(tlsBundle{credentials.NewTLS(cfg)})
	}
	secureRPC := grpclib.WithPerRPCCredentials(secureRPCCreds{})

	dynamicMTLS := &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		return &tls.Config{
			Certificates: serverCerts,
			ClientAuth:   tls.RequireAndVerifyClientCert,
			ClientCAs:    clientCAs,
		}, nil
	}}
	servers := []struct {
		name string
		opts []grpc.StartOption
	}{
		{name: "WithTLS()", opts: []grpc.StartOption{grpc.WithTLS(serverCerts)}},
		{
			name: "GetConfigForClient requires client certificates",
			opts: []grpc.StartOption{grpc.WithTLSConfig(dynamicMTLS)},
		},
	}

	tests := []struct {
		name   string
		server int
		dial   []grpclib.DialOption
		want   bool
		// startErr is set if Start() must fail.
		startErr bool
	}{
		{name: "no credentials", dial: nil, want: true},
		{name: "insecure credentials", dial: plaintext, want: true},
		{
			name: "insecure credentials with per-RPC credentials that require security",
			dial: []grpclib.DialOption{plaintext[0], secureRPC},
			want: true,
		},
		{name: "TLS credentials that verify the server", dial: verify, want: true},
		{name: "TLS credentials that do not trust the server", dial: verifyOther},
		{
			name: "TLS credentials bundle that verifies the server",
			dial: []grpclib.DialOption{bundle(&tls.Config{RootCAs: roots})},
			want: true,
		},
		{
			name: "TLS credentials bundle that does not trust the server",
			dial: []grpclib.DialOption{bundle(&tls.Config{RootCAs: otherRoots})},
		},
		{name: "no credentials", server: 1},
		{name: "insecure credentials", server: 1, dial: plaintext},
		{name: "TLS credentials without a client certificate", server: 1, dial: verify},
		{name: "mTLS credentials", server: 1, dial: mtls, want: true},
		{name: "mTLS credentials that do not trust the server", server: 1, dial: mtlsOther},
		{
			name:   "mTLS credentials bundle",
			server: 1,
			dial:   []grpclib.DialOption{bundle(&tls.Config{RootCAs: roots, Certificates: clientCerts})},
			want:   true,
		},
		// The credentials cannot be determined, as grpc rejects the dial options. The default TLS credentials,
		// which have no server name, would make them valid and would not verify the server.
		{
			name: "TLS credentials with a server name that conflicts with WithAuthority()",
			dial: []grpclib.DialOption{
				grpclib.WithTransportCredentials(credentials.NewTLS(&tls.Config{RootCAs: otherRoots, ServerName: "localhost"})),
				grpclib.WithAuthority("127.0.0.1"),
			},
			startErr: true,
		},
		{
			name:     "credentials bundle and TLS credentials",
			dial:     []grpclib.DialOption{bundle(&tls.Config{RootCAs: roots}), verify[0]},
			startErr: true,
		},
		{
			name:     "insecure credentials bundle",
			dial:     []grpclib.DialOption{grpclib.WithCredentialsBundle(tlsBundle{insecure.NewCredentials()})},
			startErr: true,
		},
	}

	// The REST client presents a client certificate too, as it connects to the same listener.
	restClient := &tls.Config{InsecureSkipVerify: true, Certificates: clientCerts}
	for _, test := range tests {
		name := fmt.Sprintf("%s)(%s", servers[test.server].name, test.name)
		server, err := grpc.New()
		if err != nil {
			t.Fatal(err)
		}
		server.RegisterService(&pb.Hello_ServiceDesc, &helloService{})
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		gateway := grpc.WithGateway(pb.RegisterHelloHandlerFromEndpoint, test.dial...)
		err = server.Start(context.Background(), lis, append(servers[test.server].opts, gateway)...)
		switch {
		case test.startErr && err == nil:
			server.Stop(context.Background(), true)
			t.Errorf("TestGatewayDialCreds(%s): Start() succeeded, want it to fail", name)
			continue
		case test.startErr:
			lis.Close()
			continue
		case err != nil:
			t.Errorf("TestGatewayDialCreds(%s): Start(): %s", name, err)
			continue
		}
		err = restHelloCall(lis.Addr().String(), restClient)
		server.Stop(context.Background(), true)

		switch {
		case test.want && err != nil:
			t.Errorf("TestGatewayDialCreds(%s): got err == %s, want err == nil", name, err)
		case !test.want && err == nil:
			t.Errorf("TestGatewayDialCreds(%s): call succeeded, want it to fail", name)
		}
	}
}

// tlsBundle is a credentials.Bundle that only has transport credentials.
type tlsBundle struct {
	creds credentials.TransportCredentials
}

func (b tlsBundle) TransportCredentials() credentials.TransportCredentials { return b.creds }
func (b tlsBundle) PerRPCCredentials() credentials.PerRPCCredentials       { return nil }
func (b tlsBundle) NewWithMode(string) (credentials.Bundle, error)         { return b, nil }

// secureRPCCreds is a credentials.PerRPCCredentials that requires transport security.
type secureRPCCreds struct{}

func (secureRPCCreds) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"x-test": "secure"}, nil
}
func (secureRPCCreds) RequireTransportSecurity() bool { return true }

// checkPeerCert returns a function that checks that the certificate and error from grpcPeerCert or httpsPeerCert are
// want, or an error if want is nil.
func checkPeerCert(t *testing.T, name string, want *tls.Certificate) func([]byte, error) {
	t.Helper()
	return func(got []byte, err error) {
		t.Helper()
		switch {
		case want == nil && err == nil:
			t.Errorf("%s: call succeeded, want it to fail", name)
		case want != nil && err != nil:
			t.Errorf("%s: got err == %s, want err == nil", name, err)
		case want != nil && !bytes.Equal(got, want.Certificate[0]):
			t.Errorf("%s: got a different server certificate than wanted", name)
		}
	}
}

// grpcPeerCert makes a Hello RPC to addr over TLS with cfg and returns the certificate the server presented.
func grpcPeerCert(addr string, cfg *tls.Config) ([]byte, error) {
	conn, err := grpclib.NewClient(addr, grpclib.WithTransportCredentials(credentials.NewTLS(cfg)))
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var p peer.Peer
	if _, err := pb.NewHelloClient(conn).Hello(ctx, &pb.HelloReq{Name: "John"}, grpclib.Peer(&p)); err != nil {
		return nil, err
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(info.State.PeerCertificates) == 0 {
		return nil, fmt.Errorf("got no TLS server certificate")
	}
	return info.State.PeerCertificates[0].Raw, nil
}

// httpsPeerCert makes an HTTP/1.1 request to the handleHelloWorld handler at addr over TLS with cfg and returns the
// certificate the server presented.
func httpsPeerCert(addr string, cfg *tls.Config) ([]byte, error) {
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg.Clone()}, Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()

	resp, err := client.Get("https://" + addr)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK || string(b) != "Hello, World!" {
		return nil, fmt.Errorf("got status %d and body %q, want status 200 and body %q", resp.StatusCode, b, "Hello, World!")
	}
	return resp.TLS.PeerCertificates[0].Raw, nil
}
