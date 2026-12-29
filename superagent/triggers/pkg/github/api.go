package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/shurcooL/githubv4"
	"golang.org/x/net/publicsuffix"
)

const githubAPIOrigin = "https://api.github.com"

var (
	errGitHubRateLimited     = errors.New("github_rate_limited")
	errGitHubCredentialReuse = errors.New("github_credential_reuses_mass")
)

type githubAPI struct {
	client           *githubv4.Client
	http             *http.Client
	postHTTP         *http.Client
	origin           string
	pauseUntil       time.Time
	managedTransport http.RoundTripper
}

type githubHTTPError struct{ status int }

func (e githubHTTPError) Error() string { return fmt.Sprintf("github_http_%d", e.status) }

func newGitHubAPI(origin, token string, timeout time.Duration) *githubAPI {
	api := &githubAPI{origin: origin}
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	jar, _ := cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List})
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Jar:           jar,
		Timeout:       timeout,
		Transport: &githubTransport{token: token, api: api, base: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           dialer.DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   runtime.GOMAXPROCS(0) + 1,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: time.Second,
		}},
	}
	api.http = client
	api.client = githubv4.NewEnterpriseClient(origin+"/graphql", client)
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	api.postHTTP = &http.Client{
		CheckRedirect: client.CheckRedirect,
		Timeout:       timeout,
		Transport: &githubTransport{token: token, api: api, base: &http.Transport{
			Proxy: http.ProxyFromEnvironment, DisableKeepAlives: true, Protocols: &protocols,
		}},
	}
	return api
}

func (a *githubAPI) accountID(ctx context.Context, expectedLogin string) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, a.origin+"/user", http.NoBody)
	if err != nil {
		return "", errors.New("github_invalid_user_request")
	}
	response, err := a.http.Do(request)
	if err != nil {
		if rejection := githubEgressRejection(err); rejection != nil {
			return "", rejection
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", errors.New("github_user_request_failed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", githubHTTPError{response.StatusCode}
	}
	var user struct {
		ID    uint64 `json:"id"`
		Login string `json:"login"`
	}
	data, err := io.ReadAll(response.Body)
	if err != nil || json.Unmarshal(data, &user) != nil || user.ID == 0 {
		return "", errors.New("github_invalid_user_response")
	}
	if expectedLogin != "" && !strings.EqualFold(user.Login, expectedLogin) {
		return "", errors.New("auth.ghUser does not match the authenticated GitHub account")
	}
	return strconv.FormatUint(user.ID, 10), nil
}

type githubTransport struct {
	base  http.RoundTripper
	token string
	api   *githubAPI
}

// Capture status and rate limits before githubv4 reduces GraphQL errors to
// messages. Reject partial data and never return upstream response text.
func (t *githubTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	graphQL := request.URL.Path == "/graphql"
	base := t.base
	if t.api.managedTransport != nil {
		base = t.api.managedTransport
	} else {
		request.Header.Set("Authorization", "Bearer "+t.token)
		if !graphQL {
			request.Header.Set("Accept", "application/vnd.github+json")
		}
	}
	response, err := base.RoundTrip(request)
	if err != nil {
		if rejection := githubEgressRejection(err); rejection != nil {
			return nil, rejection
		}
		return nil, errors.New("github_request_failed")
	}
	defer response.Body.Close()
	now := time.Now().UTC()
	t.api.applyRateLimit(response.StatusCode, response.Header, now)
	maximumResponse := 32 << 20
	if request.Method == http.MethodGet && request.URL.Path == "/user" {
		maximumResponse = 64 << 10
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, int64(maximumResponse+1)))
	if response.StatusCode != http.StatusOK && (graphQL || response.StatusCode != http.StatusCreated) {
		if githubRateLimitRejection(response.StatusCode, response.Header, body) && !t.api.pauseUntil.After(now) {
			t.api.pauseUntil = now.Add(time.Minute)
		}
		if !graphQL {
			if err == nil && len(body) <= maximumResponse {
				response.Body = io.NopCloser(bytes.NewReader(body))
			} else if request.Method == http.MethodPost {
				return nil, errors.New("github_invalid_response")
			} else {
				response.Body = http.NoBody
			}
			return response, nil
		}
		return nil, githubHTTPError{response.StatusCode}
	}
	if err != nil || len(body) > maximumResponse {
		return nil, errors.New("github_invalid_response")
	}
	response.Body = io.NopCloser(bytes.NewReader(body))
	if !graphQL {
		return response, nil
	}
	var envelope struct {
		Data   *json.RawMessage `json:"data"`
		Errors []struct {
			Type       string `json:"type"`
			Message    string `json:"message"`
			Extensions struct {
				Code string `json:"code"`
			} `json:"extensions"`
		} `json:"errors"`
	}
	if json.Unmarshal(body, &envelope) != nil {
		return nil, errors.New("github_invalid_response")
	}
	if len(envelope.Errors) > 0 {
		for _, failure := range envelope.Errors {
			message := strings.ToLower(failure.Message)
			if failure.Type == "RATE_LIMITED" || failure.Extensions.Code == "RATE_LIMITED" || strings.Contains(message, "rate limit") {
				if !t.api.pauseUntil.After(now) {
					t.api.pauseUntil = now.Add(time.Minute)
				}
				return nil, errGitHubRateLimited
			}
		}
		return nil, errors.New("github_graphql_error")
	}
	if envelope.Data == nil {
		return nil, errors.New("github_invalid_response")
	}
	return response, nil
}

func githubRateLimitRejection(status int, headers http.Header, body []byte) bool {
	return status == http.StatusTooManyRequests || status == http.StatusForbidden &&
		(headers.Get("X-RateLimit-Remaining") == "0" || headers.Get("Retry-After") != "" ||
			bytes.Contains(bytes.ToLower(body), []byte("secondary rate limit")))
}

func (a *githubAPI) applyRateLimit(status int, headers http.Header, now time.Time) {
	var until time.Time
	if retry, err := strconv.ParseInt(headers.Get("Retry-After"), 10, 32); err == nil && retry >= 0 {
		until = now.Add(time.Duration(max(1, retry)) * time.Second)
	} else if retry, err := http.ParseTime(headers.Get("Retry-After")); err == nil {
		until = retry
	}
	if headers.Get("X-RateLimit-Remaining") == "0" {
		reset := now.Add(time.Minute)
		if epoch, err := strconv.ParseInt(headers.Get("X-RateLimit-Reset"), 10, 64); err == nil && time.Unix(epoch, 0).After(now) {
			reset = time.Unix(epoch, 0)
		}
		if reset.After(until) {
			until = reset
		}
	}
	if status == http.StatusTooManyRequests && !until.After(now) {
		until = now.Add(time.Minute)
	}
	if until.After(a.pauseUntil) {
		a.pauseUntil = until.UTC()
	}
}

func (a *githubAPI) query(ctx context.Context, query any, variables map[string]any) error {
	if time.Now().Before(a.pauseUntil) {
		return errGitHubRateLimited
	}
	err := a.client.Query(ctx, query, variables)
	if err == nil {
		return nil
	}
	if rejection := githubEgressRejection(err); rejection != nil {
		return rejection
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if status, ok := errors.AsType[githubHTTPError](err); ok {
		return status
	}
	if errors.Is(err, errGitHubRateLimited) {
		return errGitHubRateLimited
	}
	if wrapped, ok := errors.AsType[*url.Error](err); ok {
		// This error originated in the transport and has been sanitized.
		switch wrapped.Err.Error() {
		case "github_request_failed", "github_invalid_response", "github_graphql_error":
			return wrapped.Err
		default:
			return errors.New("github_request_failed")
		}
	}
	return errors.New("github_invalid_response")
}

// GitHub encodes its fullDatabaseId BigInt scalar as a decimal JSON string.
type githubDatabaseID int64

func (id *githubDatabaseID) UnmarshalJSON(raw []byte) error {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	if value == "" {
		*id = 0
		return nil
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	*id = githubDatabaseID(parsed)
	return err
}

func (id githubDatabaseID) MarshalJSON() ([]byte, error) {
	return json.Marshal(strconv.FormatInt(int64(id), 10))
}

type githubPageInfo struct {
	HasNextPage *bool
	EndCursor   *githubv4.String
}

type githubConnection[T any] struct {
	Nodes    []T
	PageInfo githubPageInfo
}

type githubPagination struct {
	cursor *githubv4.String
	seen   map[githubv4.String]bool
	done   bool
}

func (p *githubPagination) advance(info githubPageInfo, hasNodes bool) error {
	if !hasNodes || info.HasNextPage == nil {
		return errors.New("github_invalid_collection")
	}
	if !*info.HasNextPage {
		p.done = true
		return nil
	}
	if info.EndCursor == nil || *info.EndCursor == "" || p.seen[*info.EndCursor] {
		return errors.New("github_invalid_pagination_cursor")
	}
	p.cursor = info.EndCursor
	if p.seen == nil {
		p.seen = make(map[githubv4.String]bool)
	}
	p.seen[*p.cursor] = true
	return nil
}

func githubPages[T any](read func(*githubv4.String) (githubConnection[T], error), consume func([]T) error) error {
	var pagination githubPagination
	for !pagination.done {
		page, err := read(pagination.cursor)
		if err != nil {
			return err
		}
		if err := pagination.advance(page.PageInfo, page.Nodes != nil); err != nil {
			return err
		}
		if err := consume(page.Nodes); err != nil {
			return err
		}
	}
	return nil
}

func githubReadConnection[T any](read func(*githubv4.String) (githubConnection[T], error)) ([]T, error) {
	var results []T
	err := githubPages(read, func(nodes []T) error {
		results = append(results, nodes...)
		return nil
	})
	return results, err
}

func githubRepositoryVariables(repo string) map[string]any {
	owner, name, _ := strings.Cut(repo, "/")
	return map[string]any{"owner": githubv4.String(owner), "name": githubv4.String(name)}
}
