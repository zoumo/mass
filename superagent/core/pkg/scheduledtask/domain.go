package scheduledtask

import (
	"bytes"
	"encoding/json"
	"io"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/zoumo/mass/internal/promptwire"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

const (
	Active    = "active"
	Paused    = "paused"
	Completed = "completed"
)

type ScheduledTaskOwner struct {
	Type string `json:"type" enum:"issue"`
	ID   string `json:"id"`
}

type ScheduledTask struct {
	ID        string                `json:"id"`
	Owner     *ScheduledTaskOwner   `json:"owner,omitempty"`
	Schedule  ScheduledTaskSchedule `json:"schedule"`
	Content   []events.ContentBlock `json:"content"`
	Status    string                `json:"status" enum:"active,paused,completed"`
	NextRunAt string                `json:"nextRunAt,omitempty" format:"date-time"`
	Revision  int                   `json:"revision"`
	CreatedAt string                `json:"createdAt" format:"date-time"`
	UpdatedAt string                `json:"updatedAt" format:"date-time"`
}

type CreateScheduledTaskRequest struct {
	OperationID string                `json:"operationId"`
	Schedule    ScheduledTaskSchedule `json:"schedule"`
	Content     []events.ContentBlock `json:"content" minItems:"1" nullable:"false"`
}

func (r *CreateScheduledTaskRequest) UnmarshalJSON(data []byte) error {
	type request CreateScheduledTaskRequest
	wire := struct {
		*request
		Content promptwire.Blocks `json:"content"`
	}{
		request: (*request)(r),
		Content: r.Content,
	}
	if err := decodeStrict(data, &wire); err != nil {
		return err
	}
	r.Content = wire.Content
	return nil
}

type ScheduledTaskRevision struct {
	OperationID      string `json:"operationId"`
	ScheduledTaskID  string `json:"scheduledTaskId"`
	ExpectedRevision int    `json:"expectedRevision" minimum:"1"`
}

type ScheduledTaskChanges struct {
	Schedule *ScheduledTaskSchedule `json:"schedule,omitempty"`
	Content  *[]events.ContentBlock `json:"content,omitempty" minItems:"1"`
	Status   *string                `json:"status,omitempty" enum:"active,paused"`
}

type UpdateScheduledTaskRequest struct {
	ScheduledTaskRevision
	ScheduledTaskChanges
}

func (r *UpdateScheduledTaskRequest) UnmarshalJSON(data []byte) error {
	changes := changesInput{
		ScheduledTaskChanges: &r.ScheduledTaskChanges,
		Content:              (*promptwire.Blocks)(r.Content),
	}
	wire := struct {
		*ScheduledTaskRevision
		changesInput
	}{
		ScheduledTaskRevision: &r.ScheduledTaskRevision,
		changesInput:          changes,
	}
	return decodeUpdate(data, &wire, &wire.changesInput)
}

type ScheduledTaskPatch struct {
	ExpectedRevision int `json:"expectedRevision" minimum:"1"`
	ScheduledTaskChanges
}

func (r *ScheduledTaskPatch) UnmarshalJSON(data []byte) error {
	changes := changesInput{ScheduledTaskChanges: &r.ScheduledTaskChanges, Content: (*promptwire.Blocks)(r.Content)}
	wire := struct {
		ExpectedRevision int `json:"expectedRevision"`
		changesInput
	}{ExpectedRevision: r.ExpectedRevision, changesInput: changes}
	if err := decodeUpdate(data, &wire, &wire.changesInput); err != nil {
		return err
	}
	r.ExpectedRevision = wire.ExpectedRevision
	return nil
}

func ChangeFields() []string {
	return append([]string(nil), changeFields...)
}

func (*ScheduledTaskPatch) TransformSchema(_ huma.Registry, schema *huma.Schema) *huma.Schema {
	for _, field := range changeFields {
		schema.AnyOf = append(schema.AnyOf, &huma.Schema{Required: []string{field}})
	}
	return schema
}

// Validate each content member during decoding, before any subsequent member
// can overwrite it.
type changesInput struct {
	*ScheduledTaskChanges
	Content *promptwire.Blocks `json:"content"`
}

var changeFields = []string{"schedule", "content", "status"}

func decodeUpdate(data []byte, request any, changes *changesInput) error {
	if err := decodeStrict(data, request); err != nil {
		return err
	}
	// A null JSON member and an omitted member both decode to a nil pointer.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for name, raw := range fields {
		if bytes.Equal(raw, []byte("null")) && slices.ContainsFunc(changeFields, func(field string) bool {
			return strings.EqualFold(name, field)
		}) {
			return model.Problem("invalid_argument", name+" must not be null")
		}
	}
	changes.ScheduledTaskChanges.Content = (*[]events.ContentBlock)(changes.Content)
	return nil
}

func decodeStrict(data []byte, value any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(value); err != nil {
		return model.Problem("invalid_argument", "invalid or unknown JSON fields")
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return model.Problem("invalid_argument", "exactly one JSON value is required")
	}
	return nil
}
