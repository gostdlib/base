/*
Package http provides an ErrTransformer for http.Client from the standard library.
Other third-party HTTP clients are not supported by this package.

Example that handle HTTP non-temporary error codes:

		httpTransform := http.New()

		backoff := exponential.WithErrTransformer(httpTransform)
	    ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)

	    var resp *http.Response

	    err := backoff.Retry(
	    	ctx,
	     	func(ctx context.Context, r Record) error {
	      		var err error
	        	resp, err = httpClient.Do(someRequest)
	         	return err
	        },
	    )
	    cancel()

Example with custom errors:

	// In this example retryhttp is this package and http is net/http.
	// statusErr turns a 5xx response into a retriable error, classified by status code. 501 and 505 mean the
	// server will never handle this request, so they are marked permanent and not retried. The server is not
	// trusted, so only a bounded amount of the body is read, and only for the error message. Responses that are
	// not errors are left unread for the caller.
	statusErr := func(r *http.Response) error {
		if r.StatusCode < 500 {
			return nil
		}
		b, err := io.ReadAll(io.LimitReader(r.Body, 4<<10))
		if err != nil {
			return fmt.Errorf("response body had error: %w", err)
		}
		err = fmt.Errorf("status %d: %s", r.StatusCode, strings.TrimSpace(string(b)))
		if r.StatusCode == http.StatusNotImplemented || r.StatusCode == http.StatusHTTPVersionNotSupported {
			return fmt.Errorf("%w: %w", err, errors.ErrPermanent)
		}
		return err
	}

	httpTransform := retryhttp.New(statusErr)

	backoff := exponential.Must(exponential.New(exponential.WithErrTransformer(httpTransform.ErrTransformer)))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)

	var resp *http.Response

	err := backoff.Retry(
		ctx,
		func(ctx context.Context, r Record) error {
			var err error
			// RespToErr returns the *http.Response together with the error, so CloseOnErr is
			// needed to close the Body of a failed attempt. Otherwise each retry leaks a connection.
			resp, err = retryhttp.CloseOnErr(httpTransform.RespToErr(httpClient.Do(someRequest.WithContext(ctx))))
			return err
		},
	)
	cancel()
*/
package http

import (
	"io"
	nethttp "net/http"

	"github.com/Azure/retry/exponential/helpers/http"
)

// Transformer provides an ErrTransformer method that can be used to detect non-retriable errors.
// The following codes are retriable: StatusRequestTimeout, StatusConflict, StatusLocked, StatusTooEarly,
// StatusTooManyRequests, StatusInternalServerError and StatusGatewayTimeout.
// Any other code is not.
type Transformer = http.Transformer

// RespToErr allows you to inspect a Response and determine if the result is really an error.
// If you want to make that type of error non-retriable, wrap the error with errors.ErrPermanent, like
// so: return fmt.Errorf("had some error condition: %w", errors.ErrPermanent) . This should return
// nil if the Response was fine. The Response comes from a remote server, so bound any read of the Body.
//
// Unlike http.Client.Do(), Transformer.RespToErr() returns a non-nil *http.Response with a non-nil
// error when a RespToErr finds an error, and it does not close the Body. Wrap the call with CloseOnErr().
type RespToErr = http.RespToErr

// New returns a new Transformer. This implements exponential.ErrTransformer with the method ErrTransformer.
func New(respToErrs ...RespToErr) *Transformer {
	return http.New(respToErrs...)
}

// closeOnErrDrainLimit bounds how much of a failed Response.Body is read so the connection can be reused.
const closeOnErrDrainLimit = 64 << 10

// CloseOnErr closes resp.Body if err != nil, then returns resp and err. If the HTTP request has a context deadline,
// it first drains up to 64 KiB for connection reuse; without a deadline it closes without waiting for more data.
// This gives Transformer.RespToErr() the same contract as http.Client.Do(): when there is an error, the
// Response can be ignored. The status code and headers of resp are still available.
// Use it as: resp, err = CloseOnErr(transformer.RespToErr(client.Do(req))) .
func CloseOnErr(resp *nethttp.Response, err error) (*nethttp.Response, error) {
	if err != nil && resp != nil && resp.Body != nil {
		if resp.Request != nil {
			ctx := resp.Request.Context()
			if _, ok := ctx.Deadline(); ok && ctx.Err() == nil {
				_, _ = io.CopyN(io.Discard, resp.Body, closeOnErrDrainLimit)
			}
		}
		_ = resp.Body.Close()
	}
	return resp, err
}
