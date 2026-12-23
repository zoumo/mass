package github

import (
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/zoumo/mass/superagent/core/pkg/triggeridentity"
)

const (
	githubLabelFollowUp = "mass-agent/follow-up"
	githubLabelIgnore   = "mass-agent/ignore"
)

const (
	githubPolicyFollow     = "follow"
	githubPolicyBlocked    = "blocked"
	githubPolicyRecovering = "recovering"
	githubPolicyUnverified = "unverified"
)

const (
	githubReasonIgnore             = "ignore"
	githubReasonIssueClosed        = "issue_closed"
	githubReasonPullClosed         = "pull_closed"
	githubReasonMissingFollowUp    = "missing_follow_up"
	githubReasonLabelReadFailed    = "label_read_failed"
	githubReasonLegacyRecheck      = "legacy_label_recheck"
	githubPolicySnapshotKey        = "policy"
	githubPolicyMigrationKey       = "migration"
	githubPolicyMigrationVersion   = 1
	githubPolicyMigrationStream    = "policy"
	githubIssueScanScope           = "issues"
	githubObjectScopePrefix        = "object/"
	githubObjectIssueKind          = "issue"
	githubObjectPullKind           = "pull_request"
	githubPolicyModeBlocked        = "blocked"
	githubPolicyModeUnverified     = "unverified"
	githubPolicyModeAdmit          = "admit"
	githubPolicyModeFollow         = "follow"
	githubPolicyModeRecover        = "recover"
	githubPolicyModeSilentBaseline = "silent_baseline"
)

type githubObjectID struct {
	Kind       string
	Repository string
	Number     int
}

func (o githubObjectID) scope() string {
	return fmt.Sprintf("%s%s/%d", githubObjectScopePrefix, o.Kind, o.Number)
}

func (o githubObjectID) key() string {
	return fmt.Sprintf("%s/%d", o.Kind, o.Number)
}

func (o githubObjectID) valid() bool {
	return (o.Kind == githubObjectIssueKind || o.Kind == githubObjectPullKind) &&
		triggeridentity.ValidGitHubRepository(o.Repository) && o.Number > 0
}

func parseGitHubObjectScope(repository, scope string) (githubObjectID, bool) {
	rest, ok := strings.CutPrefix(scope, githubObjectScopePrefix)
	if !ok {
		return githubObjectID{}, false
	}
	kind, number, ok := strings.Cut(rest, "/")
	if !ok {
		return githubObjectID{}, false
	}
	native, err := strconv.Atoi(number)
	if err != nil || native <= 0 {
		return githubObjectID{}, false
	}
	object := githubObjectID{Kind: kind, Repository: repository, Number: native}
	return object, object.valid()
}

func githubObjectIDFromThread(repository, raw string) (githubObjectID, bool) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Host != "github.com" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.Fragment != "" {
		return githubObjectID{}, false
	}
	parts := strings.Split(strings.TrimPrefix(parsed.Path, "/"), "/")
	if len(parts) != 4 || !strings.EqualFold(parts[0]+"/"+parts[1], repository) {
		return githubObjectID{}, false
	}
	var kind string
	switch parts[2] {
	case "issues":
		kind = githubObjectIssueKind
	case "pull":
		kind = githubObjectPullKind
	default:
		return githubObjectID{}, false
	}
	number, err := strconv.Atoi(parts[3])
	if err != nil || number <= 0 {
		return githubObjectID{}, false
	}
	object := githubObjectID{Kind: kind, Repository: repository, Number: number}
	return object, object.valid()
}

type githubPolicyEvaluation struct {
	State  string
	Reason string
}

func evaluateGitHubPolicy(kind string, labels []string) githubPolicyEvaluation {
	present := make(map[string]bool)
	for _, label := range labels {
		present[strings.ToLower(label)] = true
	}
	if present[strings.ToLower(githubLabelIgnore)] {
		return githubPolicyEvaluation{State: githubPolicyBlocked, Reason: githubReasonIgnore}
	}
	if kind == githubObjectPullKind {
		return githubPolicyEvaluation{State: githubPolicyFollow}
	}
	if present[strings.ToLower(githubLabelFollowUp)] {
		return githubPolicyEvaluation{State: githubPolicyFollow}
	}
	return githubPolicyEvaluation{State: githubPolicyBlocked, Reason: githubReasonMissingFollowUp}
}

type githubPolicyRecovery struct {
	StartedAt   time.Time `json:"startedAt"`
	CompletedAt time.Time `json:"completedAt,omitzero"`
}

type githubPolicyRecord struct {
	Revision           uint64                `json:"revision"`
	Kind               string                `json:"kind"`
	Number             int                   `json:"number"`
	Labels             []string              `json:"labels,omitempty"`
	LabelChangePending bool                  `json:"labelChangePending,omitempty"`
	State              string                `json:"state"`
	Reason             string                `json:"reason,omitempty"`
	ReadStartedAt      time.Time             `json:"readStartedAt,omitzero"`
	CheckedAt          time.Time             `json:"checkedAt,omitzero"`
	LastAttemptAt      time.Time             `json:"lastAttemptAt,omitzero"`
	LastEventAt        time.Time             `json:"lastEventAt,omitzero"`
	LastError          string                `json:"lastError,omitempty"`
	InFlight           string                `json:"inFlight,omitempty"`
	Admitted           bool                  `json:"admitted,omitempty"`
	EverFollowed       bool                  `json:"everFollowed,omitempty"`
	Suspended          bool                  `json:"suspended,omitempty"`
	BaselineNeeded     bool                  `json:"baselineNeeded,omitempty"`
	Legacy             bool                  `json:"legacy,omitempty"`
	Recovery           *githubPolicyRecovery `json:"recovery,omitempty"`
}

func (p *githubPolicyRecord) sameDiscussionPolicy(other githubPolicyRecord) bool {
	sameRecovery := p.Recovery == other.Recovery ||
		(p.Recovery != nil && other.Recovery != nil && *p.Recovery == *other.Recovery)
	return p.State == other.State && p.Reason == other.Reason && p.Admitted == other.Admitted &&
		p.EverFollowed == other.EverFollowed && p.Suspended == other.Suspended &&
		p.BaselineNeeded == other.BaselineNeeded && p.LabelChangePending == other.LabelChangePending &&
		p.LastEventAt.Equal(other.LastEventAt) && sameRecovery && !githubLabelsChanged(p.Labels, other.Labels)
}

func (p *githubPolicyRecord) keepsCIOnClose() bool {
	return p.State == githubPolicyBlocked && p.Reason == githubReasonPullClosed
}

func (p *githubPolicyRecord) allowsQueuedDelivery(isCI bool) bool {
	return !p.BaselineNeeded && (p.State == githubPolicyFollow ||
		isCI && (p.State == githubPolicyRecovering || p.keepsCIOnClose()))
}

func (p *githubPolicyRecord) recordGitHubEvents(observations []githubObservation) {
	for _, item := range observations {
		if item.Kind == "" {
			continue
		}
		at := item.At
		if at.IsZero() {
			at = item.UpdatedAt
		}
		if at.After(p.LastEventAt) {
			p.LastEventAt = at
		}
	}
}

func (p *githubPolicyRecord) markGitHubBaseline(checked time.Time, observations []githubObservation) {
	if checked.After(p.LastEventAt) {
		p.LastEventAt = checked
	}
	p.recordGitHubEvents(observations)
	for _, item := range observations {
		if item.At.After(p.LastEventAt) {
			p.LastEventAt = item.At
		}
		if item.UpdatedAt.After(p.LastEventAt) {
			p.LastEventAt = item.UpdatedAt
		}
	}
}

func (p *githubPolicyRecord) coversGitHubRevision(updatedAt time.Time) bool {
	return !updatedAt.IsZero() && !p.LastEventAt.Before(updatedAt)
}

func githubLabelsChanged(previous, current []string) bool {
	normalize := func(labels []string) []string {
		out := make([]string, 0, len(labels))
		for _, label := range labels {
			out = append(out, strings.ToLower(label))
		}
		sort.Strings(out)
		return out
	}
	oldLabels, newLabels := normalize(previous), normalize(current)
	if len(oldLabels) != len(newLabels) {
		return true
	}
	for i := range oldLabels {
		if oldLabels[i] != newLabels[i] {
			return true
		}
	}
	return false
}

type githubPolicyObservation struct {
	Kind          string
	Number        int
	Labels        []string
	ObjectState   string
	ReadStartedAt time.Time
	CheckedAt     time.Time
}

func sortGitHubLabels(labels []string) []string {
	out := append([]string(nil), labels...)
	sort.SliceStable(out, func(i, j int) bool {
		left, right := strings.ToLower(out[i]), strings.ToLower(out[j])
		if left == right {
			return out[i] < out[j]
		}
		return left < right
	})
	return out
}

func applyGitHubPolicyObservation(current *githubPolicyRecord, observation githubPolicyObservation, readErr string) (githubPolicyRecord, string) {
	next := githubPolicyRecord{Kind: observation.Kind, Number: observation.Number, State: githubPolicyUnverified}
	if current != nil {
		next = *current
		if current.Recovery != nil {
			recovery := *current.Recovery
			next.Recovery = &recovery
		}
	}
	next.LastAttemptAt = observation.CheckedAt
	if readErr != "" {
		next.State = githubPolicyUnverified
		next.Reason = githubReasonLabelReadFailed
		next.LastError = readErr
		next.ReadStartedAt = observation.ReadStartedAt
		return next, githubPolicyModeUnverified
	}
	evaluation := evaluateGitHubPolicy(observation.Kind, observation.Labels)
	if evaluation.State == githubPolicyFollow && !strings.EqualFold(observation.ObjectState, "open") {
		evaluation.State = githubPolicyBlocked
		evaluation.Reason = githubReasonIssueClosed
		if observation.Kind == githubObjectPullKind {
			evaluation.Reason = githubReasonPullClosed
		}
	}
	if current != nil && githubLabelsChanged(current.Labels, observation.Labels) {
		next.LabelChangePending = true
	}
	next.Labels = sortGitHubLabels(observation.Labels)
	next.CheckedAt = observation.CheckedAt
	next.ReadStartedAt = observation.ReadStartedAt
	next.LastError = ""
	if evaluation.State != githubPolicyFollow {
		next.State = evaluation.State
		next.Reason = evaluation.Reason
		next.Recovery = nil
		if next.EverFollowed {
			next.Suspended = true
		}
		return next, githubPolicyModeBlocked
	}

	next.Reason = ""
	if next.Recovery != nil && next.Recovery.CompletedAt.IsZero() {
		next.State = githubPolicyRecovering
		return next, githubPolicyModeRecover
	}
	next.State = githubPolicyFollow
	if next.BaselineNeeded {
		return next, githubPolicyModeSilentBaseline
	}
	if next.Suspended || current != nil && current.State == githubPolicyBlocked && current.EverFollowed {
		next.Suspended = false
		next.Recovery = &githubPolicyRecovery{StartedAt: observation.ReadStartedAt}
		next.State = githubPolicyRecovering
		return next, githubPolicyModeRecover
	}
	if observation.Kind == githubObjectPullKind {
		next.Admitted = true
		next.EverFollowed = true
		return next, githubPolicyModeFollow
	}
	if !next.Admitted {
		return next, githubPolicyModeAdmit
	}
	return next, githubPolicyModeFollow
}
