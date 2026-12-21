package http

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/gostdlib/base/retry/exponential"
)

// Transformer provides an ErrTransformer method that can be used to detect non-retriable errors.
// The following codes are retriable: StatusRequestTimeout, StatusConflict, StatusLocked, StatusTooEarly,
// StatusTooManyRequests, StatusInternalServerError and StatusGatewayTimeout.
// Any other code is not.
type Transformer struct {
	respToErrs []RespToErr
}

// RespToErr allows you to inspect a Response and determine if the result is really an error.
// If you want to make that type of error non-retriable, wrap the error with exponential.ErrPermanent, like
// so: return fmt.Errorf("had some error condition: %w", exponential.ErrPermanent) . This should return
// nil if the Response was fine.
type RespToErr func(r *http.Response) error

// New returns a new Transformer. This implements exponential.ErrTransformer with the method ErrTransformer.
func New(respToErrs ...RespToErr) *Transformer {
	return &Transformer{respToErrs: respToErrs}
}

// ErrTransformer returns a transformer that can be used to detect non-retriable errors.
// If the error is of type *url.Error (the type returned by http.Client) and is .Temporary() == false,
// this will mark the error as a permanent error. Otherwise it will return the error.
// If it is non-retriable it will wrap the error with exponential.ErrPermanent. This is meant to be used
// with .RespToErr() which will return an error based on the content of a http.Response.
func (t *Transformer) ErrTransformer(err error) error {
	switch e := err.(type) {
	case *url.Error:
		if !e.Temporary() {
			return fmt.Errorf("%w: %w", err, exponential.ErrPermanent)
		}
		return err
	}
	return err
}

// RespToErr inspects a successful response with the functions passed to New. A permanent error stops inspection.
// It returns the response even on error and does not close its body; wrap the result with CloseOnErr to close it.
func (t *Transformer) RespToErr(r *http.Response, err error) (*http.Response, error) {
	if len(t.respToErrs) == 0 {
		return r, err
	}
	if err != nil {
		return r, err
	}

	var retErr error
	for _, respToErr := range t.respToErrs {
		wasPermanent := false
		if err = respToErr(r); err != nil {
			wasPermanent = errors.Is(err, exponential.ErrPermanent)
			if retErr == nil {
				retErr = err
			} else {
				retErr = fmt.Errorf("%w: %w", retErr, err)
			}
			if wasPermanent {
				break
			}
		}
	}
	return r, retErr
}
