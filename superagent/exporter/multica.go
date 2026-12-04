package exporter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	sourceKeyMetadata  = "superagent_export_key"
	sourceIDMetadata   = "superagent_source_id"
	sourceKindMetadata = "superagent_source_kind"
	sourceTimeMetadata = "superagent_updated_at"
	coreMetadata       = "superagent_core_id"
)

type MirrorIssue struct {
	ID          string         `json:"id"`
	Title       string         `json:"title"`
	Description string         `json:"description"`
	Status      string         `json:"status"`
	WorkspaceID string         `json:"workspace_id"`
	ProjectID   string         `json:"project_id"`
	ParentID    string         `json:"parent_issue_id"`
	Metadata    map[string]any `json:"metadata"`
}

type MirrorTarget struct {
	WorkspaceID string `json:"workspaceId"`
	ProjectID   string `json:"projectId"`
}

type CreateIssue struct {
	Key         string
	Kind        string
	SourceID    string
	UpdatedAt   string
	Title       string
	Description string
	Status      string
	ParentID    string
}

type UpdateIssue struct {
	Title       string
	Description string
	Status      string
	ParentID    string
}

type Mirror interface {
	Prepare(context.Context) (MirrorTarget, error)
	Find(context.Context, string, bool) (*MirrorIssue, error)
	Get(context.Context, string) (*MirrorIssue, error)
	Create(context.Context, CreateIssue) (*MirrorIssue, error)
	Update(context.Context, string, UpdateIssue) (*MirrorIssue, error)
	SetMetadata(context.Context, string, string, string) error
}

type commandRunner interface {
	Run(context.Context, string, []string, string) ([]byte, error)
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, name string, args []string, stdin string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		command.Stdin = strings.NewReader(stdin)
	}
	output, err := command.Output()
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return output, err
}

type MulticaCLI struct {
	config MulticaConfig
	runner commandRunner
	target MirrorTarget
}

func NewMulticaCLI(config MulticaConfig) *MulticaCLI {
	return &MulticaCLI{config: config, runner: execRunner{}}
}

func (m *MulticaCLI) Prepare(ctx context.Context) (MirrorTarget, error) {
	m.target = MirrorTarget{}
	var workspace struct {
		ID string `json:"id"`
	}
	if err := m.runJSON(ctx, &workspace, "workspace", "get", m.config.Workspace, "--output", "json"); err != nil {
		return MirrorTarget{}, err
	}
	if !fullUUID(workspace.ID) {
		return MirrorTarget{}, fmt.Errorf("resolve Multica workspace %q: expected a full UUID", m.config.Workspace)
	}
	m.target.WorkspaceID = workspace.ID

	var projects []struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	if err := m.runJSON(ctx, &projects, "project", "list", "--output", "json"); err != nil {
		return MirrorTarget{}, err
	}
	var projectID string
	for _, project := range projects {
		if project.ID == m.config.Project || strings.EqualFold(project.Title, m.config.Project) {
			if projectID != "" {
				return MirrorTarget{}, fmt.Errorf("multiple Multica projects match %q", m.config.Project)
			}
			projectID = project.ID
		}
	}
	if projectID == "" {
		return MirrorTarget{}, fmt.Errorf("no Multica project matches %q", m.config.Project)
	}
	if !fullUUID(projectID) {
		return MirrorTarget{}, fmt.Errorf("resolve Multica project %q: expected a full UUID", m.config.Project)
	}
	m.target.ProjectID = projectID
	return m.target, nil
}

func (m *MulticaCLI) Find(ctx context.Context, key string, checkMarker bool) (*MirrorIssue, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	var result struct {
		Issues  []MirrorIssue `json:"issues"`
		HasMore bool          `json:"has_more"`
	}
	err := m.runJSON(ctx, &result, "issue", "list", "--metadata", sourceKeyMetadata+"="+key,
		"--project", m.target.ProjectID, "--limit", "2", "--output", "json")
	if err != nil {
		return nil, err
	}
	if result.HasMore || len(result.Issues) > 1 {
		return nil, fmt.Errorf("multiple Multica issues match %s", key)
	}
	var match *MirrorIssue
	if len(result.Issues) == 1 {
		match = &result.Issues[0]
		if err := m.checkScope(match); err != nil {
			return nil, err
		}
		if match.Metadata[sourceKeyMetadata] != key {
			return nil, fmt.Errorf("unexpected source key on Multica issue %s", match.ID)
		}
		if !checkMarker {
			return match, nil
		}
	}

	var search struct {
		Issues []MirrorIssue `json:"issues"`
	}
	if err := m.runJSON(ctx, &search, "issue", "search", key, "--include-closed",
		"--project", m.target.ProjectID, "--limit", "20", "--output", "json"); err != nil {
		return nil, err
	}
	for index := range search.Issues {
		issue := &search.Issues[index]
		if !hasDescriptionMarker(issue.Description, key) {
			continue
		}
		if err := m.checkScope(issue); err != nil {
			return nil, err
		}
		if existingKey, exists := issue.Metadata[sourceKeyMetadata]; exists && existingKey != key {
			return nil, fmt.Errorf("conflicting source keys on Multica issue %s", issue.ID)
		}
		if match != nil && match.ID != issue.ID {
			return nil, fmt.Errorf("multiple Multica issues match %s", key)
		}
		match = issue
	}
	if len(search.Issues) >= 20 {
		return nil, fmt.Errorf("reached the Multica search result limit for %s", key)
	}
	return match, nil
}

func (m *MulticaCLI) Get(ctx context.Context, id string) (*MirrorIssue, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	var issue MirrorIssue
	if err := m.runJSON(ctx, &issue, "issue", "get", id, "--output", "json"); err != nil {
		return nil, err
	}
	if issue.ID != id {
		return nil, fmt.Errorf("readback for Multica issue %s returned a different ID", id)
	}
	if err := m.checkScope(&issue); err != nil {
		return nil, err
	}
	return &issue, nil
}

func (m *MulticaCLI) Create(ctx context.Context, issue CreateIssue) (*MirrorIssue, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	args := []string{
		"issue", "create", "--project", m.target.ProjectID, "--title", issue.Title,
		"--description-stdin", "--pr-auto-complete", "off", "--allow-duplicate", "--output", "json",
	}
	if issue.Status != "" {
		args = append(args, "--status", issue.Status)
	}
	if issue.ParentID != "" {
		args = append(args, "--parent", issue.ParentID)
	}
	var created MirrorIssue
	if err := m.runJSONStdin(ctx, issue.Description, &created, args...); err != nil {
		return nil, err
	}
	if !fullUUID(created.ID) {
		return nil, errors.New("create Multica issue: expected a full UUID")
	}
	return &created, nil
}

func (m *MulticaCLI) Update(ctx context.Context, id string, issue UpdateIssue) (*MirrorIssue, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	args := []string{
		"issue", "update", id, "--title", issue.Title, "--description-stdin",
		"--parent", issue.ParentID, "--no-start", "--pr-auto-complete", "off", "--output", "json",
	}
	if issue.Status != "" {
		args = append(args, "--status", issue.Status)
	}
	var updated MirrorIssue
	if err := m.runJSONStdin(ctx, issue.Description, &updated, args...); err != nil {
		return nil, err
	}
	return &updated, nil
}

func (m *MulticaCLI) SetMetadata(ctx context.Context, id, key, value string) error {
	if err := m.ready(); err != nil {
		return err
	}
	var ignored any
	return m.runJSON(ctx, &ignored, "issue", "metadata", "set", id,
		"--key", key, "--value", value, "--type", "string", "--output", "json")
}

func (m *MulticaCLI) ready() error {
	if m.target.WorkspaceID == "" || m.target.ProjectID == "" {
		return errors.New("unprepared Multica CLI target")
	}
	return nil
}

func (m *MulticaCLI) checkScope(issue *MirrorIssue) error {
	if !fullUUID(issue.ID) || issue.WorkspaceID != m.target.WorkspaceID || issue.ProjectID != m.target.ProjectID {
		return fmt.Errorf("issue %q is outside the prepared target", issue.ID)
	}
	return nil
}

func (m *MulticaCLI) args(args ...string) []string {
	result := []string{"--profile", m.config.Profile}
	if m.config.ServerURL != "" {
		result = append(result, "--server-url", m.config.ServerURL)
	}
	if m.target.WorkspaceID != "" {
		result = append(result, "--workspace-id", m.target.WorkspaceID)
	}
	return append(result, args...)
}

func (m *MulticaCLI) runJSON(ctx context.Context, out any, args ...string) error {
	return m.runJSONStdin(ctx, "", out, args...)
}

func (m *MulticaCLI) runJSONStdin(ctx context.Context, stdin string, out any, args ...string) error {
	operation := strings.Join(args[:2], " ")
	raw, err := m.runner.Run(ctx, m.config.Binary, m.args(args...), stdin)
	if err != nil {
		return fmt.Errorf("run Multica %s: %w", operation, err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode Multica %s response: %w", operation, err)
	}
	return nil
}

func fullUUID(value string) bool {
	return len(value) == 36 && uuid.Validate(value) == nil
}
