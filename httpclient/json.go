package httpclient

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
)

// NewJSON returns a request with body encoded as JSON, which Do can resend.
func NewJSON(ctx context.Context, method, url string, body any) (*http.Request, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("httpclient: encode JSON: %w", err)
	}

	// A bytes.Reader body sets GetBody, so a retry can send it again.
	req, err := newRequest(ctx, method, url, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")

	return req, nil
}

// JSON sends req with opts and decodes a 2xx response body into a T; a 204
// gives the zero T. Any other status fails with a *StatusError.
func JSON[T any](c *Client, req *http.Request, opts ...Option) (T, error) {
	var v T
	resp, err := c.Do(req, opts...)
	if err != nil {
		return v, err
	}
	defer resp.Body.Close()

	// Refuse a status that is not 2xx. 204 has no body to decode.
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return v, &StatusError{Status: resp.StatusCode, Method: cmp.Or(req.Method, http.MethodGet), URL: clean(resp.Request.URL)}
	}

	if resp.StatusCode == http.StatusNoContent {
		return v, nil
	}

	// Decode the body.
	if err := json.UnmarshalRead(resp.Body, &v); err != nil {
		return v, decodeError(err)
	}

	return v, nil
}

// decodeError returns the error for a body JSON cannot decode, without the
// body's bytes or keys: the read error that ended it, or the Go type and
// byte offset.
func decodeError(err error) error {
	// A body over the cap, a failed read or the call's end, kept for
	// errors.Is whatever json error carries it.
	for _, cause := range []error{ErrTooLarge, errBodyRead, context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, cause) {
			return fmt.Errorf("httpclient: decode JSON: %w", cause)
		}
	}

	if se, ok := errors.AsType[*json.SemanticError](err); ok {
		return fmt.Errorf("httpclient: decode JSON: cannot fill %v at byte %d", se.GoType, se.ByteOffset)
	}

	// Anything else is input the decoder could not read, at its offset when
	// it gives one.
	var at int64
	if se, ok := errors.AsType[*jsontext.SyntacticError](err); ok {
		at = se.ByteOffset
	}

	return fmt.Errorf("httpclient: decode JSON: not valid JSON at byte %d", at)
}
