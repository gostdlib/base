package converters

import (
	"fmt"
	"log/slog"
	"testing"

	"github.com/gostdlib/base/context"
	"github.com/gostdlib/base/errors"
)

type testCat uint8

func (c testCat) Category() string { return "TestCat" }

type testType uint8

func (t testType) Type() string { return "TestType" }

func TestAsError(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	base := errors.E(ctx, testCat(1), testType(1), errors.New("db down"), errors.WithLogLevel(slog.LevelWarn))

	tests := []struct {
		name           string
		err            error
		wantCategory   errors.Category
		wantType       errors.Type
		wantLevel      slog.Level
		wantWrappedErr bool
	}{
		{
			name:         "Success: an errors.Error keeps its Category, Type and LogLevel",
			err:          base,
			wantCategory: testCat(1),
			wantType:     testType(1),
			wantLevel:    slog.LevelWarn,
		},
		{
			name:           "Success: a wrapped errors.Error keeps its Category, Type and LogLevel and logs the wrapping message",
			err:            fmt.Errorf("handler: %w", base),
			wantCategory:   testCat(1),
			wantType:       testType(1),
			wantLevel:      slog.LevelWarn,
			wantWrappedErr: true,
		},
		{
			name:      "Success: a plain error gets an Unknown Category and Type at the error level",
			err:       errors.New("plain"),
			wantLevel: slog.LevelError,
		},
	}

	for _, test := range tests {
		gotCtx, e := AsError(ctx, test.err)

		if e.Category != test.wantCategory {
			t.Errorf("TestAsError(%s): got Category == %v, want %v", test.name, e.Category, test.wantCategory)
		}
		if e.Type != test.wantType {
			t.Errorf("TestAsError(%s): got Type == %v, want %v", test.name, e.Type, test.wantType)
		}
		if e.LogLevel != test.wantLevel {
			t.Errorf("TestAsError(%s): got LogLevel == %v, want %v", test.name, e.LogLevel, test.wantLevel)
		}

		gotWrappedErr := false
		for _, a := range context.Attrs(gotCtx) {
			if a.Key == wrappedErrKey {
				gotWrappedErr = true
			}
		}
		if gotWrappedErr != test.wantWrappedErr {
			t.Errorf("TestAsError(%s): got %s attr == %v, want %v", test.name, wrappedErrKey, gotWrappedErr, test.wantWrappedErr)
		}
	}
}
