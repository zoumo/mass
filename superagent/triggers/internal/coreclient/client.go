package coreclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zoumo/mass/superagent/core/pkg/triggeridentity"
	"github.com/zoumo/mass/superagent/triggers/internal/trigger"
)

const (
	TriggerMessagesPath = "/apis/core/v1/trigger-messages"
	OutboxMessagesPath  = "/apis/core/v1/outbox-messages"
)

type Client struct {
	endpoint string
	token    string
	source   string
	account  string
	http     *http.Client
	retryMu  sync.Mutex
	retryAt  time.Time
}
type Receipt struct {
	Status     string `json:"status"`
	Duplicate  bool   `json:"duplicate"`
	MessageID  string `json:"messageId"`
	ThreadID   string `json:"threadId"`
	AcceptedAt string `json:"acceptedAt"`
	EventID    string `json:"eventId"`
}
type SubmitResult struct {
	Receipt Receipt
	Code    string
	Retry   bool
}

func New(endpoint string, timeout time.Duration, token, source, account string) (*Client, error) {
	if !triggeridentity.ValidToken(token) {
		return nil, errors.New("the Core credential reference must resolve to at least 32 non-whitespace bytes")
	}
	return &Client{
		endpoint: strings.TrimRight(endpoint, "/"), token: token,
		source: source, account: account, http: trigger.HTTPClient(timeout),
	}, nil
}

func (c *Client) MatchesIdentity(source, account string) bool {
	return c != nil && source != "" && account != "" && c.source == source && c.account == account
}

func (c *Client) SubmitPayload(ctx context.Context, payload []byte) SubmitResult {
	data, code, retry := c.Request(ctx, http.MethodPost, TriggerMessagesPath, bytes.NewReader(payload), 65536)
	if code != "" {
		return SubmitResult{Code: code, Retry: retry}
	}
	var receipt Receipt
	if json.Unmarshal(data, &receipt) != nil || (receipt.Status != "accepted" && receipt.Status != "duplicate") || receipt.MessageID == "" || receipt.ThreadID == "" || receipt.AcceptedAt == "" {
		return SubmitResult{Code: "core_receipt_unknown", Retry: true}
	}
	return SubmitResult{Receipt: receipt}
}

func (c *Client) Patch(ctx context.Context, path string, payload any) (data []byte, code string, retry bool) {
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, "invalid_message", false
	}
	return c.Request(ctx, http.MethodPatch, path, bytes.NewReader(b), 65536)
}

func (c *Client) Request(ctx context.Context, method, path string, body io.Reader, limit int64) (data []byte, code string, retry bool) {
	c.retryMu.Lock()
	coolingDown := time.Now().Before(c.retryAt)
	c.retryMu.Unlock()
	if coolingDown {
		return nil, "too_many_requests", true
	}
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint+path, body)
	if err != nil {
		return nil, "invalid_request", false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set(triggeridentity.SourceHeader, c.source)
	req.Header.Set(triggeridentity.AccountHeader, c.account)
	res, err := c.http.Do(req)
	if err != nil {
		return nil, "core_unreachable_or_outcome_unknown", true
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusTooManyRequests {
		c.deferRequests(res.Header.Get("Retry-After"))
		return nil, "too_many_requests", true
	}
	data, err = io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, "core_response_unknown", true
	}
	if res.StatusCode == http.StatusOK {
		return data, "", false
	}
	var failure struct {
		Error struct {
			Code      string `json:"code"`
			Retryable *bool  `json:"retryable"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &failure) != nil || failure.Error.Code == "" {
		return nil, "core_response_unknown", true
	}
	if res.StatusCode == http.StatusRequestEntityTooLarge && failure.Error.Code != "request_too_large" {
		return nil, "core_response_unknown", true
	}
	// Only expose reviewed codes, never upstream text, request bodies or credentials.
	switch failure.Error.Code {
	case "request_too_large":
		if res.StatusCode != http.StatusRequestEntityTooLarge || failure.Error.Retryable == nil || *failure.Error.Retryable {
			return nil, "core_response_unknown", true
		}
	case "invalid_argument", "conflict":
		// These codes can retire a submitted message. Require a complete,
		// consistent Core response before treating one as definitive.
		if method == http.MethodPost && path == TriggerMessagesPath && (failure.Error.Retryable == nil ||
			failure.Error.Code == "invalid_argument" && res.StatusCode != http.StatusBadRequest ||
			failure.Error.Code == "conflict" && res.StatusCode != http.StatusConflict) {
			return nil, "core_response_unknown", true
		}
	case "unauthorized", "forbidden", "not_found", "stale_binding", "failed_precondition", "unsupported", "unavailable", "outcome_unknown":
	default:
		return nil, "core_response_unknown", true
	}
	return nil, failure.Error.Code, failure.Error.Retryable != nil && *failure.Error.Retryable || failure.Error.Code == "outcome_unknown"
}

// All workers sharing this Core client observe the longest outstanding delay.
// Return control to their own retry loops so shutdown and queue processing continue.
func (c *Client) deferRequests(value string) {
	until, err := http.ParseTime(value)
	if err != nil {
		seconds, err := strconv.ParseUint(value, 10, 32)
		if err != nil {
			return
		}
		until = time.Now().Add(time.Duration(seconds) * time.Second)
	}
	c.retryMu.Lock()
	defer c.retryMu.Unlock()
	if until.After(c.retryAt) {
		c.retryAt = until
	}
}
