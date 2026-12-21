package unary

import (
	"bytes"
	"encoding/json"
	"fmt"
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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type TestCat uint8

const (
	UnknownCat TestCat = 0
	CatReq     TestCat = 1
)

func (t TestCat) Category() string {
	if t == 0 {
		return "Unknown"
	}
	if t == 1 {
		return "Request"
	}
	return ""
}

type TestType uint8

const (
	UnknownType    TestType = 0
	TypeBadRequest TestType = 1
)

func (t TestType) Type() string {
	if t == 0 {
		return "Unknown"
	}
	if t == 1 {
		return "BadRequest"
	}
	return ""
}

func TestIntercept(t *testing.T) {
	t.Parallel()

	var resultCtx context.Context

	tests := []struct {
		name       string
		ctx        context.Context
		handler    grpc.UnaryHandler
		wantErr    bool
		customerID string
		wantCallID string
	}{
		{
			name: "Success: valid metadata and successful handler",
			ctx:  metadata.NewIncomingContext(context.Background(), metadata.Pairs("customerID", "12345")),
			handler: func(ctx context.Context, req any) (any, error) {
				resultCtx = ctx
				return "response", nil
			},
			customerID: "12345",
		},
		{
			name: "Success: no metadata",
			ctx:  context.Background(),
			handler: func(ctx context.Context, req any) (any, error) {
				resultCtx = ctx
				return "response", nil
			},
			customerID: "",
		},
		{
			name: "Error: handler returns error",
			ctx:  metadata.NewIncomingContext(context.Background(), metadata.Pairs("customerID", "12345")),
			handler: func(ctx context.Context, req any) (any, error) {
				resultCtx = ctx
				return nil, status.Error(13, "handler error")
			},
			wantErr:    true,
			customerID: "12345",
		},
		{
			name: "Success: CallID does not affect CustomerID",
			ctx:  metadata.NewIncomingContext(context.Background(), metadata.Pairs("CallID", "call-1")),
			handler: func(ctx context.Context, req any) (any, error) {
				resultCtx = ctx
				return "response", nil
			},
			customerID: "",
			wantCallID: "call-1",
		},
		{
			name: "Success: CustomerID extracted even when CallID present",
			ctx:  metadata.NewIncomingContext(context.Background(), metadata.Pairs("CallID", "call-1", "CustomerID", "cust-99")),
			handler: func(ctx context.Context, req any) (any, error) {
				resultCtx = ctx
				return "response", nil
			},
			customerID: "cust-99",
			wantCallID: "call-1",
		},
	}

	info := &grpc.UnaryServerInfo{
		FullMethod: "/service/method",
	}
	req := &pb.HelloReq{Name: "world"}

	for _, test := range tests {
		unary, err := New(t.Context(), nil)
		if err != nil {
			t.Errorf("TestUnaryIntercept(%s): Failed to create unary interceptor: %v", test.name, err)
			continue
		}

		_, err = unary.Intercept(test.ctx, req, info, test.handler)

		switch {
		case err == nil && test.wantErr:
			t.Errorf("TestUnaryIntercept(%s): got err == nil, want err != nil", test.name)
			continue
		case err != nil && !test.wantErr:
			t.Errorf("TestUnaryIntercept(%s): got err == %s, want err == nil", test.name, err)
			continue
		case err != nil:
			// A gRPC status returned by the handler is sent to the client unchanged.
			if st, ok := status.FromError(err); !ok || st.Code() != codes.Internal || st.Message() != "handler error" {
				t.Errorf("TestUnaryIntercept(%s): got err %v, want the handler's status unchanged", test.name, err)
			}
			continue
		}

		gMeta := grpcContext.GetMetadata(resultCtx)
		if test.customerID != gMeta.CustomerID {
			t.Errorf("TestUnaryIntercept(%s): customerID: got %v, want %v", test.name, gMeta.CustomerID, test.customerID)
		}
		if gMeta.Op != info.FullMethod {
			t.Errorf("TestUnaryIntercept(%s): method: got %v, want %v", test.name, gMeta.Op, info.FullMethod)
		}
		if gMeta.CallID == "" {
			t.Errorf("TestUnaryIntercept(%s): callID: got empty, want non-empty", test.name)
		}
		if test.wantCallID != "" && gMeta.CallID != test.wantCallID {
			t.Errorf("TestUnaryIntercept(%s): callID: got %q, want %q", test.name, gMeta.CallID, test.wantCallID)
		}
	}
}

// testIntercept is a test implementation of the Intercept function
type testIntercept struct {
	returnErr    error
	modifyReq    bool
	called       bool
	receivedReq  any
	receivedMeta grpcContext.Metadata
}

func (t *testIntercept) intercept(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
	t.called = true
	t.receivedReq = req
	md := grpcContext.GetMetadata(ctx)
	t.receivedMeta = md

	if t.returnErr != nil {
		return nil, t.returnErr
	}

	if t.modifyReq {
		// Modify the request to test that changes are passed through
		if helloReq, ok := req.(*pb.HelloReq); ok {
			return handler(ctx, &pb.HelloReq{Name: helloReq.Name + "_modified"})
		}
	}

	return handler(ctx, req)
}

func TestErrLogAndConvertReturnsNilResp(t *testing.T) {
	t.Parallel()

	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("customerID", "12345"))
	info := &grpc.UnaryServerInfo{FullMethod: "/service/method"}
	req := &pb.HelloReq{Name: "world"}

	tests := []struct {
		name       string
		handler    grpc.UnaryHandler
		errConvert ErrConvert
	}{
		{
			name: "Error: handler returns errors.Error without converter",
			handler: func(ctx context.Context, req any) (any, error) {
				return "should-not-be-returned", errors.E(ctx, CatReq, TypeBadRequest, fmt.Errorf("handler error"))
			},
			errConvert: nil,
		},
		{
			name: "Error: handler returns errors.Error with converter",
			handler: func(ctx context.Context, req any) (any, error) {
				return "should-not-be-returned", errors.E(ctx, CatReq, TypeBadRequest, fmt.Errorf("handler error"))
			},
			errConvert: func(ctx context.Context, e errors.Error, meta grpcContext.Metadata) (*status.Status, error) {
				return status.New(codes.Internal, e.Error()), nil
			},
		},
		{
			name: "Error: handler returns errors.Error with failing converter",
			handler: func(ctx context.Context, req any) (any, error) {
				return "should-not-be-returned", errors.E(ctx, CatReq, TypeBadRequest, fmt.Errorf("handler error"))
			},
			errConvert: func(ctx context.Context, e errors.Error, meta grpcContext.Metadata) (*status.Status, error) {
				return nil, fmt.Errorf("conversion failed")
			},
		},
		{
			name: "Error: handler returns standard error",
			handler: func(ctx context.Context, req any) (any, error) {
				return "should-not-be-returned", fmt.Errorf("standard error")
			},
			errConvert: nil,
		},
	}

	for _, test := range tests {
		unary, err := New(ctx, test.errConvert)
		if err != nil {
			t.Fatalf("TestErrLogAndConvertReturnsNilResp(%s): got err == %s, want err == nil", test.name, err)
		}

		resp, err := unary.Intercept(ctx, req, info, test.handler)
		if err == nil {
			t.Errorf("TestErrLogAndConvertReturnsNilResp(%s): got err == nil, want err != nil", test.name)
			continue
		}
		if resp != nil {
			t.Errorf("TestErrLogAndConvertReturnsNilResp(%s): got resp == %v, want nil when error is returned", test.name, resp)
		}
	}
}

func TestWithIntercept(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		intercepts   []*testIntercept
		ctx          context.Context
		wantErr      bool
		customerID   string
		expectCalled int
	}{
		{
			name: "Single successful intercept",
			intercepts: []*testIntercept{
				{returnErr: nil},
			},
			ctx:          metadata.NewIncomingContext(context.Background(), metadata.Pairs("customerID", "12345")),
			wantErr:      false,
			customerID:   "12345",
			expectCalled: 1,
		},
		{
			name: "Multiple successful intercepts",
			intercepts: []*testIntercept{
				{returnErr: nil},
				{returnErr: nil},
				{returnErr: nil},
			},
			ctx:          metadata.NewIncomingContext(context.Background(), metadata.Pairs("customerID", "12345")),
			wantErr:      false,
			customerID:   "12345",
			expectCalled: 3,
		},
		{
			name: "First intercept returns error",
			intercepts: []*testIntercept{
				{returnErr: errors.New("intercept error")},
				{returnErr: nil}, // This should not be called
			},
			ctx:          metadata.NewIncomingContext(context.Background(), metadata.Pairs("customerID", "12345")),
			wantErr:      true,
			customerID:   "12345",
			expectCalled: 1,
		},
		{
			name: "Second intercept returns error",
			intercepts: []*testIntercept{
				{returnErr: nil},
				{returnErr: errors.New("second intercept error")},
				{returnErr: nil}, // This should not be called
			},
			ctx:          metadata.NewIncomingContext(context.Background(), metadata.Pairs("customerID", "12345")),
			wantErr:      true,
			customerID:   "12345",
			expectCalled: 2,
		},
		{
			name: "Intercept modifies request",
			intercepts: []*testIntercept{
				{modifyReq: true},
			},
			ctx:          metadata.NewIncomingContext(context.Background(), metadata.Pairs("customerID", "12345")),
			wantErr:      false,
			customerID:   "12345",
			expectCalled: 1,
		},
		{
			name: "No metadata",
			intercepts: []*testIntercept{
				{returnErr: nil},
			},
			ctx:          context.Background(),
			wantErr:      false,
			customerID:   "",
			expectCalled: 1,
		},
		{
			name:         "Empty intercepts",
			intercepts:   nil,
			ctx:          metadata.NewIncomingContext(context.Background(), metadata.Pairs("customerID", "12345")),
			wantErr:      false,
			customerID:   "12345",
			expectCalled: 0,
		},
	}

	info := &grpc.UnaryServerInfo{
		FullMethod: "/service/method",
	}
	req := &pb.HelloReq{Name: "world"}

	// Simple handler that just returns success
	handler := func(ctx context.Context, req any) (any, error) {
		return "response", nil
	}

	for _, test := range tests {
		intercepts := make([]grpc.UnaryServerInterceptor, len(test.intercepts))
		for i, ti := range test.intercepts {
			intercepts[i] = ti.intercept
		}

		unary, err := New(context.Background(), nil, WithIntercept(intercepts...))
		if err != nil {
			t.Errorf("TestWithIntercept(%s): Failed to create unary interceptor: %v", test.name, err)
			continue
		}

		_, err = unary.Intercept(test.ctx, req, info, handler)
		switch {
		case err == nil && test.wantErr:
			t.Errorf("TestWithIntercept(%s): got err == nil, want err != nil", test.name)
			continue
		case err != nil && !test.wantErr:
			t.Errorf("TestWithIntercept(%s): got err != nil, want err == nil", test.name)
			continue
		}

		calledCount := 0
		for i, ti := range test.intercepts {
			if ti.called {
				calledCount++
				if ti.receivedMeta.CustomerID != test.customerID {
					t.Errorf("TestWithIntercept(%s): Intercept %d: expected customerID %s, got %s", test.name, i, test.customerID, ti.receivedMeta.CustomerID)
				}
				if ti.receivedMeta.Op != info.FullMethod {
					t.Errorf("TestWithIntercept(%s): Intercept %d: expected method %s, got %s", test.name, i, info.FullMethod, ti.receivedMeta.Op)
				}
				if ti.receivedMeta.CallID == "" {
					t.Errorf("TestWithIntercept(%s): Intercept %d: expected non-empty callID", test.name, i)
				}
			}
		}

		if calledCount != test.expectCalled {
			t.Errorf("TestWithIntercept(%s): Expected %d intercepts to be called, but %d were called", test.name, test.expectCalled, calledCount)
		}
	}
}

func TestWithInterceptRequestModification(t *testing.T) {
	t.Parallel()

	var finalReq any

	handler := func(ctx context.Context, req any) (any, error) {
		finalReq = req
		return "response", nil
	}

	tests := []struct {
		name            string
		intercepts      []*testIntercept
		originalReqName string
		expectedReqName string
	}{
		{
			name: "Single modification",
			intercepts: []*testIntercept{
				{modifyReq: true},
			},
			originalReqName: "world",
			expectedReqName: "world_modified",
		},
		{
			name: "Chain of modifications",
			intercepts: []*testIntercept{
				{modifyReq: true}, // world -> world_modified
				{modifyReq: true}, // world_modified -> world_modified_modified
			},
			originalReqName: "world",
			expectedReqName: "world_modified_modified",
		},
		{
			name: "No modification",
			intercepts: []*testIntercept{
				{modifyReq: false},
			},
			originalReqName: "world",
			expectedReqName: "world",
		},
	}

	info := &grpc.UnaryServerInfo{FullMethod: "/service/method"}
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("customerID", "12345"))

	for _, test := range tests {
		req := &pb.HelloReq{Name: test.originalReqName}

		intercepts := make([]grpc.UnaryServerInterceptor, len(test.intercepts))
		for i, ti := range test.intercepts {
			intercepts[i] = ti.intercept
		}

		unary, err := New(context.Background(), nil, WithIntercept(intercepts...))
		if err != nil {
			t.Errorf("TestWithInterceptRequestModification(%s): Failed to create unary interceptor: %v", test.name, err)
			continue
		}

		_, err = unary.Intercept(ctx, req, info, handler)
		if err != nil {
			t.Errorf("TestWithInterceptRequestModification(%s): Unexpected error: %v", test.name, err)
			continue
		}

		if helloReq, ok := finalReq.(*pb.HelloReq); ok {
			if helloReq.Name != test.expectedReqName {
				t.Errorf("TestWithInterceptRequestModification(%s): Expected final request name '%s', got '%s'", test.name, test.expectedReqName, helloReq.Name)
			}
		} else {
			t.Errorf("TestWithInterceptRequestModification(%s): Expected final request to be *pb.HelloReq, got %T", test.name, finalReq)
		}
	}
}

func TestWithInterceptNilIntercept(t *testing.T) {
	t.Parallel()

	// Test that WithIntercept rejects nil intercepts
	_, err := New(context.Background(), nil, WithIntercept(nil))
	if err == nil {
		t.Error("Expected error when passing nil intercept, got none")
	}

	validIntercept := func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
		return handler(ctx, req)
	}

	_, err = New(context.Background(), nil, WithIntercept(validIntercept, nil))
	if err == nil {
		t.Error("Expected error when passing nil intercept in list, got none")
	}
}

func TestWithInterceptErrorConversion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		err         error
		errConvert  ErrConvert
		wantStatus  bool
		wantCode    uint32
		wantMessage string
		wantErr     bool
	}{
		{
			name: "Custom errors.Error with conversion using error details",
			err:  errors.E(context.Background(), CatReq, TypeBadRequest, fmt.Errorf("custom intercept error")),
			errConvert: func(ctx context.Context, e errors.Error, meta grpcContext.Metadata) (*status.Status, error) {
				return status.New(codes.Internal, fmt.Sprintf("converted: %s for %s", e.Error(), meta.Op)), nil
			},
			wantStatus:  true,
			wantCode:    uint32(codes.Internal),
			wantMessage: "converted: custom intercept error for /service/method",
			wantErr:     true,
		},
		{
			name: "Custom errors.Error with conversion failure",
			err:  errors.E(context.Background(), CatReq, TypeBadRequest, fmt.Errorf("custom intercept error")),
			errConvert: func(ctx context.Context, e errors.Error, meta grpcContext.Metadata) (*status.Status, error) {
				return nil, fmt.Errorf("conversion failed for error: %s", e.Error())
			},
			wantStatus:  true,
			wantCode:    uint32(codes.Internal),
			wantMessage: "internal error",
			wantErr:     true,
		},
		{
			name: "Standard error",
			err:  fmt.Errorf("standard error"),
			errConvert: func(ctx context.Context, e errors.Error, meta grpcContext.Metadata) (*status.Status, error) {
				return status.New(codes.Unknown, fmt.Sprintf("wrapped error: %s", e.Error())), nil
			},
			wantStatus:  true,
			wantCode:    uint32(codes.Unknown),
			wantMessage: "wrapped error: standard error",
			wantErr:     true,
		},
		{
			name:        "Custom errors.Error without converter",
			err:         errors.E(context.Background(), CatReq, TypeBadRequest, fmt.Errorf("custom intercept error")),
			errConvert:  nil,
			wantStatus:  false,
			wantCode:    0,
			wantMessage: "custom intercept error",
			wantErr:     true,
		},
		{
			name:        "Standard error without converter",
			err:         fmt.Errorf("standard error"),
			errConvert:  nil,
			wantStatus:  false,
			wantCode:    0,
			wantMessage: "standard error",
			wantErr:     true,
		},
		{
			name: "Custom errors.Error with metadata-based conversion",
			err:  errors.E(context.Background(), CatReq, TypeBadRequest, fmt.Errorf("access denied")),
			errConvert: func(ctx context.Context, e errors.Error, meta grpcContext.Metadata) (*status.Status, error) {
				// Use metadata to customize the error response
				code := codes.PermissionDenied
				if meta.CustomerID != "" {
					return status.New(code, fmt.Sprintf("Customer %s: %s", meta.CustomerID, e.Error())), nil
				}
				return status.New(code, e.Error()), nil
			},
			wantStatus:  true,
			wantCode:    uint32(codes.PermissionDenied),
			wantMessage: "Customer 12345: access denied",
			wantErr:     true,
		},
	}

	info := &grpc.UnaryServerInfo{FullMethod: "/service/method"}
	req := &pb.HelloReq{Name: "world"}
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("customerID", "12345"))

	handler := func(ctx context.Context, req any) (any, error) {
		return "response", nil
	}

	for _, test := range tests {
		intercept := func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
			if test.err != nil {
				return nil, test.err
			}
			return handler(ctx, req)
		}

		unary, err := New(context.Background(), test.errConvert, WithIntercept(intercept))
		if err != nil {
			t.Errorf("TestWithInterceptErrorConversion(%s): Failed to create unary interceptor: %v", test.name, err)
			continue
		}

		_, err = unary.Intercept(ctx, req, info, handler)
		switch {
		case err == nil && test.wantErr:
			t.Errorf("TestWithInterceptErrorConversion(%s): got err == nil, want err != nil", test.name)
			continue
		case err != nil && !test.wantErr:
			t.Errorf("TestWithInterceptErrorConversion(%s): got err != nil, want err == nil", test.name)
			continue
		}

		if test.wantStatus {
			st, ok := status.FromError(err)
			if !ok {
				t.Errorf("TestWithInterceptErrorConversion(%s): Expected gRPC status error after conversion, got: %T", test.name, err)
				continue
			}

			if uint32(st.Code()) != test.wantCode {
				t.Errorf("TestWithInterceptErrorConversion(%s): Expected status code %d, got %d", test.name, test.wantCode, st.Code())
			}
			if st.Message() != test.wantMessage {
				t.Errorf("TestWithInterceptErrorConversion(%s): Expected message '%s', got '%s'", test.name, test.wantMessage, st.Message())
			}
			continue
		}

		if err.Error() != test.wantMessage {
			t.Errorf("TestWithInterceptErrorConversion(%s): Expected error message '%s', got '%s'", test.name, test.wantMessage, err.Error())
		}
	}
}

func TestInterceptFailsClosed(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		handler    grpc.UnaryHandler
		errConvert ErrConvert
		wantCode   codes.Code
		wantMsg    string
	}{
		{
			name: "Error: plain handler error goes through the converter",
			handler: func(ctx context.Context, req any) (any, error) {
				return nil, fmt.Errorf("db password=hunter2")
			},
			errConvert: func(ctx context.Context, e errors.Error, meta grpcContext.Metadata) (*status.Status, error) {
				return status.New(codes.Internal, "sanitized"), nil
			},
			wantCode: codes.Internal,
			wantMsg:  "sanitized",
		},
		{
			name: "Error: converter returning a nil status fails closed",
			handler: func(ctx context.Context, req any) (any, error) {
				return nil, fmt.Errorf("db password=hunter2")
			},
			errConvert: func(ctx context.Context, e errors.Error, meta grpcContext.Metadata) (*status.Status, error) {
				return nil, nil
			},
			wantCode: codes.Internal,
			wantMsg:  "internal error",
		},
		{
			name: "Error: handler panic is recovered",
			handler: func(ctx context.Context, req any) (any, error) {
				panic("boom")
			},
			wantCode: codes.Internal,
			wantMsg:  "internal error",
		},
		{
			name: "Error: handler panic with an error does not send the error",
			handler: func(ctx context.Context, req any) (any, error) {
				panic(fmt.Errorf("db password=hunter2"))
			},
			wantCode: codes.Internal,
			wantMsg:  "internal error",
		},
		{
			name: "Error: handler panic(nil) is recovered",
			handler: func(ctx context.Context, req any) (any, error) {
				panic(nil)
			},
			wantCode: codes.Internal,
			wantMsg:  "internal error",
		},
		{
			name: "Error: converter panic is recovered",
			handler: func(ctx context.Context, req any) (any, error) {
				return nil, fmt.Errorf("db password=hunter2")
			},
			errConvert: func(ctx context.Context, e errors.Error, meta grpcContext.Metadata) (*status.Status, error) {
				panic(e)
			},
			wantCode: codes.Internal,
			wantMsg:  "internal error",
		},
	}

	info := &grpc.UnaryServerInfo{FullMethod: "/service/method"}
	for _, test := range tests {
		unary, err := New(t.Context(), test.errConvert)
		if err != nil {
			t.Fatalf("TestInterceptFailsClosed(%s): got err == %s, want err == nil", test.name, err)
		}

		resp, err := unary.Intercept(context.Background(), &pb.HelloReq{Name: "world"}, info, test.handler)
		if resp != nil {
			t.Errorf("TestInterceptFailsClosed(%s): got resp %v, want nil", test.name, resp)
		}
		st, _ := status.FromError(err)
		if st.Code() != test.wantCode || st.Message() != test.wantMsg {
			t.Errorf(
				"TestInterceptFailsClosed(%s): got %v, want code %v msg %q",
				test.name, err, test.wantCode, test.wantMsg,
			)
		}
	}
}

// TestInterceptRequestLog checks that a failed RPC logs the request once, and that WithReqConvert() replaces the
// conversion or disables request logging.
func TestInterceptRequestLog(t *testing.T) {
	// Do not do t.Parallel(), this replaces the default logger.

	buff := &bytes.Buffer{}
	prev := log.Default()
	log.Set(slog.New(slog.NewJSONHandler(buff, nil)))
	t.Cleanup(func() { log.Set(prev) })

	custom := func(ctx context.Context, req any) string { return "custom-request" }
	tests := []struct {
		name string
		opts []Option
		// want is the request text that should be logged once. If empty, no request should be logged.
		want string
	}{
		{name: "Success: default converter", want: "world"},
		{name: "Success: custom converter", opts: []Option{WithReqConvert(custom)}, want: "custom-request"},
		{name: "Success: nil converter disables request logging", opts: []Option{WithReqConvert(nil)}},
	}

	info := &grpc.UnaryServerInfo{FullMethod: "/service/method"}
	// The handler creates the error with the ctx it was given, so the error has already captured TestAttr.
	ctx := context.AddAttrs(context.Background(), slog.String("TestAttr", "test-value"))
	handler := func(ctx context.Context, req any) (any, error) {
		return nil, errors.E(ctx, nil, nil, fmt.Errorf("failed"))
	}

	for _, test := range tests {
		buff.Reset()
		unary, err := New(t.Context(), nil, test.opts...)
		if err != nil {
			t.Fatalf("TestInterceptRequestLog(%s): got err == %s, want err == nil", test.name, err)
		}
		if _, err := unary.Intercept(ctx, &pb.HelloReq{Name: "world"}, info, handler); err == nil {
			t.Fatalf("TestInterceptRequestLog(%s): got err == nil, want err != nil", test.name)
		}

		got := buff.Bytes()
		wantRequests := 0
		if test.want != "" {
			wantRequests = 1
		}
		if n := bytes.Count(got, []byte(`"Request":`)); n != wantRequests {
			t.Errorf(
				"TestInterceptRequestLog(%s): got %d Request attributes in %s, want %d",
				test.name, n, got, wantRequests,
			)
		}
		if test.want != "" && !bytes.Contains(got, []byte(test.want)) {
			t.Errorf(
				"TestInterceptRequestLog(%s): got %s, want the logged request to contain %q",
				test.name, got, test.want,
			)
		}
		if test.want == "" && bytes.Contains(got, []byte("world")) {
			t.Errorf("TestInterceptRequestLog(%s): got %s, want the request not logged", test.name, got)
		}
		if n := bytes.Count(got, []byte(`"TestAttr":`)); n != 1 {
			t.Errorf("TestInterceptRequestLog(%s): got %d TestAttr attributes in %s, want 1", test.name, n, got)
		}
	}
}

// TestInterceptErrorLogCategory checks that an errors.Error wrapped by fmt.Errorf is logged with its own Category
// and log level instead of Unknown.
func TestInterceptErrorLogCategory(t *testing.T) {
	// Do not do t.Parallel(), this replaces the default logger.

	buff := &bytes.Buffer{}
	prev := log.Default()
	log.Set(slog.New(slog.NewJSONHandler(buff, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { log.Set(prev) })

	ctx := t.Context()
	base := errors.E(ctx, CatReq, TypeBadRequest, fmt.Errorf("bad"), errors.WithLogLevel(slog.LevelWarn))

	tests := []struct {
		name         string
		err          error
		wantCategory string
		wantLevel    string
	}{
		{
			name:         "Success: an errors.Error is logged with its Category and level",
			err:          base,
			wantCategory: "Request",
			wantLevel:    "WARN",
		},
		{
			name:         "Success: an fmt.Errorf wrapped errors.Error is logged with its Category and level",
			err:          fmt.Errorf("handler: %w", base),
			wantCategory: "Request",
			wantLevel:    "WARN",
		},
		{
			name:         "Success: a plain error is logged as Unknown at the error level",
			err:          fmt.Errorf("plain"),
			wantCategory: "Unknown",
			wantLevel:    "ERROR",
		},
	}

	info := &grpc.UnaryServerInfo{FullMethod: "/service/method"}
	for _, test := range tests {
		buff.Reset()
		unary, err := New(t.Context(), nil, WithReqConvert(nil))
		if err != nil {
			t.Fatalf("TestInterceptErrorLogCategory(%s): got err == %s, want err == nil", test.name, err)
		}
		handler := func(ctx context.Context, req any) (any, error) { return nil, test.err }
		if _, err := unary.Intercept(ctx, &pb.HelloReq{Name: "world"}, info, handler); err == nil {
			t.Fatalf("TestInterceptErrorLogCategory(%s): got err == nil, want err != nil", test.name)
		}

		var rec struct {
			Level    string
			Category string
		}
		if err := json.Unmarshal(bytes.TrimSpace(buff.Bytes()), &rec); err != nil {
			t.Fatalf("TestInterceptErrorLogCategory(%s): could not decode log %s: %s", test.name, buff.Bytes(), err)
		}
		if rec.Category != test.wantCategory {
			t.Errorf("TestInterceptErrorLogCategory(%s): got Category == %q, want %q", test.name, rec.Category, test.wantCategory)
		}
		if rec.Level != test.wantLevel {
			t.Errorf("TestInterceptErrorLogCategory(%s): got level == %q, want %q", test.name, rec.Level, test.wantLevel)
		}
	}
}

type panicHandler struct{ slog.Handler }

func (panicHandler) Handle(context.Context, slog.Record) error { panic("log handler panic") }

// TestInterceptPanicLog checks that a recovered panic or runtime.Goexit() is logged with a stack trace, and that a
// panic while logging does not escape the interceptor.
func TestInterceptPanicLog(t *testing.T) {
	// Do not do t.Parallel(), this replaces the default logger.

	buff := &bytes.Buffer{}
	prev := log.Default()
	t.Cleanup(func() { log.Set(prev) })

	info := &grpc.UnaryServerInfo{FullMethod: "/service/method"}
	tests := []struct {
		name    string
		handler grpc.UnaryHandler
		logger  slog.Handler
		// want is the text the log should contain. If empty, nothing is checked in the log.
		want string
	}{
		{
			name:    "panic is logged with a stack trace",
			handler: func(ctx context.Context, req any) (any, error) { panic("boom") },
			want:    "panic in RPC /service/method: boom",
		},
		{
			name: "runtime.Goexit() is logged",
			handler: func(ctx context.Context, req any) (any, error) {
				runtime.Goexit()
				return nil, nil
			},
			want: "RPC /service/method called runtime.Goexit()",
		},
		{
			name:    "panic in the logger is recovered",
			handler: func(ctx context.Context, req any) (any, error) { panic("boom") },
			logger:  panicHandler{slog.NewJSONHandler(buff, nil)},
		},
	}

	for _, test := range tests {
		buff.Reset()
		if test.logger != nil {
			log.Set(slog.New(test.logger))
		} else {
			log.Set(slog.New(slog.NewJSONHandler(buff, nil)))
		}
		unary, err := New(t.Context(), nil)
		if err != nil {
			t.Fatalf("TestInterceptPanicLog(%s): got err == %s, want err == nil", test.name, err)
		}

		// runtime.Goexit() ends the goroutine, so the call is done in its own goroutine.
		var gotErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, gotErr = unary.Intercept(context.Background(), &pb.HelloReq{Name: "world"}, info, test.handler)
		}()
		<-done

		if test.want == "" {
			if status.Code(gotErr) != codes.Internal {
				t.Errorf("TestInterceptPanicLog(%s): got err %v, want codes.Internal", test.name, gotErr)
			}
			continue
		}
		got := buff.String()
		if !strings.Contains(got, test.want) || !strings.Contains(got, `"StackTrace":`) {
			t.Errorf(
				"TestInterceptPanicLog(%s): got log %s, want it to contain %q and a StackTrace",
				test.name, got, test.want,
			)
		}
	}
}
