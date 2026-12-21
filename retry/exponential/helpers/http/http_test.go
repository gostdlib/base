package http_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gostdlib/base/retry/exponential"
	retryhttp "github.com/gostdlib/base/retry/exponential/helpers/http"
)

func TestCloseOnErr(t *testing.T) {
	t.Parallel()

	errBad := errors.New("bad")

	tests := []struct {
		name        string
		body        *trackBody
		nilResp     bool
		deadline    bool
		err         error
		wantClosed  bool
		wantDrained bool
	}{
		{name: "Success: nil Response with error", nilResp: true, err: errBad},
		{name: "Success: Response with nil Body and error", err: errBad},
		{name: "Success: Response without error is not touched", body: newTrackBody()},
		{name: "Success: failed Response without a deadline is closed without reading", body: newTrackBody(), err: errBad, wantClosed: true},
		{
			name:        "Success: failed Response with a deadline is drained and closed",
			body:        newTrackBody(),
			deadline:    true,
			err:         errBad,
			wantClosed:  true,
			wantDrained: true,
		},
	}

	for _, test := range tests {
		var in *http.Response
		if !test.nilResp {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			if test.deadline {
				ctx, cancel := context.WithTimeout(req.Context(), time.Minute)
				t.Cleanup(cancel)
				req = req.WithContext(ctx)
			}
			in = &http.Response{StatusCode: http.StatusServiceUnavailable, Request: req}
			if test.body != nil {
				in.Body = test.body
			}
		}

		resp, err := retryhttp.CloseOnErr(in, test.err)
		if resp != in || err != test.err {
			t.Errorf("TestCloseOnErr(%s): did not return the passed Response and error", test.name)
			continue
		}
		if test.body == nil {
			continue
		}
		if test.body.closed != test.wantClosed {
			t.Errorf("TestCloseOnErr(%s): got closed == %v, want %v", test.name, test.body.closed, test.wantClosed)
		}
		if drained := test.body.r.Len() == 0; drained != test.wantDrained {
			t.Errorf("TestCloseOnErr(%s): got drained == %v, want %v", test.name, drained, test.wantDrained)
		}
	}
}

type trackBody struct {
	r      *strings.Reader
	closed bool
}

func newTrackBody() *trackBody {
	return &trackBody{r: strings.NewReader("data")}
}

func (b *trackBody) Read(p []byte) (int, error) {
	return b.r.Read(p)
}

func (b *trackBody) Close() error {
	b.closed = true
	return nil
}

// TestCloseOnErrReusesConnections retries against a server that always fails. Without closing the
// Body of each failed attempt, every retry would open (and leak) a new connection.
func TestCloseOnErrReusesConnections(t *testing.T) {
	t.Parallel()

	const attempts = 10

	var conns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		io.WriteString(w, strings.Repeat("x", 4<<10))
	}))
	srv.Config.ConnState = func(c net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	client := &http.Client{Transport: &http.Transport{}}
	defer client.CloseIdleConnections()

	transform := retryhttp.New(func(r *http.Response) error {
		if r.StatusCode >= 500 {
			return fmt.Errorf("server returned %d", r.StatusCode)
		}
		return nil
	})
	boff := exponential.Must(
		exponential.New(
			exponential.WithTesting(),
			exponential.WithErrTransformer(transform.ErrTransformer),
		),
	)

	var resp *http.Response
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	err := boff.Retry(
		ctx,
		func(ctx context.Context, r exponential.Record) error {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
			if err != nil {
				return fmt.Errorf("%w: %w", err, exponential.ErrPermanent)
			}
			resp, err = retryhttp.CloseOnErr(transform.RespToErr(client.Do(req)))
			return err
		},
		exponential.WithMaxAttempts(attempts),
	)
	if err == nil {
		t.Fatalf("TestCloseOnErrReusesConnections: got err == nil, want err != nil")
	}
	if resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("TestCloseOnErrReusesConnections: did not get the failed Response back")
	}
	if got := conns.Load(); got != 1 {
		t.Errorf("TestCloseOnErrReusesConnections: got %d connections for %d attempts, want 1", got, attempts)
	}
}
