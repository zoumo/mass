package issue

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/routing"
)

var (
	githubPullPath  = regexp.MustCompile(`(?i)^/([a-z0-9-]+)/([a-z0-9_.-]+)/pull/(\d+)/?$`)
	antCodePullPath = regexp.MustCompile(`/pull_requests/\d+/?$`)
)

func canonicalPullRequestURL(raw string) (string, error) {
	invalid := model.Problem("invalid_argument", "expected an absolute HTTP(S) pull request URL without credentials")
	u, err := url.Parse(raw)
	if err != nil || !model.ValidTriggerThreadID(raw) || strings.ContainsFunc(raw, unicode.IsSpace) ||
		(u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return "", invalid
	}
	if _, err := url.QueryUnescape(u.RawQuery); err != nil {
		return "", invalid
	}
	if strings.EqualFold(u.Hostname(), "github.com") {
		parts := githubPullPath.FindStringSubmatch(u.EscapedPath())
		if parts == nil {
			return "", invalid
		}
		number, err := strconv.Atoi(parts[3])
		if err != nil || number < 1 {
			return "", invalid
		}
		return fmt.Sprintf("https://github.com/%s/%s/pull/%d", strings.ToLower(parts[1]), strings.ToLower(parts[2]), number), nil
	}
	if antCodePullPath.MatchString(u.EscapedPath()) {
		u.RawQuery, u.Fragment, u.RawFragment, u.ForceQuery = "", "", "", false
		return u.String(), nil
	}
	return raw, nil
}

// CanonicalPullRequestURL is exported for package-local and component tests
// that validate the stable provider URL identity.
func CanonicalPullRequestURL(raw string) (string, error) { return canonicalPullRequestURL(raw) }

func (s *Service) RegisterPullRequests(ctx context.Context, b Binding, raw []byte) (json.RawMessage, error) {
	if b.Role != "issue" && b.Role != "ticket" {
		return nil, model.Problem("forbidden", "only Issue and Ticket can register pull requests")
	}
	var request struct {
		OperationID string   `json:"operationId"`
		URLs        []string `json:"urls"`
	}
	if err := decodeStrict(raw, &request); err != nil {
		return nil, err
	}
	if len(request.URLs) == 0 {
		return nil, model.Problem("invalid_argument", "urls must contain at least one pull request")
	}
	urls := make([]string, 0, len(request.URLs))
	seen := make(map[string]bool, len(request.URLs))
	for _, rawURL := range request.URLs {
		canonical, err := canonicalPullRequestURL(rawURL)
		if err != nil {
			return nil, err
		}
		if !seen[canonical] {
			seen[canonical] = true
			urls = append(urls, canonical)
		}
	}
	return s.commit(ctx, b, "issue.pull_request_register", request.OperationID, func(ctx context.Context, tx *sql.Tx, b Binding) (any, error) {
		key := model.CreationKey("pr", b.OwnerID, request.OperationID)
		eventID := model.CreationID(key, urls)
		var existing string
		err := tx.QueryRowContext(ctx, "SELECT event_id FROM internal_events WHERE event_id GLOB ?", key+"_*").Scan(&existing)
		if err == nil {
			if existing != eventID {
				return nil, model.Problem("conflict", "operationId has different pull request parameters")
			}
			return map[string]string{"event_id": eventID}, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, storageError()
		}
		issueID := b.OwnerID
		recipient := delivery.Identity{Kind: "core"}
		if b.Role == "ticket" {
			issueID = b.IssueID
			recipient = participant("issue", issueID)
		}
		value, err := Read(ctx, tx, issueID)
		if err != nil {
			return nil, err
		}
		references, err := subscribePullRequests(ctx, tx, &value, urls)
		if err != nil {
			return nil, err
		}
		event := delivery.Event{
			ID: eventID, Kind: "pull_request_registered",
			Sender: bindingIdentity(b), Recipient: recipient,
			Content: markdownText(strings.Join(urls, "\n")), Refs: references,
			InternalInfo: mustJSON(map[string]string{"event_id": eventID}),
		}
		if err := delivery.EnqueueEvent(ctx, tx, event); err != nil {
			return nil, err
		}
		return map[string]string{"event_id": eventID}, nil
	}, nil)
}

func subscribePullRequests(ctx context.Context, tx *sql.Tx, value *Issue, urls []string) ([]delivery.Reference, error) {
	references := make([]delivery.Reference, 0, len(urls))
	byURL := make(map[string]int, len(value.PullRequests))
	for i, pull := range value.PullRequests {
		byURL[pull.CanonicalURL] = i
	}
	at := model.Now()
	changed := false
	for _, threadID := range urls {
		index, known := byURL[threadID]
		if !known {
			if _, err := routing.UpsertThread(ctx, tx, threadID, "", "", at, ""); err != nil {
				return nil, err
			}
			index = len(value.PullRequests)
			value.PullRequests = append(value.PullRequests, PullRequest{
				ID: fmt.Sprintf("%s-pr%d", value.ID, index+1), IssueID: value.ID,
				CanonicalURL: threadID, ThreadID: threadID, CreatedAt: at,
			})
			byURL[threadID] = index
		}
		pull := &value.PullRequests[index]
		created, err := routing.EnsureSubscription(ctx, tx, routing.Subscription{ThreadID: threadID, IssueID: value.ID, PullRequestID: pull.ID, CreatedAt: at})
		if err != nil {
			return nil, err
		}
		changed = changed || !known || created
		references = append(references, delivery.Reference{Kind: "pull_request", ID: pull.ID})
	}
	if changed {
		value.Revision++
		if err := Save(ctx, tx, value); err != nil {
			return nil, err
		}
	}
	return references, nil
}

func markdownText(text string) *model.StructuredContent {
	return &model.StructuredContent{Type: "markdown", Data: mustJSON(struct {
		Text string `json:"text"`
	}{Text: text})}
}

func mustJSON(value any) json.RawMessage {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return raw
}
