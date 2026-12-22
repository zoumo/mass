package server

import (
	"errors"
	"io"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

func (api *httpAPI) describeLimits(op *huma.Operation) {
	busy := api.coreError("Core has 256 requests in progress. Retry after the indicated delay.")
	busy.Headers = map[string]*huma.Param{"Retry-After": {Schema: &huma.Schema{Type: huma.TypeInteger}, Description: "Delay in seconds"}}
	if op.Method == http.MethodHead {
		busy.Content = nil
	}
	op.Responses["429"] = busy
	if op.RequestBody != nil && op.Responses["413"] == nil {
		op.Responses["413"] = api.coreError("Request exceeds the operation body limit")
	}
}

func (api *httpAPI) admit(w http.ResponseWriter, r *http.Request) bool {
	select {
	case api.inFlight <- struct{}{}:
		return true
	default:
		// Static responses need no credential lookup while Core is saturated.
		w.Header().Set("Retry-After", "1")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		if r.Method != http.MethodHead {
			_, _ = io.WriteString(w, `{"error":{"code":"too_many_requests","message":"Core request limit reached","retryable":true}}`+"\n")
		}
		return false
	}
}

func (api *httpAPI) limitRead(ctx huma.Context, next func(huma.Context)) {
	r, w := humachi.Unwrap(ctx)
	if !api.admit(w, r) {
		return
	}
	defer func() { <-api.inFlight }()
	next(ctx)
}

func readRequestBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	body, err := io.ReadAll(httpMaxBytesReader(w, r.Body, limit))
	if err != nil {
		return nil, errors.Join(model.Problem("invalid_argument", "Cannot read request body"), err)
	}
	return body, nil
}
