package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
)

const githubProviderOrigin = "https://api.github.com"

var githubRepoRead = regexp.MustCompile(`^/repos/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/(issues/(comments/)?[1-9][0-9]*|issues/[1-9][0-9]*/comments|pulls/[1-9][0-9]*)$`)
var githubCommentPost = regexp.MustCompile(`^/repos/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/issues/[1-9][0-9]*/comments$`)

var githubReadTransport = func() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return transport
}()
var githubPostTransport = func() *http.Transport {
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	return &http.Transport{DisableKeepAlives: true, Protocols: &protocols}
}()

func (s *Server) githubEgress(api *httpAPI, w http.ResponseWriter, r *http.Request) {
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	peer := s.config.ComponentConfigToken
	if !matchesCoreHost(r.Host, s.supervisorHost) || r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "" ||
		!ok || !s.credentials.acceptsTriggerToken(bearer) || peer == "" ||
		subtle.ConstantTimeCompare([]byte(r.Header.Get(corehttp.GitHubEgressPeer)), []byte(peer)) != 1 {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if s.config.SupervisorGeneration == "" || r.Header.Get(corehttp.GenerationHeader) != s.config.SupervisorGeneration ||
		!s.admitting.Load() || s.config.Massd == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if !api.admit(w, r) {
		return
	}
	defer func() { <-api.inFlight }()
	ctx, cancel := context.WithTimeout(r.Context(), corehttp.GitHubEgressTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	connection := http.NewResponseController(w)
	_ = connection.SetReadDeadline(deadline)
	_ = connection.SetWriteDeadline(deadline)
	defer connection.SetReadDeadline(time.Time{})
	defer connection.SetWriteDeadline(time.Time{})
	var input corehttp.GitHubEgressRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, corehttp.GitHubEgressRequestBytes))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF ||
		input.Token == "" || strings.ContainsFunc(input.Token, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) ||
		input.File == (corehttp.CredentialFileID{}) || len(input.Body) > corehttp.GitHubEgressBodyBytes ||
		!githubEgressTarget(input.Method, input.URI) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	upstream, err := http.NewRequestWithContext(ctx, input.Method, githubProviderOrigin+input.URI, bytes.NewReader(input.Body))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	upstream.GetBody = nil
	upstream.Header.Set("Authorization", "Bearer "+input.Token)
	if upstream.URL.Path != "/graphql" {
		upstream.Header.Set("Accept", "application/vnd.github+json")
	}
	if input.Method == http.MethodPost {
		upstream.Header.Set("Content-Type", "application/json")
	}
	if status := s.githubCredentialStatus(input); status != http.StatusNoContent {
		w.WriteHeader(status)
		return
	}
	if !s.admitting.Load() || ctx.Err() != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	transport := githubReadTransport
	if githubCommentPost.MatchString(upstream.URL.Path) && upstream.Method == http.MethodPost {
		transport = githubPostTransport
	}
	response, err := transport.RoundTrip(upstream)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	limit := corehttp.GitHubEgressReplyBytes
	if upstream.URL.Path == "/user" {
		limit = 64 << 10
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, int64(limit+1)))
	if err != nil || len(body) > limit {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	for _, header := range corehttp.GitHubEgressResponseHeaders() {
		for _, value := range response.Header.Values(header) {
			w.Header().Add(header, value)
		}
	}
	w.Header().Set(corehttp.GitHubEgressStatus, strconv.Itoa(response.StatusCode))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = w.Write(body)
}

func githubEgressTarget(method, uri string) bool {
	target, err := url.ParseRequestURI(uri)
	if err != nil || target.IsAbs() || target.Host != "" || target.RawPath != "" ||
		path.Clean(target.Path) != target.Path || !strings.HasPrefix(uri, "/") {
		return false
	}
	switch method {
	case http.MethodGet:
		return target.Path == "/user" || target.Path == "/notifications" || githubRepoRead.MatchString(target.Path)
	case http.MethodPost:
		return target.RawQuery == "" && (target.Path == "/graphql" || githubCommentPost.MatchString(target.Path))
	default:
		return false
	}
}

func (s *Server) githubCredentialStatus(input corehttp.GitHubEgressRequest) int {
	credential := sha256.Sum256([]byte(input.Token))
	matches := func(token string) bool {
		protected := sha256.Sum256([]byte(token))
		return token != "" && subtle.ConstantTimeCompare(credential[:], protected[:]) == 1
	}
	mass := s.config.Massd
	if matches(mass.token) || matches(s.credentials.triggerToken) || matches(s.credentials.adminToken) ||
		matches(s.credentials.mcpBridgeToken) || matches(s.config.ComponentConfigToken) ||
		matches(s.config.watchdogEvidenceToken) || strings.HasPrefix(input.Token, roleTokenPrefix+"_") {
		return http.StatusConflict
	}
	if mass.TokenFile == "" {
		return http.StatusNoContent
	}
	if input.File == mass.tokenFile || input.PathHash == sha256.Sum256([]byte(mass.TokenFile)) {
		return http.StatusConflict
	}
	current, identity, err := mass.readTokenFile(64 << 10)
	switch {
	case err != nil:
		return http.StatusServiceUnavailable
	case input.File == identity || matches(current):
		return http.StatusConflict
	default:
		return http.StatusNoContent
	}
}
