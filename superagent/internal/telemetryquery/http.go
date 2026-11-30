// Package telemetryquery reads metrics and traces from HTTP query backends.
package telemetryquery

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
)

// ErrBusy indicates that the client has reached its concurrent query limit.
var ErrBusy = errors.New("query source is busy")

// BasicAuth is an optional HTTP username and password.
type BasicAuth struct {
	Username string
	Password string
}

type queryHTTP struct {
	client *http.Client
	auth   BasicAuth
}

func newQueryHTTP(auth BasicAuth) queryHTTP {
	return queryHTTP{
		client: &http.Client{
			Timeout:       12 * time.Second,
			Transport:     &http.Transport{IdleConnTimeout: 30 * time.Second},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		auth: auth,
	}
}

func (h queryHTTP) do(ctx context.Context, method, endpoint string, body io.Reader) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if h.auth.Username != "" {
		request.SetBasicAuth(h.auth.Username, h.auth.Password)
	}
	return h.client.Do(request)
}

func decodeLimitedJSON(r io.Reader, limit int64, result any) error {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return err
	}
	if int64(len(body)) > limit {
		return errors.New("query response exceeds size limit")
	}
	return json.Unmarshal(body, result)
}
