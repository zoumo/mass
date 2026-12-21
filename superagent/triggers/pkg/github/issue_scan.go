package github

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/shurcooL/githubv4"
)

func readGitHubOpenFollowUpIssues(ctx context.Context, api *githubAPI, repo string) ([]githubIssueScan, error) {
	states := []githubv4.IssueState{githubv4.IssueStateOpen}
	labels := []githubv4.String{githubLabelFollowUp}
	var issues []githubIssueScan
	err := githubPages(func(cursor *githubv4.String) (githubConnection[githubIssueScan], error) {
		return readGitHubIssueScanPage(ctx, api, repo, cursor, states, labels)
	}, func(nodes []githubIssueScan) error {
		issues = append(issues, nodes...)
		return nil
	})
	return issues, err
}

func (t *githubTrigger) pollIssueScans(ctx context.Context) error {
	for _, repo := range t.config.Repositories {
		if ctx.Err() != nil || time.Now().Before(t.api.pauseUntil) {
			return nil //nolint:nilerr // Cancellation or rate-limit pause ends this poll cycle.
		}
		stream, err := t.store.stream(repo.Repository, githubIssueScanScope)
		if err != nil {
			return errors.New("cannot read GitHub Issue scan state")
		}
		started := time.Now().UTC()
		if started.Before(stream.NextAttemptAt) {
			continue
		}
		issues, err := readGitHubOpenFollowUpIssues(ctx, t.api, repo.Repository)
		if ctx.Err() != nil {
			return nil //nolint:nilerr // Cancellation ends polling normally.
		}
		if err != nil {
			if err := t.finishPoll(ctx, repo.Repository, githubIssueScanScope, stream, started, t.interval, err); err != nil {
				return err
			}
			continue
		}
		for _, issue := range issues {
			if strings.EqualFold(issue.Typename, "PullRequest") {
				continue
			}
			object := githubObjectID{Kind: githubObjectIssueKind, Repository: repo.Repository, Number: issue.Number}
			if !object.valid() || issue.ID <= 0 || issue.CreatedAt.IsZero() ||
				issue.UpdatedAt.Before(issue.CreatedAt) || issue.State != "OPEN" && issue.State != "CLOSED" {
				continue
			}
			labels, labelErr := readAllGitHubLabels(ctx, t.api, repo.Repository, issue.Number, false, issue.Labels)
			if labelErr != nil {
				state, loadErr := t.store.loadGitHubObject(repo.Repository, object)
				if loadErr != nil {
					return errors.New("cannot read GitHub object state")
				}
				if err := t.recordGitHubObjectReadFailure(repo, object, state, started, labelErr); err != nil {
					return err
				}
				if ctx.Err() != nil || time.Now().Before(t.api.pauseUntil) {
					break
				}
				continue
			}
			names, err := githubLabelNames(githubConnection[githubLabel]{Nodes: labels})
			if err != nil {
				state, loadErr := t.store.loadGitHubObject(repo.Repository, object)
				if loadErr != nil {
					return errors.New("cannot read GitHub object state")
				}
				if err := t.recordGitHubObjectReadFailure(repo, object, state, started, err); err != nil {
					return err
				}
				continue
			}
			if err := t.observeGitHubObjectPolicy(repo, object, names, issue.State, started, time.Now().UTC()); err != nil {
				return err
			}
		}
		stream = githubWatchStream(stream, started, time.Now().UTC(), t.interval, nil, false)
		if err := t.store.savePoll(repo.Repository, githubIssueScanScope, stream, t.api.pauseUntil); err != nil {
			return errors.New("cannot persist GitHub Issue scan state")
		}
	}
	return nil
}
