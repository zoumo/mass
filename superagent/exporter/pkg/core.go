package exporter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/zoumo/mass/superagent/exporter/pkg/mirror"
)

type Issue struct {
	ID        string `json:"id"`
	CreatedAt string `json:"createdAt"`
	UpdatedAt string `json:"updatedAt"`
}

type Ticket struct {
	ID        string `json:"id"`
	IssueID   string `json:"issueId"`
	UpdatedAt string `json:"updatedAt"`
}

const multicaNamespace = "multica"

// multicaBinding belongs to the exporter. The configured target is verified
// separately, and Reply progress belongs to the current Ticket card.
type multicaBinding struct {
	IssueID              string `json:"issueId,omitempty"`
	LastPublishedReplyID string `json:"lastPublishedReplyId,omitempty"`
}

type CoreClient struct {
	baseURL string
	token   string
	http    *http.Client
}

type changePage[T any] struct {
	Items          []T    `json:"items"`
	NextCursor     string `json:"nextCursor"`
	UpdatedThrough string `json:"updatedThrough"`
}

func NewCoreClient(baseURL, operatorToken string) *CoreClient {
	return &CoreClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   operatorToken,
		http: &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func (c *CoreClient) ListIssues(ctx context.Context, updatedSince, cursor string, limit int) (changePage[Issue], error) {
	var page changePage[Issue]
	err := c.request(ctx, http.MethodGet, "/apis/core/v1/issues", pageQuery(updatedSince, cursor, limit), nil, &page)
	return page, err
}

func (c *CoreClient) ListTickets(ctx context.Context, updatedSince, issueCreatedAtFrom, cursor string, limit int) (changePage[Ticket], error) {
	var page changePage[Ticket]
	query := pageQuery(updatedSince, cursor, limit)
	if issueCreatedAtFrom != "" {
		query.Set("issueCreatedAtFrom", issueCreatedAtFrom)
	}
	err := c.request(ctx, http.MethodGet, "/apis/core/v1/tickets", query, nil, &page)
	return page, err
}

func pageQuery(since, cursor string, limit int) url.Values {
	query := url.Values{"limit": {strconv.Itoa(limit)}}
	if since != "" {
		query.Set("updatedSince", since)
	}
	if cursor != "" {
		query.Set("cursor", cursor)
	}
	return query
}

func (c *CoreClient) Issue(ctx context.Context, id string) (mirror.Issue, error) {
	var issue mirror.Issue
	err := c.request(ctx, http.MethodGet, resourcePath(CandidateKey{Kind: IssueCandidate, ID: id}), nil, nil, &issue)
	return issue, err
}

func (c *CoreClient) Ticket(ctx context.Context, id string) (mirror.Ticket, error) {
	var ticket mirror.Ticket
	if err := c.request(ctx, http.MethodGet, resourcePath(CandidateKey{Kind: TicketCandidate, ID: id}), nil, nil, &ticket); err != nil {
		return ticket, err
	}
	// The operator endpoint pages in ascending event sequence by default.
	query := url.Values{"ticketId": {id}, "limit": {"200"}}
	for {
		var page changePage[struct {
			mirror.Reply
			Kind string `json:"kind"`
		}]
		if err := c.request(ctx, http.MethodGet, "/apis/core/v1/internal-events", query, nil, &page); err != nil {
			return ticket, err
		}
		for _, event := range page.Items {
			if event.Kind == "ticket_reply" {
				ticket.Replies = append(ticket.Replies, event.Reply)
			}
		}
		if page.NextCursor == "" {
			return ticket, nil
		}
		query.Set("cursor", page.NextCursor)
	}
}

func resourcePath(key CandidateKey) string {
	return "/apis/core/v1/" + key.Kind + "s/" + url.PathEscape(key.ID)
}

var errBinding = errors.New("invalid Multica binding in Core")

func (c *CoreClient) binding(ctx context.Context, key CandidateKey) (multicaBinding, error) {
	var fields map[string]json.RawMessage
	if err := c.request(ctx, http.MethodGet, resourcePath(key)+"/meta/"+multicaNamespace, nil, nil, &fields); err != nil {
		return multicaBinding{}, err
	}
	if fields == nil {
		return multicaBinding{}, errBinding
	}
	if len(fields) == 0 {
		return multicaBinding{}, nil
	}
	var binding multicaBinding
	if json.Unmarshal(fields["issueId"], &binding.IssueID) != nil || len(binding.IssueID) != 36 || uuid.Validate(binding.IssueID) != nil {
		return multicaBinding{}, errBinding
	}
	delete(fields, "issueId")
	if progress, ok := fields["lastPublishedReplyId"]; ok {
		if key.Kind != TicketCandidate || json.Unmarshal(progress, &binding.LastPublishedReplyID) != nil || binding.LastPublishedReplyID == "" {
			return multicaBinding{}, errBinding
		}
		delete(fields, "lastPublishedReplyId")
	}
	if len(fields) != 0 {
		return multicaBinding{}, errBinding
	}
	return binding, nil
}

func (c *CoreClient) saveBinding(ctx context.Context, key CandidateKey, binding multicaBinding) error {
	body, err := json.Marshal(binding)
	if err != nil {
		return err
	}
	return c.request(ctx, http.MethodPut, resourcePath(key)+"/meta/"+multicaNamespace, nil, body, nil)
}

type coreStatusError int

func (e coreStatusError) Error() string {
	return fmt.Sprintf("Core HTTP status %d", e)
}

var (
	errCoreRequest = errors.New("request to Core failed")
	errCoreReceipt = errors.New("invalid Core response")
)

func (c *CoreClient) request(ctx context.Context, method, path string, query url.Values, body []byte, out any) error {
	target := c.baseURL + path
	if len(query) != 0 {
		target += "?" + query.Encode()
	}
	request, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return errCoreRequest
	}
	request.Header.Set("Authorization", "Bearer "+c.token)
	expected := http.StatusOK
	if method == http.MethodPut {
		request.Header.Set("Content-Type", "application/json")
		expected = http.StatusNoContent
	}
	response, err := c.http.Do(request)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return ctxError(err)
		}
		return errCoreRequest
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != expected {
		return coreStatusError(response.StatusCode)
	}
	if out == nil {
		return nil
	}
	decoder := json.NewDecoder(response.Body)
	if err := decoder.Decode(out); err != nil {
		return errCoreReceipt
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return errCoreReceipt
	}
	return nil
}

func ctxError(err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	return context.DeadlineExceeded
}
