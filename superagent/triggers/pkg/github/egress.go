package github

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/triggers/internal/trigger"
)

var (
	errGitHubEgressUnavailable         = errors.New("github_core_egress_unavailable")
	errGitHubEgressInvalid             = errors.New("github_invalid_managed_request")
	errGitHubManagementCredentialReuse = errors.New("github_credential_reuses_supervisor")
)

func newGitHubEgress(origin, coreToken string, credential corehttp.GitHubEgressRequest) http.RoundTripper {
	client := trigger.HTTPClient(corehttp.GitHubEgressTimeout + time.Second)
	return githubEgress{endpoint: origin + corehttp.GitHubEgressPath, coreToken: coreToken, credential: credential, client: client}
}

type githubEgress struct {
	endpoint, coreToken string
	credential          corehttp.GitHubEgressRequest
	client              *http.Client
}

func (egress githubEgress) RoundTrip(request *http.Request) (*http.Response, error) {
	frame := egress.credential
	frame.Method, frame.URI = request.Method, request.URL.RequestURI()
	if request.Body != nil {
		defer request.Body.Close()
		body, err := io.ReadAll(io.LimitReader(request.Body, corehttp.GitHubEgressBodyBytes+1))
		if err != nil || len(body) > corehttp.GitHubEgressBodyBytes {
			return nil, errGitHubEgressInvalid
		}
		frame.Body = body
	}
	data, err := json.Marshal(frame)
	if err != nil || len(data) > corehttp.GitHubEgressRequestBytes {
		return nil, errGitHubEgressInvalid
	}
	send, err := http.NewRequestWithContext(request.Context(), http.MethodPost, egress.endpoint, bytes.NewReader(data))
	if err != nil {
		return nil, errGitHubEgressInvalid
	}
	send.GetBody = nil
	send.Header.Set("Authorization", "Bearer "+egress.coreToken)
	if request.Context().Err() != nil {
		return nil, errGitHubEgressUnavailable
	}
	response, err := egress.client.Do(send)
	if err != nil {
		return nil, errors.New("github_request_failed")
	}
	if response.StatusCode != http.StatusOK {
		_ = response.Body.Close()
		switch response.StatusCode {
		case http.StatusConflict:
			return nil, errGitHubCredentialReuse
		case http.StatusForbidden:
			return nil, errGitHubManagementCredentialReuse
		case http.StatusServiceUnavailable, http.StatusTooManyRequests:
			return nil, errGitHubEgressUnavailable
		case http.StatusBadRequest:
			return nil, errGitHubEgressInvalid
		default:
			return nil, errors.New("github_request_failed")
		}
	}
	status, err := strconv.Atoi(response.Header.Get(corehttp.GitHubEgressStatus))
	if err != nil || status < 200 || status > 599 {
		_ = response.Body.Close()
		return nil, errors.New("github_invalid_response")
	}
	headers := make(http.Header)
	for _, header := range corehttp.GitHubEgressResponseHeaders() {
		for _, value := range response.Header.Values(header) {
			headers.Add(header, value)
		}
	}
	response.Header = headers
	response.StatusCode = status
	response.Status = strconv.Itoa(status) + " " + http.StatusText(status)
	return response, nil
}

func githubEgressRejection(err error) error {
	for _, rejection := range []error{errGitHubCredentialReuse, errGitHubManagementCredentialReuse, errGitHubEgressUnavailable, errGitHubEgressInvalid} {
		if errors.Is(err, rejection) {
			return rejection
		}
	}
	return nil
}
