package converters

import (
	"context"
	"fmt"
	"log/slog"

	basectx "github.com/gostdlib/base/context"
	grpcContext "github.com/gostdlib/base/context/grpc"
	"github.com/gostdlib/base/errors"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// wrappedErrKey is the log attribute that holds the full message of an error that wraps an errors.Error.
const wrappedErrKey = "WrappedErr"

// AsError returns the errors.Error in err's chain for logging, so a wrapped errors.Error (fmt.Errorf("x: %w", e))
// keeps its Category, Type and LogLevel. If err has no errors.Error, it is wrapped in one with an Unknown Category
// and Type. When the errors.Error is wrapped by other errors, the returned ctx carries a WrappedErr attribute with
// err's full message so the wrapping text is still logged.
func AsError(ctx context.Context, err error) (context.Context, errors.Error) {
	if e, ok := err.(errors.Error); ok {
		return ctx, e
	}
	if e, ok := errors.AsType[errors.Error](err); ok {
		return basectx.AddAttrs(ctx, slog.String(wrappedErrKey, err.Error())), e
	}
	return ctx, errors.E(ctx, nil, nil, err)
}

// ErrConvert converts an errors.Error to a gRPC status.
type ErrConvert = func(ctx context.Context, e errors.Error, meta grpcContext.Metadata) (*status.Status, error)

// Convert returns the error to send to the client for err. e is err as an errors.Error.
// gRPC status and context errors that are not an errors.Error are returned unchanged. All other errors are passed
// to convert. If convert fails or returns a nil/OK status, a generic error is returned so that internal details
// in err are not sent to the client. If convert is nil, e is returned.
func Convert(ctx context.Context, err error, e errors.Error, md grpcContext.Metadata, convert ErrConvert) error {
	toConvert, ok := errors.AsType[errors.Error](err)
	if !ok {
		if st, ok := knownStatus(err); ok {
			return st.Err()
		}
		toConvert = e
	}
	if convert == nil {
		return e
	}

	st, cErr := convert(ctx, toConvert, md)
	switch {
	case cErr != nil:
		errors.E(ctx, nil, nil, fmt.Errorf("ErrConvert failed: %w", cErr)).Log(ctx)
	case st == nil || st.Code() == codes.OK:
		errors.E(ctx, nil, nil, errors.New("ErrConvert returned a nil or OK status")).Log(ctx)
	default:
		return st.Err()
	}

	if st, ok := knownStatus(err); ok {
		return st.Err()
	}
	return internalErr()
}

// Recovered logs a panic recovered from an RPC, including the stack trace, and returns a generic
// error for the client. The panic value is never sent to the client. A nil r means the handler did not return
// or panic, which happens when it calls runtime.Goexit().
func Recovered(ctx context.Context, method string, r any) error {
	logRecovered(ctx, method, r)
	return internalErr()
}

func logRecovered(ctx context.Context, method string, r any) {
	// This runs in a deferred recover, so a panic here (such as from a slog.Handler) would crash the process.
	defer func() { _ = recover() }()

	err := fmt.Errorf("panic in RPC %s: %v", method, r)
	if r == nil {
		err = fmt.Errorf("RPC %s called runtime.Goexit(), the RPC will not complete", method)
	}
	errors.E(ctx, nil, nil, err, errors.WithStackTrace()).Log(ctx)
}

// knownStatus returns the gRPC status for errors that can be sent to the client unchanged: gRPC status
// errors, which handlers return intentionally, and context cancellation or deadline errors. Any text
// wrapped around a status error is dropped.
func knownStatus(err error) (*status.Status, bool) {
	var gs interface{ GRPCStatus() *status.Status }
	if errors.As(err, &gs) {
		if st := gs.GRPCStatus(); st != nil && st.Code() != codes.OK {
			return st, true
		}
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return status.New(codes.DeadlineExceeded, context.DeadlineExceeded.Error()), true
	case errors.Is(err, context.Canceled):
		return status.New(codes.Canceled, context.Canceled.Error()), true
	}
	return nil, false
}

func internalErr() error {
	return status.Error(codes.Internal, "internal error")
}
