package stream

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"strings"
	"testing"

	"github.com/gostdlib/base/context"
	grpcContext "github.com/gostdlib/base/context/grpc"
	"github.com/gostdlib/base/errors"
	pb "github.com/gostdlib/base/errors/example/proto"
	"github.com/gostdlib/base/telemetry/log"

	"google.golang.org/grpc"
	codespkg "google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type fakeServerStream struct {
	grpc.ServerStream
	sendMsg func(m interface{}) error
	recvMsg func(m interface{}) error
	ctx     context.Context
}

func (m *fakeServerStream) SendMsg(msg interface{}) error {
	return m.sendMsg(msg)
}

func (m *fakeServerStream) RecvMsg(msg interface{}) error {
	return m.recvMsg(msg)
}

func (m *fakeServerStream) Context() context.Context {
	return m.ctx
}

type testIntercept struct {
	sendErr error
	recvErr error
}

func (m *testIntercept) Send(ctx context.Context, md grpcContext.Metadata, ss grpc.ServerStream, msg any) error {
	return m.sendErr
}

func (m *testIntercept) Recv(ctx context.Context, md grpcContext.Metadata, msg any) error {
	return m.recvErr
}

func TestNewAssignsErrConvert(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	convert := func(ctx context.Context, e errors.Error, meta grpcContext.Metadata) (*status.Status, error) {
		return status.New(codespkg.Internal, e.Error()), nil
	}

	interceptor, err := New(ctx, convert)
	if err != nil {
		t.Fatalf("TestNewAssignsErrConvert: got err == %s, want err == nil", err)
	}

	if interceptor.errConvert == nil {
		t.Errorf("TestNewAssignsErrConvert: errConvert is nil, want non-nil (parameter was ignored)")
	}
}

func TestStreamInterceptor(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		intercepts  []Intercept
		sendErr     error
		recvErr     error
		wantSendErr bool
		wantRecvErr bool
		customerID  string
		incomingMD  metadata.MD
	}{
		{
			name:        "Error: intercept send error",
			intercepts:  []Intercept{&testIntercept{sendErr: errors.New("send error")}},
			wantSendErr: true,
			customerID:  "12345",
			incomingMD:  metadata.Pairs("CustomerID", "12345"),
		},
		{
			name:        "Error: intercept recv error",
			intercepts:  []Intercept{&testIntercept{recvErr: errors.New("recv error")}},
			wantRecvErr: true,
			customerID:  "12345",
			incomingMD:  metadata.Pairs("CustomerID", "12345"),
		},
		{
			name:       "Success: send and recv",
			intercepts: []Intercept{&testIntercept{}},
			customerID: "12345",
			incomingMD: metadata.Pairs("CustomerID", "12345"),
		},
		{
			name:       "Success: no metadata",
			intercepts: []Intercept{&testIntercept{}},
			customerID: "",
			incomingMD: metadata.MD{},
		},
	}

	for _, test := range tests {
		ctx := metadata.NewIncomingContext(context.Background(), test.incomingMD)

		fss := &fakeServerStream{
			ctx: ctx,
			sendMsg: func(m interface{}) error {
				return test.sendErr
			},
			recvMsg: func(m interface{}) error {
				return test.recvErr
			},
		}

		interceptor, err := New(ctx, nil, WithIntercepts(test.intercepts...))
		if err != nil {
			t.Fatalf("Failed to create interceptor: %v", err)
		}

		handler := func(srv interface{}, stream grpc.ServerStream) error {
			msg := &pb.HelloReq{Name: "test"}

			err := stream.SendMsg(msg)
			switch {
			case err == nil && test.wantSendErr:
				t.Errorf("TestStreamInterceptor(%s)(send): got err == nil, want err != nil", test.name)
				return nil
			case err != nil && !test.wantSendErr:
				t.Errorf("TestStreamInterceptor(%s)(send): got err != nil, want err == nil", test.name)
				return nil
			}

			err = stream.RecvMsg(msg)
			switch {
			case err == nil && test.wantRecvErr:
				t.Errorf("TestStreamInterceptor(%s)(recv): got err == nil, want err != nil", test.name)
				return nil
			case err != nil && !test.wantRecvErr:
				t.Errorf("TestStreamInterceptor(%s)(recv): got err != nil, want err == nil", test.name)
				return nil
			}
			return nil
		}

		err = interceptor.Intercept(
			nil,
			fss,
			&grpc.StreamServerInfo{FullMethod: "/service/method"},
			handler,
		)
		if err != nil && !(test.wantSendErr || test.wantRecvErr) {
			t.Errorf("TestStreamInterceptor(%s): got err != nil, want err == nil", test.name)
		}
	}
}

func TestInterceptMetadata(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		incomingMD     metadata.MD
		wantCustomerID string
		wantCallID     string
	}{
		{
			name:           "Success: CustomerID extracted from metadata",
			incomingMD:     metadata.Pairs("CustomerID", "cust-42"),
			wantCustomerID: "cust-42",
		},
		{
			name:           "Success: no CustomerID in metadata",
			incomingMD:     metadata.MD{},
			wantCustomerID: "",
		},
		{
			name:           "Success: CallID does not affect CustomerID",
			incomingMD:     metadata.Pairs("CallID", "call-1"),
			wantCustomerID: "",
			wantCallID:     "call-1",
		},
		{
			name:           "Success: CustomerID extracted even when CallID present",
			incomingMD:     metadata.Pairs("CallID", "call-1", "CustomerID", "cust-99"),
			wantCustomerID: "cust-99",
			wantCallID:     "call-1",
		},
	}

	for _, test := range tests {
		var capturedMD grpcContext.Metadata

		ctx := metadata.NewIncomingContext(context.Background(), test.incomingMD)
		fss := &fakeServerStream{
			ctx:     ctx,
			sendMsg: func(m interface{}) error { return nil },
			recvMsg: func(m interface{}) error { return nil },
		}

		intercept := &metadataCapture{captured: &capturedMD}
		interceptor, err := New(ctx, nil, WithIntercepts(intercept))
		if err != nil {
			t.Fatalf("TestInterceptMetadata(%s): got err == %s, want err == nil", test.name, err)
		}

		handler := func(srv interface{}, stream grpc.ServerStream) error {
			msg := &pb.HelloReq{Name: "test"}
			return stream.SendMsg(msg)
		}

		err = interceptor.Intercept(nil, fss, &grpc.StreamServerInfo{FullMethod: "/service/method"}, handler)
		if err != nil {
			t.Errorf("TestInterceptMetadata(%s): got err == %s, want err == nil", test.name, err)
			continue
		}

		if capturedMD.CustomerID != test.wantCustomerID {
			t.Errorf("TestInterceptMetadata(%s): CustomerID: got %q, want %q", test.name, capturedMD.CustomerID, test.wantCustomerID)
		}
		if capturedMD.Op != "/service/method" {
			t.Errorf("TestInterceptMetadata(%s): Op: got %q, want %q", test.name, capturedMD.Op, "/service/method")
		}
		if capturedMD.CallID == "" {
			t.Errorf("TestInterceptMetadata(%s): CallID: got empty, want non-empty", test.name)
		}
		if test.wantCallID != "" && capturedMD.CallID != test.wantCallID {
			t.Errorf("TestInterceptMetadata(%s): CallID: got %q, want %q", test.name, capturedMD.CallID, test.wantCallID)
		}
	}
}

type metadataCapture struct {
	captured *grpcContext.Metadata
}

func (m *metadataCapture) Send(ctx context.Context, md grpcContext.Metadata, ss grpc.ServerStream, msg any) error {
	*m.captured = md
	return nil
}

func (m *metadataCapture) Recv(ctx context.Context, md grpcContext.Metadata, msg any) error {
	*m.captured = md
	return nil
}

func TestStreamErrLogAndConvert(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		sendErr    error
		errConvert ErrConvert
		wantErr    bool
	}{
		{
			name:    "Error: errors.Error without converter",
			sendErr: errors.New("send failed"),
			wantErr: true,
		},
		{
			name:    "Error: errors.Error with converter",
			sendErr: errors.New("send failed"),
			errConvert: func(ctx context.Context, e errors.Error, meta grpcContext.Metadata) (*status.Status, error) {
				return status.New(codespkg.Internal, e.Error()), nil
			},
			wantErr: true,
		},
		{
			name:    "Error: errors.Error with failing converter",
			sendErr: errors.New("send failed"),
			errConvert: func(ctx context.Context, e errors.Error, meta grpcContext.Metadata) (*status.Status, error) {
				return nil, fmt.Errorf("conversion failed")
			},
			wantErr: true,
		},
		{
			name:    "Error: standard error without converter",
			sendErr: fmt.Errorf("plain error"),
			wantErr: true,
		},
		{
			name:    "Error: standard error with converter",
			sendErr: fmt.Errorf("plain error"),
			errConvert: func(ctx context.Context, e errors.Error, meta grpcContext.Metadata) (*status.Status, error) {
				return status.New(codespkg.Unknown, e.Error()), nil
			},
			wantErr: true,
		},
	}

	for _, test := range tests {
		ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("CustomerID", "12345"))
		fss := &fakeServerStream{
			ctx: ctx,
			sendMsg: func(m interface{}) error {
				return test.sendErr
			},
			recvMsg: func(m interface{}) error { return nil },
		}

		interceptor, err := New(ctx, test.errConvert)
		if err != nil {
			t.Fatalf("TestStreamErrLogAndConvert(%s): got err == %s, want err == nil", test.name, err)
		}

		handler := func(srv interface{}, stream grpc.ServerStream) error {
			return stream.SendMsg(&pb.HelloReq{Name: "test"})
		}

		err = interceptor.Intercept(nil, fss, &grpc.StreamServerInfo{FullMethod: "/service/method"}, handler)
		switch {
		case err == nil && test.wantErr:
			t.Errorf("TestStreamErrLogAndConvert(%s): got err == nil, want err != nil", test.name)
		case err != nil && !test.wantErr:
			t.Errorf("TestStreamErrLogAndConvert(%s): got err == %s, want err == nil", test.name, err)
		}
	}
}

func TestStreamMultipleIntercepts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		intercepts  []Intercept
		wantSendErr bool
		wantRecvErr bool
	}{
		{
			name: "Success: multiple intercepts all pass",
			intercepts: []Intercept{
				&testIntercept{},
				&testIntercept{},
				&testIntercept{},
			},
		},
		{
			name: "Error: second send intercept fails",
			intercepts: []Intercept{
				&testIntercept{},
				&testIntercept{sendErr: errors.New("second fails")},
				&testIntercept{},
			},
			wantSendErr: true,
		},
		{
			name: "Error: second recv intercept fails",
			intercepts: []Intercept{
				&testIntercept{},
				&testIntercept{recvErr: errors.New("second fails")},
				&testIntercept{},
			},
			wantRecvErr: true,
		},
	}

	for _, test := range tests {
		ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("CustomerID", "12345"))
		fss := &fakeServerStream{
			ctx:     ctx,
			sendMsg: func(m interface{}) error { return nil },
			recvMsg: func(m interface{}) error { return nil },
		}

		interceptor, err := New(ctx, nil, WithIntercepts(test.intercepts...))
		if err != nil {
			t.Fatalf("TestStreamMultipleIntercepts(%s): got err == %s, want err == nil", test.name, err)
		}

		handler := func(srv any, stream grpc.ServerStream) error {
			msg := &pb.HelloReq{Name: "test"}

			err := stream.SendMsg(msg)
			switch {
			case err == nil && test.wantSendErr:
				t.Errorf("TestStreamMultipleIntercepts(%s)(send): got err == nil, want err != nil", test.name)
				return nil
			case err != nil && !test.wantSendErr:
				t.Errorf("TestStreamMultipleIntercepts(%s)(send): got err == %s, want err == nil", test.name, err)
				return nil
			case err != nil:
				return nil
			}

			err = stream.RecvMsg(msg)
			switch {
			case err == nil && test.wantRecvErr:
				t.Errorf("TestStreamMultipleIntercepts(%s)(recv): got err == nil, want err != nil", test.name)
			case err != nil && !test.wantRecvErr:
				t.Errorf("TestStreamMultipleIntercepts(%s)(recv): got err == %s, want err == nil", test.name, err)
			}
			return nil
		}

		err = interceptor.Intercept(nil, fss, &grpc.StreamServerInfo{FullMethod: "/service/method"}, handler)
		if err != nil && !(test.wantSendErr || test.wantRecvErr) {
			t.Errorf("TestStreamMultipleIntercepts(%s): got err != nil, want err == nil", test.name)
		}
	}
}

func TestStreamRecvMsgError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		recvErr    error
		errConvert ErrConvert
		wantErr    bool
	}{
		{
			name:    "Error: underlying stream recv fails",
			recvErr: fmt.Errorf("stream recv error"),
			wantErr: true,
		},
		{
			name:    "Error: underlying stream recv fails with converter",
			recvErr: fmt.Errorf("stream recv error"),
			errConvert: func(ctx context.Context, e errors.Error, meta grpcContext.Metadata) (*status.Status, error) {
				return status.New(codespkg.Unavailable, e.Error()), nil
			},
			wantErr: true,
		},
	}

	for _, test := range tests {
		ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("CustomerID", "12345"))
		fss := &fakeServerStream{
			ctx:     ctx,
			sendMsg: func(m any) error { return nil },
			recvMsg: func(m any) error { return test.recvErr },
		}

		interceptor, err := New(ctx, test.errConvert)
		if err != nil {
			t.Fatalf("TestStreamRecvMsgError(%s): got err == %s, want err == nil", test.name, err)
		}

		handler := func(srv any, stream grpc.ServerStream) error {
			msg := &pb.HelloReq{Name: "test"}
			return stream.RecvMsg(msg)
		}

		err = interceptor.Intercept(nil, fss, &grpc.StreamServerInfo{FullMethod: "/service/method"}, handler)
		switch {
		case err == nil && test.wantErr:
			t.Errorf("TestStreamRecvMsgError(%s): got err == nil, want err != nil", test.name)
		case err != nil && !test.wantErr:
			t.Errorf("TestStreamRecvMsgError(%s): got err == %s, want err == nil", test.name, err)
		}
	}
}

func TestStreamHandlerErrorsFailClosed(t *testing.T) {
	t.Parallel()

	sanitize := func(ctx context.Context, e errors.Error, meta grpcContext.Metadata) (*status.Status, error) {
		return status.New(codespkg.Internal, "sanitized"), nil
	}

	tests := []struct {
		name       string
		recvErr    error
		handler    grpc.StreamHandler
		errConvert ErrConvert
		wantCode   codespkg.Code
		wantMsg    string
	}{
		{
			name: "Error: plain handler error goes through the converter",
			handler: func(srv any, stream grpc.ServerStream) error {
				return fmt.Errorf("db password=hunter2")
			},
			errConvert: sanitize,
			wantCode:   codespkg.Internal,
			wantMsg:    "sanitized",
		},
		{
			name: "Error: converter returning a nil status fails closed",
			handler: func(srv any, stream grpc.ServerStream) error {
				return fmt.Errorf("db password=hunter2")
			},
			errConvert: func(ctx context.Context, e errors.Error, meta grpcContext.Metadata) (*status.Status, error) {
				return nil, nil
			},
			wantCode: codespkg.Internal,
			wantMsg:  "internal error",
		},
		{
			name: "Error: handler panic is recovered",
			handler: func(srv any, stream grpc.ServerStream) error {
				panic("boom")
			},
			wantCode: codespkg.Internal,
			wantMsg:  "internal error",
		},
		{
			name: "Error: handler panic with an error does not send the error",
			handler: func(srv any, stream grpc.ServerStream) error {
				panic(fmt.Errorf("db password=hunter2"))
			},
			wantCode: codespkg.Internal,
			wantMsg:  "internal error",
		},
		{
			name: "Error: handler panic(nil) is recovered",
			handler: func(srv any, stream grpc.ServerStream) error {
				panic(nil)
			},
			wantCode: codespkg.Internal,
			wantMsg:  "internal error",
		},
		{
			name: "Error: converter panic is recovered",
			handler: func(srv any, stream grpc.ServerStream) error {
				return fmt.Errorf("db password=hunter2")
			},
			errConvert: func(ctx context.Context, e errors.Error, meta grpcContext.Metadata) (*status.Status, error) {
				panic(e)
			},
			wantCode: codespkg.Internal,
			wantMsg:  "internal error",
		},
		{
			name:    "Success: io.EOF from RecvMsg is returned unchanged",
			recvErr: io.EOF,
			handler: func(srv any, stream grpc.ServerStream) error {
				if err := stream.RecvMsg(&pb.HelloReq{}); err != io.EOF {
					return fmt.Errorf("got %v, want io.EOF", err)
				}
				return nil
			},
			errConvert: sanitize,
			wantCode:   codespkg.OK,
		},
	}

	for _, test := range tests {
		ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("CustomerID", "12345"))
		fss := &fakeServerStream{
			ctx:     ctx,
			sendMsg: func(m any) error { return nil },
			recvMsg: func(m any) error { return test.recvErr },
		}
		interceptor, err := New(ctx, test.errConvert)
		if err != nil {
			t.Fatalf("TestStreamHandlerErrorsFailClosed(%s): got err == %s, want err == nil", test.name, err)
		}

		err = interceptor.Intercept(nil, fss, &grpc.StreamServerInfo{FullMethod: "/service/method"}, test.handler)
		st, _ := status.FromError(err)
		if st.Code() != test.wantCode || (test.wantMsg != "" && st.Message() != test.wantMsg) {
			t.Errorf(
				"TestStreamHandlerErrorsFailClosed(%s): got %v, want code %v msg %q",
				test.name, err, test.wantCode, test.wantMsg,
			)
		}
	}
}

// TestStreamClientStreamingLog checks that a client-streaming handler sees io.EOF itself, not a wrapped error, and
// that the handler's error is logged once with the call attributes once.
func TestStreamClientStreamingLog(t *testing.T) {
	// Do not do t.Parallel(), this replaces the default logger.

	buff := &bytes.Buffer{}
	prev := log.Default()
	log.Set(slog.New(slog.NewJSONHandler(buff, nil)))
	t.Cleanup(func() { log.Set(prev) })

	ctx := metadata.NewIncomingContext(
		context.Background(),
		metadata.Pairs("CallID", "call-id-1", "CustomerID", "customer-1"),
	)
	msgs := 2
	fss := &fakeServerStream{
		ctx:     ctx,
		sendMsg: func(m any) error { return nil },
		recvMsg: func(m any) error {
			if msgs == 0 {
				return io.EOF
			}
			msgs--
			return nil
		},
	}
	interceptor, err := New(ctx, nil)
	if err != nil {
		t.Fatalf("TestStreamClientStreamingLog: got err == %s, want err == nil", err)
	}

	sawEOF := false
	handler := func(srv any, stream grpc.ServerStream) error {
		for {
			err := stream.RecvMsg(&pb.HelloReq{})
			if err == io.EOF {
				sawEOF = true
				return fmt.Errorf("handler failed")
			}
			if err != nil {
				return err
			}
		}
	}
	err = interceptor.Intercept(nil, fss, &grpc.StreamServerInfo{FullMethod: "/service/method"}, handler)
	if err == nil {
		t.Errorf("TestStreamClientStreamingLog: got err == nil, want err != nil")
	}
	if !sawEOF {
		t.Errorf("TestStreamClientStreamingLog: handler did not get io.EOF from RecvMsg")
	}

	got := buff.String()
	if n := strings.Count(got, "\n"); n != 1 {
		t.Errorf("TestStreamClientStreamingLog: got %d log records, want 1: %s", n, got)
	}
	if strings.Contains(got, "EOF") || !strings.Contains(got, "handler failed") {
		t.Errorf("TestStreamClientStreamingLog: got log %s, want only the handler error logged", got)
	}
	for _, attr := range []string{`"CallID":"call-id-1"`, `"CustomerID":"customer-1"`} {
		if n := strings.Count(got, attr); n != 1 {
			t.Errorf("TestStreamClientStreamingLog: got %d %s in log %s, want 1", n, attr, got)
		}
	}
}

type panicHandler struct{ slog.Handler }

func (panicHandler) Handle(context.Context, slog.Record) error { panic("log handler panic") }

// TestStreamPanicLog checks that a recovered panic or runtime.Goexit() is logged with a stack trace and the call
// attributes, and that a panic while logging does not escape the interceptor.
func TestStreamPanicLog(t *testing.T) {
	// Do not do t.Parallel(), this replaces the default logger.

	buff := &bytes.Buffer{}
	prev := log.Default()
	t.Cleanup(func() { log.Set(prev) })

	tests := []struct {
		name    string
		handler grpc.StreamHandler
		logger  slog.Handler
		// want is the text the log should contain. If empty, nothing is checked in the log.
		want string
	}{
		{
			name:    "panic is logged with a stack trace",
			handler: func(srv any, stream grpc.ServerStream) error { panic("boom") },
			want:    "panic in RPC /service/method: boom",
		},
		{
			name: "runtime.Goexit() is logged",
			handler: func(srv any, stream grpc.ServerStream) error {
				runtime.Goexit()
				return nil
			},
			want: "RPC /service/method called runtime.Goexit()",
		},
		{
			name:    "panic in the logger is recovered",
			handler: func(srv any, stream grpc.ServerStream) error { panic("boom") },
			logger:  panicHandler{slog.NewJSONHandler(buff, nil)},
		},
	}

	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("CallID", "call-id-1"))
	for _, test := range tests {
		buff.Reset()
		if test.logger != nil {
			log.Set(slog.New(test.logger))
		} else {
			log.Set(slog.New(slog.NewJSONHandler(buff, nil)))
		}
		fss := &fakeServerStream{ctx: ctx}
		interceptor, err := New(ctx, nil)
		if err != nil {
			t.Fatalf("TestStreamPanicLog(%s): got err == %s, want err == nil", test.name, err)
		}

		// runtime.Goexit() ends the goroutine, so the call is done in its own goroutine.
		var gotErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			gotErr = interceptor.Intercept(nil, fss, &grpc.StreamServerInfo{FullMethod: "/service/method"}, test.handler)
		}()
		<-done

		if test.want == "" {
			if status.Code(gotErr) != codespkg.Internal {
				t.Errorf("TestStreamPanicLog(%s): got err %v, want codes.Internal", test.name, gotErr)
			}
			continue
		}
		got := buff.String()
		for _, want := range []string{test.want, `"StackTrace":`, `"CallID":"call-id-1"`} {
			if !strings.Contains(got, want) {
				t.Errorf("TestStreamPanicLog(%s): got log %s, want it to contain %q", test.name, got, want)
			}
		}
	}
}
