package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

type PullRequest struct {
	ID             string `json:"id"`
	CanonicalURL   string `json:"canonicalUrl"`
	IssueID        string `json:"issueId"`
	ThreadID       string `json:"threadId"`
	SubscriptionID string `json:"subscriptionId,omitempty" doc:"Current subscription for this Issue and Thread. Absent after unsubscribe."`
	CreatedAt      string `json:"createdAt"`
}

// PR registrations outlive subscriptions. Resolve the current relationship
// in the same snapshot as the Issue, including subscriptions created by routing.
const issueWithSubscriptions = `json_replace(` + issueProjection + `,'$.pullRequests',(
 SELECT json_group_array(json_patch(pr.value,json_object('subscriptionId',sub.id)) ORDER BY pr.key)
 FROM json_each(issues.body,'$.pullRequests') pr
 LEFT JOIN thread_subscriptions sub ON sub.issue_id=issues.id AND sub.thread_id=pr.value->>'$.threadId'
))`

var (
	githubPullPath  = regexp.MustCompile(`(?i)^/([a-z0-9-]+)/([a-z0-9_.-]+)/pull/(\d+)/?$`)
	antCodePullPath = regexp.MustCompile(`/pull_requests/\d+/?$`)
)

func canonicalPullRequestURL(raw string) (string, error) {
	invalid := problem("invalid_argument", "expected an absolute HTTP(S) pull request URL without credentials")
	u, err := url.Parse(raw)
	if err != nil || !validTriggerThreadID(raw) || strings.ContainsFunc(raw, unicode.IsSpace) ||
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
	// AntCode publishes the PR page without query or fragment. Other
	// providers may use both as part of the Thread identity.
	if antCodePullPath.MatchString(u.EscapedPath()) {
		u.RawQuery, u.Fragment, u.RawFragment, u.ForceQuery = "", "", "", false
		return u.String(), nil
	}
	return raw, nil
}

func (s *Store) registerPullRequests(ctx context.Context, b SessionBinding, raw []byte) (json.RawMessage, error) {
	if b.Role != "issue" && b.Role != "ticket" {
		return nil, problem("forbidden", "only Issue and Ticket can register pull requests")
	}
	var request struct {
		OperationID string   `json:"operationId"`
		URLs        []string `json:"urls"`
	}
	if err := decodeStrict(raw, &request); err != nil {
		return nil, err
	}
	if len(request.URLs) == 0 {
		return nil, problem("invalid_argument", "urls must contain at least one pull request")
	}
	var urls []string
	seen := make(map[string]bool)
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

	return s.commitWork(ctx, b, "register_pull_requests", request.OperationID, func(ctx context.Context, tx *sql.Tx, b SessionBinding) (any, error) {
		// Check the immutable registration before touching a subscription
		// that the Issue may have removed since the original call.
		key := creationKey("pr", b.OwnerID, request.OperationID)
		eventID := creationID(key, urls)
		receipt := map[string]string{"event_id": eventID}
		exists, err := existingCreation(ctx, tx, "internal_events", "event_id", key, eventID)
		if err != nil || exists {
			return receipt, err
		}
		issueID := b.OwnerID
		recipient := eventIdentity{Kind: "core"}
		if b.Role == "ticket" {
			issueID = b.IssueID
			recipient = participant("issue", issueID)
		}
		issue, err := readIssue(ctx, tx, issueID)
		if err != nil {
			return nil, err
		}
		event := internalEvent{
			ID:        eventID,
			Kind:      "pull_request_registered",
			Sender:    participant(b.Role, b.OwnerID),
			Recipient: recipient,
			Content:   markdownText(strings.Join(urls, "\n")),
		}
		event.Refs, err = subscribePullRequests(ctx, tx, &issue, urls)
		if err != nil {
			return nil, err
		}
		return receipt, enqueueInternalEvent(ctx, tx, event)
	})
}

func subscribePullRequests(ctx context.Context, tx *sql.Tx, issue *Issue, urls []string) ([]EventReference, error) {
	refs := make([]EventReference, 0, len(urls))
	byURL := make(map[string]int, len(issue.PullRequests))
	for i, pr := range issue.PullRequests {
		byURL[pr.CanonicalURL] = i
	}
	at := now()
	changed := false
	for _, threadID := range urls {
		index, known := byURL[threadID]
		if !known {
			if _, err := upsertThread(ctx, tx, threadID, "", "", at, ""); err != nil {
				return nil, err
			}
			index = len(issue.PullRequests)
			issue.PullRequests = append(issue.PullRequests, PullRequest{
				ID: fmt.Sprintf("%s-pr%d", issue.ID, index+1), IssueID: issue.ID,
				CanonicalURL: threadID, ThreadID: threadID, CreatedAt: at,
			})
		}
		pr := &issue.PullRequests[index]
		created, err := ensureSubscription(ctx, tx, Subscription{ThreadID: threadID, IssueID: issue.ID, PullRequestID: pr.ID, CreatedAt: at})
		if err != nil {
			return nil, err
		}
		changed = changed || !known || created
		refs = append(refs, EventReference{Kind: "pull_request", ID: pr.ID})
	}
	if changed {
		issue.Revision++
		return refs, saveIssue(ctx, tx, issue)
	}
	return refs, nil
}
