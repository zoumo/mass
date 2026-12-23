package github

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/superagent/core/pkg/triggeridentity"
	"github.com/zoumo/mass/superagent/triggers/internal/coreclient"
	"github.com/zoumo/mass/superagent/triggers/internal/trigger"
)

type githubDeliveryState struct {
	Accepted          uint64             `json:"accepted,omitempty"`
	Duplicates        uint64             `json:"duplicates,omitempty"`
	LastReceipt       coreclient.Receipt `json:"lastReceipt,omitzero"`
	LastDeliveryError string             `json:"lastDeliveryError,omitempty"`
	NextDeliveryAt    time.Time          `json:"nextDeliveryAt,omitzero"`
	DeliveryFailures  int                `json:"deliveryFailures,omitempty"`
	Backlog           int                `json:"-"`
}

type githubStreamState struct {
	EnabledAt     time.Time
	LastSuccessAt time.Time
	NextAttemptAt time.Time
	LastError     string
	Failures      int
	Items         map[string]githubRecord
	ItemCount     int
	Active        bool
}

type githubRecord struct {
	Version   uint64          `json:"version"`
	UpdatedAt time.Time       `json:"updatedAt"`
	Data      json.RawMessage `json:"data"`
}

type githubReplyTarget struct {
	Version     int    `json:"version"`
	Kind        string `json:"kind"`
	Repository  string `json:"repository"`
	SubjectType string `json:"subjectType"`
	Number      int    `json:"number"`
	SubjectID   string `json:"subjectId"`
}

// A scope returns all its observations only after the complete read succeeds.
// A blank kind stores the record without generating a message.
type githubObservation struct {
	Key                    string
	UpdatedAt              time.Time
	Data                   json.RawMessage
	Kind, Title, Body, URL string
	ThreadID               string
	Actor                  string
	Human                  bool
	SnapshotOnly           bool
	ReplyTarget            *githubReplyTarget
	SourceEventID          string
	At                     time.Time
	Meta                   map[string]any
}

func (o githubObservation) submission(repo githubRepository, stream string, version uint64) (coreclient.TriggerSubmission, error) {
	key := fmt.Sprintf("github:v8\n%s\n%s\n%s\n%s\n%d", repo.Repository, stream, o.Key, o.Kind, version)
	id := fmt.Sprintf("github:%x", sha256.Sum256([]byte(key)))
	return o.submissionWithID(repo, id, version)
}

func (o githubObservation) stableSubmission(repo githubRepository, stream string, version uint64) (coreclient.TriggerSubmission, error) {
	if o.Kind != "notification_received" {
		if object, ok := githubObjectIDFromThread(repo.Repository, o.ThreadID); ok {
			stream = object.scope()
		}
	}
	key := fmt.Sprintf("github:v8\n%s\n%s\n%s\n%s\n%d", repo.Repository, stream, o.Key, o.Kind, version)
	id := fmt.Sprintf("github:%x", sha256.Sum256([]byte(key)))
	return o.submissionWithID(repo, id, version)
}

func (o githubObservation) submissionWithID(repo githubRepository, id string, version uint64) (coreclient.TriggerSubmission, error) {
	if o.Actor == "" {
		o.Actor = "github-trigger"
	}
	meta := make(map[string]any, len(o.Meta)+6)
	maps.Copy(meta, o.Meta)
	meta["repository"] = repo.Repository
	meta["observation"] = o.Kind
	meta["observationVersion"] = version
	meta["human"] = o.Human
	if o.SourceEventID != "" {
		meta["sourceEventId"] = o.SourceEventID
	}
	content := []events.ContentBlock{trigger.SourceText(githubMessageText(o.Title, o.Body, repo.Prompt), o.Actor, o.At)}
	policy := "router"
	prURL := ""
	if strings.HasPrefix(o.ThreadID, "https://github.com/"+repo.Repository+"/pull/") {
		policy = "direct"
		prURL = o.ThreadID
		content = append(content, trigger.WebLink(prURL))
	} else if triggeridentity.IsCanonicalGitHubIssueThread(o.ThreadID) {
		policy = "direct"
	}
	if o.URL != "" && o.URL != prURL {
		content = append(content, trigger.WebLink(o.URL))
	}
	diagnostics, err := json.Marshal(meta)
	if err != nil {
		return coreclient.TriggerSubmission{}, err
	}
	var replyTarget json.RawMessage
	if o.ReplyTarget != nil {
		replyTarget, err = json.Marshal(o.ReplyTarget)
		if err != nil {
			return coreclient.TriggerSubmission{}, err
		}
	}
	return coreclient.TriggerSubmission{OperationID: id, Message: coreclient.TriggerMessage{
		SourceMessageID: id, ThreadID: o.ThreadID, RoutingPolicy: policy, Content: content, Meta: diagnostics,
	}, ReplyTarget: replyTarget}, nil
}

var githubTextEscaper = strings.NewReplacer(
	"<github-source>", "&lt;github-source&gt;", "</github-source>", "&lt;/github-source&gt;",
	"<repository-context>", "&lt;repository-context&gt;", "</repository-context>", "&lt;/repository-context&gt;",
)

func githubMessageText(title, body, prompt string) string {
	text := "<github-source>\n" + githubTextEscaper.Replace(title+"\n\n"+body) + "\n</github-source>"
	if strings.TrimSpace(prompt) != "" {
		text += "\n\n<repository-context>\n仓库配置补充上下文\n" + githubTextEscaper.Replace(prompt) + "\n</repository-context>"
	}
	return text
}
