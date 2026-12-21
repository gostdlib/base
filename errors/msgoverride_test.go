package errors

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/gostdlib/base/telemetry/log"

	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// TestMsgOverride checks that a WithMsgOverride() message replaces the error message everywhere the error is
// emitted: Error(), Log(), the span status and the span's exception event.
func TestMsgOverride(t *testing.T) {
	// Do not do t.Parallel(), this replaces the default logger.

	const secret, override = "secret-msg", "redacted"
	tests := []struct {
		name string
		msg  func() error
		// traced is whether E() records the error on the span, which it does not for a msg that is already an Error.
		traced bool
	}{
		{
			name:   "Success: new Error",
			msg:    func() error { return errors.New(secret) },
			traced: true,
		},
		{
			name: "Success: msg is already an Error",
			msg:  func() error { return E(context.Background(), CatReq, TypeBadRequest, errors.New(secret)) },
		},
	}

	for _, test := range tests {
		rec := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
		ctx, s := tp.Tracer("test").Start(context.Background(), "test")

		buff := &bytes.Buffer{}
		prev := log.Default()
		log.Set(slog.New(slog.NewJSONHandler(buff, nil)))
		e := E(ctx, CatReq, TypeBadRequest, test.msg(), WithMsgOverride(override))
		e.Log(ctx)
		log.Set(prev)
		s.End()

		if got := e.Error(); got != override {
			t.Errorf("TestMsgOverride(%s): Error(): got %q, want %q", test.name, got, override)
		}
		if strings.Contains(buff.String(), secret) || !strings.Contains(buff.String(), `"msg":"`+override+`"`) {
			t.Errorf("TestMsgOverride(%s): Log(): got %s, want msg %q and no %q", test.name, buff.String(), override, secret)
		}

		spans := rec.Ended()
		if len(spans) != 1 {
			t.Fatalf("TestMsgOverride(%s): got %d ended spans, want 1", test.name, len(spans))
		}
		sp := spans[0]
		recorded := []string{sp.Status().Description}
		exceptionMsg := ""
		for _, ev := range sp.Events() {
			for _, kv := range ev.Attributes {
				recorded = append(recorded, kv.Value.Emit())
				if kv.Key == "exception.message" {
					exceptionMsg = kv.Value.AsString()
				}
			}
		}
		if strings.Contains(strings.Join(recorded, "\n"), secret) {
			t.Errorf("TestMsgOverride(%s): span: got %v, want no %q", test.name, recorded, secret)
		}
		if !test.traced {
			continue
		}
		if sp.Status().Code != codes.Error || sp.Status().Description != override {
			t.Errorf("TestMsgOverride(%s): span status: got %v, want Error %q", test.name, sp.Status(), override)
		}
		if exceptionMsg != override {
			t.Errorf("TestMsgOverride(%s): span exception.message: got %q, want %q", test.name, exceptionMsg, override)
		}
	}
}
