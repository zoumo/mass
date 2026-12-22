package github

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/shurcooL/githubv4"
)

const githubDiscussionRequestsPerRound = 8

var errGitHubDiscussionYield = errors.New("github_discussion_yield")

type githubDiscussionBudget int

func (b *githubDiscussionBudget) take(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if *b == 0 {
		return errGitHubDiscussionYield
	}
	*b--
	return nil
}

type githubDiscussionKey struct{ repository, scope string }

type githubDiscussionScan struct {
	notice         githubNotice
	object         githubObservation
	pull           *githubPullRecord
	policyRevision uint64
	labels         []string
	objectState    string
	pullOpen       bool
	main           githubDiscussionPages[githubDiscussionComment]
	reviews        githubDiscussionPages[githubReview]
	inline         githubInlineScan
	authorIDs      map[int64]uint64
}

type githubDiscussionPages[T any] struct {
	githubPagination
	nodes []T
}

func (t *githubTrigger) discardGitHubDiscussionScanOnFailure(key githubDiscussionKey, err error) {
	if err != nil && !errors.Is(err, errGitHubDiscussionYield) && !errors.Is(err, errGitHubCommentAuthorUnconfirmed) {
		delete(t.discussions, key)
	}
}

func (p *githubDiscussionPages[T]) read(ctx context.Context, budget *githubDiscussionBudget, readPage func(*githubv4.String) (githubConnection[T], error)) error {
	for !p.done {
		if err := budget.take(ctx); err != nil {
			return err
		}
		page, err := readPage(p.cursor)
		if err != nil {
			return err
		}
		if err := p.advance(page.PageInfo, page.Nodes != nil); err != nil {
			return err
		}
		p.nodes = append(p.nodes, page.Nodes...)
	}
	return nil
}

func (s *githubDiscussionScan) readPages(ctx context.Context, budget *githubDiscussionBudget, api *githubAPI, repo string) error {
	variables := githubRepositoryVariables(repo)
	variables["number"] = githubv4.Int(s.notice.Number)
	err := s.main.read(ctx, budget, func(cursor *githubv4.String) (githubConnection[githubDiscussionComment], error) {
		variables["cursor"] = cursor
		return readGitHubMainCommentPage(ctx, api, variables, !s.notice.Pull)
	})
	if err != nil || !s.notice.Pull {
		return err
	}
	if err := s.reviews.read(ctx, budget, func(cursor *githubv4.String) (githubConnection[githubReview], error) {
		variables["cursor"] = cursor
		return readGitHubReviewPage(ctx, api, variables)
	}); err != nil {
		return err
	}
	return s.inline.read(ctx, budget, api, variables)
}

func (s *githubDiscussionScan) discussion(ctx context.Context, budget *githubDiscussionBudget, api *githubAPI, repo string,
	stream *githubStreamState, echoAccountID string,
) ([]githubObservation, error) {
	commentItems := make([]githubComment, 0, len(s.main.nodes))
	for _, node := range s.main.nodes {
		commentItems = append(commentItems, node.comment())
	}
	var reviews, inlineItems []githubObservation
	if s.notice.Pull {
		var err error
		reviews, err = githubReviewObservations(repo, s.notice.Number, stream, s.reviews.nodes)
		if err != nil {
			return nil, err
		}
		inlineItems, err = githubCommentObservations(repo, s.notice.Number, stream, "review_comment", s.inline.comments, nil)
		if err != nil {
			return nil, err
		}
	}
	var suppress func(*githubComment) (bool, error)
	if echoAccountID != "" {
		suppress = func(comment *githubComment) (bool, error) {
			return suppressGitHubMainComment(echoAccountID, comment, func(id int64) (uint64, error) {
				if author := s.authorIDs[id]; author != 0 {
					return author, nil
				}
				if err := budget.take(ctx); err != nil {
					return 0, err
				}
				author := api.issueCommentAuthorID(ctx, repo, id)
				if author == 0 {
					return 0, errGitHubCommentAuthorUnconfirmed
				}
				if s.authorIDs == nil {
					s.authorIDs = make(map[int64]uint64)
				}
				s.authorIDs[id] = author
				return author, nil
			})
		}
	}
	items, err := githubCommentObservations(repo, s.notice.Number, stream, "issue_comment", commentItems, suppress)
	if err != nil {
		return nil, err
	}
	for index := range items {
		if items[index].Kind != "" {
			items[index].ReplyTarget = s.object.ReplyTarget
		}
	}
	return slices.Concat(items, reviews, inlineItems), nil
}

type githubInlineContinuation struct {
	id string
	githubPagination
}

type githubInlineScan struct {
	threads       githubPagination
	seen          map[string]bool
	continuations []githubInlineContinuation
	comments      []githubComment
}

func (s *githubInlineScan) read(ctx context.Context, budget *githubDiscussionBudget, api *githubAPI, variables map[string]any) error {
	for !s.threads.done || len(s.continuations) != 0 {
		if err := budget.take(ctx); err != nil {
			return err
		}
		if len(s.continuations) != 0 {
			thread := &s.continuations[0]
			page, err := readGitHubInlineCommentPage(ctx, api, thread.id, thread.cursor)
			if err != nil {
				return err
			}
			if err := thread.advance(page.PageInfo, page.Nodes != nil); err != nil {
				if page.Nodes == nil && page.PageInfo.HasNextPage == nil {
					*s = githubInlineScan{}
				}
				return err
			}
			s.comments = appendGitHubInlinePage(s.comments, page.Nodes)
			if thread.done {
				s.continuations[0] = githubInlineContinuation{}
				s.continuations = s.continuations[1:]
			}
			continue
		}
		variables["cursor"] = s.threads.cursor
		page, err := readGitHubReviewThreadPage(ctx, api, variables)
		if err != nil {
			return err
		}
		if err := s.acceptThreadPage(page); err != nil {
			return err
		}
	}
	return nil
}

func (s *githubInlineScan) acceptThreadPage(page githubConnection[githubReviewThread]) error {
	seen := make(map[string]bool, len(page.Nodes))
	var continuations []githubInlineContinuation
	var comments []githubComment
	for _, thread := range page.Nodes {
		if thread.ID == "" {
			return errors.New("github_invalid_review_thread")
		}
		if s.seen[thread.ID] || seen[thread.ID] {
			continue
		}
		continuation := githubInlineContinuation{id: thread.ID}
		if err := continuation.advance(thread.Comments.PageInfo, thread.Comments.Nodes != nil); err != nil {
			return err
		}
		if !continuation.done {
			continuations = append(continuations, continuation)
		}
		comments = appendGitHubInlinePage(comments, thread.Comments.Nodes)
		seen[thread.ID] = true
	}
	if err := s.threads.advance(page.PageInfo, page.Nodes != nil); err != nil {
		return err
	}
	if s.seen == nil {
		s.seen = seen
	} else {
		maps.Copy(s.seen, seen)
	}
	s.continuations = continuations
	s.comments = append(s.comments, comments...)
	return nil
}

func appendGitHubInlinePage(comments []githubComment, nodes []githubInlineComment) []githubComment {
	for _, node := range nodes {
		comments = append(comments, node.comment())
	}
	return comments
}
