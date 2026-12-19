package github

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/shurcooL/githubv4"
)

type githubAuthor struct {
	Login string
	Type  string `graphql:"__typename" json:"__typename"`
	User  struct {
		DatabaseID uint64 `graphql:"databaseId" json:"databaseId"`
	} `graphql:"... on User" json:"-"`
}

type githubComment struct {
	ID        int64
	Body      string
	URL       string
	User      *githubAuthor
	CreatedAt time.Time
	UpdatedAt time.Time
	ReplyTo   int64
	ReviewID  int64
	CommitID  string
	Path      string
	Line      int
}

type githubDiscussionComment struct {
	FullDatabaseID githubDatabaseID `graphql:"fullDatabaseId" json:"fullDatabaseId"`
	Body           string
	URL            string
	Author         *githubAuthor
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

func (c githubDiscussionComment) comment() githubComment {
	return githubComment{ID: int64(c.FullDatabaseID), Body: c.Body, URL: c.URL, User: c.Author, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt}
}

type githubInlineComment struct {
	githubDiscussionComment
	ReplyTo *struct {
		FullDatabaseID githubDatabaseID `graphql:"fullDatabaseId"`
	}
	PullRequestReview *struct {
		FullDatabaseID githubDatabaseID `graphql:"fullDatabaseId"`
	}
	Commit *githubCommitOID
	Path   string
	Line   int
}

type githubReviewThread struct {
	ID       string
	Comments githubConnection[githubInlineComment] `graphql:"comments(first:1)"`
}

func readGitHubMainCommentPage(ctx context.Context, api *githubAPI, variables map[string]any, isIssue bool) (githubConnection[githubDiscussionComment], error) {
	type parent struct {
		Comments githubConnection[githubDiscussionComment] `graphql:"comments(first:100,after:$cursor)"`
	}
	if isIssue {
		var q struct {
			Repository struct {
				Issue parent `graphql:"issue(number:$number)"`
			} `graphql:"repository(owner:$owner,name:$name)"`
		}
		err := api.query(ctx, &q, variables)
		return q.Repository.Issue.Comments, err
	}
	var q struct {
		Repository struct {
			PullRequest parent `graphql:"pullRequest(number:$number)"`
		} `graphql:"repository(owner:$owner,name:$name)"`
	}
	err := api.query(ctx, &q, variables)
	return q.Repository.PullRequest.Comments, err
}

func readGitHubReviewThreadPage(ctx context.Context, api *githubAPI, variables map[string]any) (githubConnection[githubReviewThread], error) {
	var q struct {
		Repository struct {
			PullRequest struct {
				ReviewThreads githubConnection[githubReviewThread] `graphql:"reviewThreads(first:50,after:$cursor)"`
			} `graphql:"pullRequest(number:$number)"`
		} `graphql:"repository(owner:$owner,name:$name)"`
	}
	err := api.query(ctx, &q, variables)
	return q.Repository.PullRequest.ReviewThreads, err
}

func readGitHubInlineCommentPage(ctx context.Context, api *githubAPI, threadID string, cursor *githubv4.String) (githubConnection[githubInlineComment], error) {
	var q struct {
		Node struct {
			Thread struct {
				Comments githubConnection[githubInlineComment] `graphql:"comments(first:100,after:$cursor)"`
			} `graphql:"... on PullRequestReviewThread"`
		} `graphql:"node(id:$id)"`
	}
	err := api.query(ctx, &q, map[string]any{"id": threadID, "cursor": cursor})
	return q.Node.Thread.Comments, err
}

func (c githubInlineComment) comment() githubComment {
	comment := c.githubDiscussionComment.comment()
	if c.ReplyTo != nil {
		comment.ReplyTo = int64(c.ReplyTo.FullDatabaseID)
	}
	if c.PullRequestReview != nil {
		comment.ReviewID = int64(c.PullRequestReview.FullDatabaseID)
	}
	if c.Commit != nil {
		comment.CommitID = c.Commit.OID
	}
	comment.Path, comment.Line = c.Path, c.Line
	return comment
}

func githubCommentObservations(repo string, expectedNumber int, scope *githubStreamState, objectType string, comments []githubComment, suppress func(*githubComment) (bool, error)) ([]githubObservation, error) {
	byID := make(map[int64]githubComment, len(comments))
	for _, comment := range comments {
		if comment.ID <= 0 || comment.CreatedAt.IsZero() || comment.UpdatedAt.Before(comment.CreatedAt) {
			return nil, errors.New("github_invalid_comment")
		}
		if old, ok := byID[comment.ID]; !ok || !comment.UpdatedAt.Before(old.UpdatedAt) {
			byID[comment.ID] = comment
		}
	}
	var observations []githubObservation
	for id, comment := range byID {
		nativeID := strconv.FormatInt(id, 10)
		key := objectType + "/" + nativeID
		previous, known := scope.Items[key]
		if known && comment.UpdatedAt.Before(previous.UpdatedAt) {
			continue
		}
		number, threadID, err := githubDiscussionThreadID(comment.URL, repo, objectType, id)
		if err != nil {
			return nil, err
		}
		if number != expectedNumber {
			return nil, errors.New("github_invalid_discussion_number")
		}
		data := githubBodyDigest(comment.Body)
		if known && string(data) == string(previous.Data) && comment.UpdatedAt.Equal(previous.UpdatedAt) {
			continue
		}
		if suppress != nil {
			echo, err := suppress(&comment)
			if err != nil {
				return nil, err
			}
			if echo {
				observations = append(observations, githubObservation{Key: key, Data: data, UpdatedAt: comment.UpdatedAt, SnapshotOnly: true})
				continue
			}
		}
		kind := ""
		if !known && !comment.CreatedAt.Before(scope.EnabledAt) {
			kind = "comment_created"
		} else if !known && !comment.UpdatedAt.Before(scope.EnabledAt) {
			kind = "comment_edited"
		} else if known && string(data) != string(previous.Data) {
			kind = "comment_edited"
		}
		meta := map[string]any{"objectType": objectType, "objectId": nativeID, "number": number}
		if comment.ReplyTo > 0 {
			meta["inReplyToId"] = strconv.FormatInt(comment.ReplyTo, 10)
			meta["inReplyToURL"] = threadID + "#discussion_r" + strconv.FormatInt(comment.ReplyTo, 10)
		}
		if comment.ReviewID > 0 {
			meta["reviewId"] = strconv.FormatInt(comment.ReviewID, 10)
		}
		if comment.CommitID != "" {
			meta["commitSha"] = comment.CommitID
		}
		if comment.Path != "" {
			meta["path"] = comment.Path
			meta["line"] = comment.Line
		}
		actor, human := githubDiscussionAuthor(comment.User, meta)
		observations = append(observations, githubObservation{
			Key: key, Data: data, Kind: kind, UpdatedAt: comment.UpdatedAt, At: comment.UpdatedAt, Actor: actor, Human: human,
			URL: comment.URL, ThreadID: threadID, Title: fmt.Sprintf("GitHub %s %s#%d %s", objectType, repo, number, kind),
			Body: comment.Body, Meta: meta,
		})
	}
	githubSortObservations(observations)
	return observations, nil
}

var errGitHubCommentAuthorUnconfirmed = errors.New("github_comment_author_unconfirmed")

func suppressGitHubMainComment(accountID string, comment *githubComment, lookupAuthorID func(int64) (uint64, error)) (bool, error) {
	if comment.User == nil {
		return false, nil
	}
	if comment.User.Type == "User" && comment.User.User.DatabaseID <= 0 {
		authorID, err := lookupAuthorID(comment.ID)
		if err != nil {
			return false, err
		}
		author := *comment.User
		author.User.DatabaseID = authorID
		comment.User = &author
	}
	return strconv.FormatUint(comment.User.User.DatabaseID, 10) == accountID, nil
}

func (a *githubAPI) issueCommentAuthorID(ctx context.Context, repo string, commentID int64) uint64 {
	if time.Now().Before(a.pauseUntil) {
		return 0
	}
	endpoint := fmt.Sprintf("%s/repos/%s/issues/comments/%d", a.origin, repo, commentID)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return 0
	}
	response, err := a.http.Do(request)
	if err != nil {
		return 0
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return 0
	}
	var comment struct {
		ID   int64 `json:"id"`
		User struct {
			ID uint64 `json:"id"`
		} `json:"user"`
	}
	body, err := io.ReadAll(response.Body)
	if err != nil || json.Unmarshal(body, &comment) != nil || comment.ID != commentID || comment.User.ID <= 0 {
		return 0
	}
	return comment.User.ID
}

func githubBodyDigest(body string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(body))))
}

func githubDiscussionThreadID(raw, repo, kind string, nativeID int64) (int, string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil {
		return 0, "", errors.New("github_invalid_discussion_url")
	}
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if len(parts) != 4 || !strings.EqualFold(parts[0]+"/"+parts[1], repo) {
		return 0, "", errors.New("github_invalid_discussion_repository")
	}
	number, err := strconv.Atoi(parts[3])
	if err != nil || number <= 0 {
		return 0, "", errors.New("github_invalid_discussion_number")
	}
	suffix := strconv.FormatInt(nativeID, 10)
	if parts[2] == "pull" && (kind == "issue_comment" && u.Fragment == "issuecomment-"+suffix || kind == "review_comment" && u.Fragment == "discussion_r"+suffix || kind == "review" && u.Fragment == "pullrequestreview-"+suffix) {
		return number, githubObjectURL(repo, "pull", number), nil
	}
	if parts[2] == "issues" && kind == "issue_comment" && u.Fragment == "issuecomment-"+suffix {
		return number, githubObjectURL(repo, "issues", number), nil
	}
	return 0, "", errors.New("github_invalid_discussion_thread")
}

func githubDiscussionAuthor(author *githubAuthor, meta map[string]any) (string, bool) {
	if author == nil || author.Login == "" {
		return "github-unknown-author", false
	}
	meta["authorLogin"] = author.Login
	if author.User.DatabaseID > 0 {
		meta["authorId"] = strconv.FormatUint(author.User.DatabaseID, 10)
	}
	return author.Login, author.Type == "User"
}
