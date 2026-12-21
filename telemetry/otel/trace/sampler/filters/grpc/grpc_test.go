package grpc

import (
	"context"
	"testing"

	grpcContext "github.com/gostdlib/base/context/grpc"
)

func TestMatch(t *testing.T) {
	t.Parallel()

	ctx := grpcContext.SetMetadata(context.Background(), grpcContext.Metadata{Op: "/pkg.Svc/Get", CustomerID: "cust-1"})

	tests := []struct {
		name    string
		matcher Matcher
		want    bool
	}{
		{name: "no fields set", matcher: Matcher{}, want: false},
		{name: "op matches", matcher: Matcher{Op: "^/pkg.Svc/Get$"}, want: true},
		{name: "op does not match", matcher: Matcher{Op: "^/pkg.Svc/Put$"}, want: false},
		{name: "customer matches", matcher: Matcher{CustomerID: "^cust-1$"}, want: true},
		{name: "customer does not match", matcher: Matcher{CustomerID: "^cust-2$"}, want: false},
		{name: "both match", matcher: Matcher{Op: "^/pkg.Svc/Get$", CustomerID: "^cust-1$"}, want: true},
		{name: "op matches, customer does not", matcher: Matcher{Op: "^/pkg.Svc/Get$", CustomerID: "^cust-2$"}, want: false},
		{name: "customer matches, op does not", matcher: Matcher{Op: "^/pkg.Svc/Put$", CustomerID: "^cust-1$"}, want: false},
	}

	for _, test := range tests {
		if got := test.matcher.MustCompile().Match(ctx); got != test.want {
			t.Errorf("TestMatch(%s): got %v, want %v", test.name, got, test.want)
		}
	}
}
