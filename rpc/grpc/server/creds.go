package grpc

import (
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/resolver"
)

// credsProbeTimeout bounds how long hasCreds and dialCreds wait. The probes normally finish in well under a
// millisecond.
const credsProbeTimeout = 5 * time.Second

// hasCreds reports if opts contain a grpc.Creds() option. grpc.ServerOption is opaque and grpc only exposes the
// configured credentials to its own internal packages, so this checks behavior instead. It creates a grpc.Server
// with our probe credentials followed by opts (the last grpc.Creds() wins) and hands it a single in-memory
// connection. If our probe performs the handshake, opts did not replace the credentials.
func hasCreds(opts []grpc.ServerOption) (bool, error) {
	probe := &credsProbe{handshake: make(chan struct{})}
	srv := grpc.NewServer(append([]grpc.ServerOption{grpc.Creds(probe)}, opts...)...)
	defer srv.Stop()

	server, client := net.Pipe()
	// Close the connection before Stop(), which waits for handshakes that are still reading from it.
	defer server.Close()
	defer client.Close()

	// grpc's HTTP/2 transport writes before it reads, which would block forever on a net.Pipe without a reader.
	go io.Copy(io.Discard, client)
	go srv.Serve(newPipeListener(server))

	// Our probe never reads from or closes the connection, so the write only finishes if other credentials
	// (or no credentials) are handling it.
	wrote := make(chan struct{})
	go func() {
		defer close(wrote)
		client.Write([]byte{0})
	}()

	timer := time.NewTimer(credsProbeTimeout)
	defer timer.Stop()

	select {
	case <-probe.handshake:
		return false, nil
	case <-wrote:
		return true, nil
	case <-timer.C:
		return false, errors.New("timed out checking the WithServerOptions() options for grpc.Creds()")
	}
}

// credsProbe is a credentials.TransportCredentials that records that it was asked to perform a server handshake.
type credsProbe struct {
	once      sync.Once
	handshake chan struct{}
}

func (c *credsProbe) ClientHandshake(context.Context, string, net.Conn) (net.Conn, credentials.AuthInfo, error) {
	return nil, nil, errors.New("credsProbe does not support client handshakes")
}

// ServerHandshake returns credentials.ErrConnDispatched so that grpc neither logs an error nor closes the
// connection, which hasCreds owns.
func (c *credsProbe) ServerHandshake(net.Conn) (net.Conn, credentials.AuthInfo, error) {
	c.once.Do(func() { close(c.handshake) })
	return nil, nil, credentials.ErrConnDispatched
}

func (c *credsProbe) Info() credentials.ProtocolInfo {
	return credentials.ProtocolInfo{}
}

func (c *credsProbe) Clone() credentials.TransportCredentials {
	return c
}

func (c *credsProbe) OverrideServerName(string) error {
	return nil
}

// pipeListener is a net.Listener that returns a single connection.
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener(conn net.Conn) *pipeListener {
	l := &pipeListener{conns: make(chan net.Conn, 1), closed: make(chan struct{})}
	l.conns <- conn
	return l
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr {
	return pipeAddr{}
}

// pipeAddr is the net.Addr of a pipeListener.
type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

// credsProbeScheme is the resolver scheme that dialCreds uses. It is only registered with its own grpc.ClientConn.
const credsProbeScheme = "gostdlib-base-creds-probe"

// dialCredsInfo describes the transport credentials that a grpc.ClientConn created with some grpc.DialOption uses.
type dialCredsInfo struct {
	// set is true if the options set transport credentials, directly or with a credentials bundle.
	set bool
	// bundle is true if the transport credentials are from a credentials bundle.
	bundle bool
	// protocol is the credentials.ProtocolInfo.SecurityProtocol of the transport credentials.
	protocol string
}

// dialCreds returns the transport credentials that a grpc.ClientConn created with opts uses. grpc.DialOption is
// opaque, so it creates a grpc.ClientConn with opts and records the credentials grpc passes to its resolver. It
// returns an error if that fails or times out, including grpc's own errors for invalid opts, such as transport
// credentials set together with a credentials bundle.
func dialCreds(opts []grpc.DialOption) (dialCredsInfo, error) {
	refErrs := dialCredsRefErrs()

	// Set our own credentials first so that grpc.NewClient() does not fail if opts have none. The last ones win.
	none := &credsProbe{handshake: make(chan struct{})}
	bo, err := probeDialCreds(append([]grpc.DialOption{grpc.WithTransportCredentials(none)}, opts...))
	bundle := false
	if refErrs.credsAndBundle != nil && errors.Is(err, refErrs.credsAndBundle) {
		// opts set a credentials bundle, which cannot be used with our credentials. Check again without them,
		// which returns the same error if opts set transport credentials too.
		bundle = true
		bo, err = probeDialCreds(opts)
	}
	if err != nil {
		if refErrs.plaintextPerRPC != nil && errors.Is(err, refErrs.plaintextPerRPC) {
			// grpc only returns this if the transport credentials are plaintext. Ours are not, so they are from opts.
			return dialCredsInfo{set: true, bundle: bundle, protocol: "insecure"}, nil
		}
		return dialCredsInfo{}, err
	}

	creds := bo.DialCreds
	if bo.CredsBundle != nil {
		creds = bo.CredsBundle.TransportCredentials()
	}
	switch {
	case creds == nil:
		return dialCredsInfo{}, errors.New("bug: grpc.NewClient() accepted dial options without transport credentials")
	case creds == none:
		return dialCredsInfo{}, nil
	}
	return dialCredsInfo{set: true, bundle: bo.CredsBundle != nil, protocol: creds.Info().SecurityProtocol}, nil
}

// dialCredsErrs are errors that grpc.NewClient() returns for invalid transport credentials.
type dialCredsErrs struct {
	// credsAndBundle is returned if both transport credentials and a credentials bundle are set.
	credsAndBundle error
	// plaintextPerRPC is returned if the transport credentials are plaintext and per-RPC credentials require
	// transport security.
	plaintextPerRPC error
}

// dialCredsRefErrs returns the errors grpc.NewClient() returns for invalid transport credentials. grpc does not
// export them, so they are taken from grpc.NewClient() calls that are invalid in just that way, which does not
// depend on their text. A nil error (if a grpc version accepts the call) matches nothing, so dialCreds() fails closed.
var dialCredsRefErrs = sync.OnceValue(func() dialCredsErrs {
	newClientErr := func(opts ...grpc.DialOption) error {
		cc, err := grpc.NewClient("passthrough:///probe", opts...)
		if err != nil {
			// Use the innermost error, which errors.Is() matches even if grpc wraps it.
			for u := errors.Unwrap(err); u != nil; u = errors.Unwrap(err) {
				err = u
			}
			return err
		}
		cc.Close()
		return nil
	}
	plaintext := insecure.NewCredentials()
	return dialCredsErrs{
		credsAndBundle: newClientErr(
			grpc.WithTransportCredentials(plaintext), grpc.WithCredentialsBundle(refBundle{plaintext}),
		),
		plaintextPerRPC: newClientErr(grpc.WithTransportCredentials(plaintext), grpc.WithPerRPCCredentials(refPerRPC{})),
	}
})

// refBundle is a credentials.Bundle that only has transport credentials. It is only used by dialCredsRefErrs.
type refBundle struct {
	creds credentials.TransportCredentials
}

func (b refBundle) TransportCredentials() credentials.TransportCredentials { return b.creds }
func (b refBundle) PerRPCCredentials() credentials.PerRPCCredentials       { return nil }
func (b refBundle) NewWithMode(string) (credentials.Bundle, error)         { return b, nil }

// refPerRPC is a credentials.PerRPCCredentials that requires transport security. It is only used by
// dialCredsRefErrs.
type refPerRPC struct{}

func (refPerRPC) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return nil, nil
}
func (refPerRPC) RequireTransportSecurity() bool { return true }

// probeDialCreds returns the resolver.BuildOptions, which hold the transport credentials, of a grpc.ClientConn
// created with opts.
func probeDialCreds(opts []grpc.DialOption) (resolver.BuildOptions, error) {
	r := &credsResolver{built: make(chan resolver.BuildOptions, 1)}
	// Clip so that appending does not write to the caller's slice. WithNoProxy() makes grpc call r directly.
	opts = append(slices.Clip(opts), grpc.WithNoProxy(), grpc.WithResolvers(r))
	cc, err := grpc.NewClient(credsProbeScheme+":///probe", opts...)
	if err != nil {
		return resolver.BuildOptions{}, err
	}
	defer cc.Close()

	// The resolver is built when the ClientConn leaves idle mode.
	cc.Connect()

	timer := time.NewTimer(credsProbeTimeout)
	defer timer.Stop()

	select {
	case bo := <-r.built:
		return bo, nil
	case <-timer.C:
		return resolver.BuildOptions{}, errors.New("timed out checking the dial options for transport credentials")
	}
}

// credsResolver is a resolver.Builder that sends the resolver.BuildOptions it is built with on built. Its resolver
// never resolves any addresses.
type credsResolver struct {
	built chan resolver.BuildOptions
}

func (r *credsResolver) Build(
	_ resolver.Target, _ resolver.ClientConn, opts resolver.BuildOptions,
) (resolver.Resolver, error) {
	select {
	case r.built <- opts:
	default:
	}
	return nopResolver{}, nil
}

func (r *credsResolver) Scheme() string {
	return credsProbeScheme
}

// nopResolver is a resolver.Resolver that does nothing.
type nopResolver struct{}

func (nopResolver) ResolveNow(resolver.ResolveNowOptions) {}
func (nopResolver) Close()                                {}
