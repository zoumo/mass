package trigger

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/zoumo/mass/internal/httpaddress"
)

func ValidateCoreEndpoint(s string) error {
	return validateHTTPEndpoint(s, "coreEndpoint")
}

func ValidateStatusEndpoint(s string) error {
	return validateHTTPEndpoint(s, "status endpoint")
}

func validateHTTPEndpoint(s, name string) error {
	if _, err := httpaddress.ParseOrigin(s); err != nil {
		return fmt.Errorf("%s %w", name, err)
	}
	return nil
}

func HTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// Recording a diagnostic must never prevent processing or acknowledging an event.
func WriteDiagnostic(enc *json.Encoder, data any) {
	_ = enc.Encode(data) //nolint:errchkjson
}
