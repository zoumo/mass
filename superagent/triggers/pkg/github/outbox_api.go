package github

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
)

var errGitHubReplyTargetChanged = errors.New("github_reply_target_changed")

const githubOutboxRequestTimeout = 15 * time.Second

func (target githubReplyTarget) discussionPath() string {
	return fmt.Sprintf("/repos/%s/issues/%d/comments", target.Repository, target.Number)
}

func (a *githubAPI) verifyOutboxTarget(ctx context.Context, target githubReplyTarget) error {
	collection := "issues"
	if target.SubjectType == "pull_request" {
		collection = "pulls"
	}
	var parent struct {
		ID          int64           `json:"id"`
		Number      int             `json:"number"`
		PullRequest json.RawMessage `json:"pull_request"`
	}
	path := fmt.Sprintf("/repos/%s/%s/%d", target.Repository, collection, target.Number)
	if _, err := a.readOutboxREST(ctx, path, &parent); err != nil {
		return err
	}
	if strconv.FormatInt(parent.ID, 10) != target.SubjectID || parent.Number != target.Number ||
		target.SubjectType == "issue" && len(parent.PullRequest) != 0 {
		return errGitHubReplyTargetChanged
	}
	return nil
}

type githubOutboxComment struct {
	ID   int64  `json:"id"`
	URL  string `json:"html_url"`
	Body string `json:"body"`
	User struct {
		ID uint64 `json:"id"`
	} `json:"user"`
}

func (c githubOutboxComment) matches(target githubReplyTarget, account, marker string) bool {
	if c.ID <= 0 || c.User.ID == 0 || account != strconv.FormatUint(c.User.ID, 10) || !strings.Contains(c.Body, marker) {
		return false
	}
	number, thread, err := githubDiscussionThreadID(c.URL, target.Repository, "issue_comment", c.ID)
	if err != nil || number != target.Number {
		return false
	}
	return thread == githubObjectURL(target.Repository, "issues", number) ||
		target.SubjectType == "pull_request" && thread == githubObjectURL(target.Repository, "pull", number)
}

type githubCommentCursor struct {
	page       int
	incomplete bool
}

type githubCommentPage struct {
	comment githubOutboxComment
	next    githubCommentCursor
}

func (a *githubAPI) readOutboxCommentPage(ctx context.Context, target githubReplyTarget, account, marker string, cursor githubCommentCursor) (githubCommentPage, error) {
	var comments []githubOutboxComment
	path := fmt.Sprintf("%s?per_page=100&page=%d", target.discussionPath(), cursor.page)
	headers, err := a.readOutboxREST(ctx, path, &comments)
	if err != nil {
		return githubCommentPage{}, err
	}
	if comments == nil {
		return githubCommentPage{}, errors.New("github_invalid_comment_page")
	}
	for _, comment := range comments {
		if comment.matches(target, account, marker) {
			return githubCommentPage{comment: comment}, nil
		}
		if strings.Contains(comment.Body, marker) && (comment.User.ID == 0 || strconv.FormatUint(comment.User.ID, 10) == account) {
			cursor.incomplete = true
		}
	}
	next, err := a.nextOutboxCommentPage(headers.Values("Link"), cursor.page)
	if err != nil {
		return githubCommentPage{}, err
	}
	if next {
		cursor.page++
		return githubCommentPage{next: cursor}, nil
	}
	if cursor.incomplete {
		return githubCommentPage{}, errors.New("github_invalid_matching_comment")
	}
	return githubCommentPage{}, nil
}

func (a *githubAPI) nextOutboxCommentPage(links []string, page int) (bool, error) {
	for _, header := range links {
		for link := range strings.SplitSeq(header, ",") {
			target, attributes, ok := strings.Cut(strings.TrimSpace(link), ">")
			if !ok || !strings.HasPrefix(target, "<") {
				return false, errors.New("github_invalid_comment_pagination")
			}
			next := false
			for attribute := range strings.SplitSeq(attributes, ";") {
				field := strings.TrimSpace(attribute)
				next = next || field == `rel="next"` || field == "rel=next"
			}
			if !next {
				continue
			}
			uri, err := url.Parse(strings.TrimPrefix(target, "<"))
			if err != nil || uri.User != nil ||
				uri.Scheme+"://"+uri.Host != a.origin || uri.Query().Get("page") != strconv.Itoa(page+1) {
				return false, errors.New("github_invalid_comment_pagination")
			}
			return true, nil
		}
	}
	return false, nil
}

func (a *githubAPI) readOutboxREST(ctx context.Context, path string, result any) (http.Header, error) {
	if time.Now().Before(a.pauseUntil) {
		return nil, errGitHubRateLimited
	}
	ctx, cancel := context.WithTimeout(ctx, githubOutboxRequestTimeout)
	defer cancel()
	return a.outboxREST(ctx, http.MethodGet, path, nil, http.StatusOK, result)
}

func (a *githubAPI) postOutboxComment(ctx context.Context, target githubReplyTarget, body string) (githubOutboxComment, error) {
	var comment githubOutboxComment
	payload, err := json.Marshal(map[string]string{"body": body})
	if err != nil {
		return comment, err
	}
	_, err = a.outboxREST(ctx, http.MethodPost, target.discussionPath(), bytes.NewReader(payload), http.StatusCreated, &comment)
	return comment, err
}

func (a *githubAPI) outboxREST(ctx context.Context, method, path string, body io.Reader, expected int, result any) (http.Header, error) {
	request, err := http.NewRequestWithContext(ctx, method, a.origin+path, body)
	if err != nil {
		return nil, errors.New("github_invalid_outbox_request")
	}
	client := a.http
	if method == http.MethodPost {
		request.Header.Set("Content-Type", "application/json")
		request.GetBody = nil
		client = a.postHTTP
	}
	response, err := client.Do(request)
	if err != nil {
		if rejection := githubEgressRejection(err); rejection != nil {
			return nil, rejection
		}
		return nil, errors.New("github_outbox_request_failed")
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if response.StatusCode != expected {
		if githubRateLimitRejection(response.StatusCode, response.Header, data) {
			return nil, errGitHubRateLimited
		}
		return nil, githubHTTPError{response.StatusCode}
	}
	if err != nil || json.Unmarshal(data, result) != nil {
		return nil, errors.New("github_invalid_outbox_response")
	}
	return response.Header, nil
}
