package mirror

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

var (
	ErrCardMissing            = errors.New("card does not exist")
	ErrAmbiguous              = errors.New("multiple Multica objects have the same source identity")
	ErrTarget                 = errors.New("target could not be confirmed")
	ErrCommand                = errors.New("command failed")
	ErrReceipt                = errors.New("invalid Multica receipt")
	ErrSilentNotesUnavailable = errors.New("silent notes are unverified")
)

type Config struct {
	Binary    string `json:"binary,omitempty"`
	Profile   string `json:"profile,omitempty"`
	ServerURL string `json:"serverUrl,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Project   string `json:"project,omitempty"`

	// NoteSupportVerified attests that this ServerURL implements /note before
	// mention and assignee dispatch. A CLI version alone cannot attest a server.
	NoteSupportVerified bool `json:"noteSupportVerified,omitempty"`
}

type Target struct {
	WorkspaceID string `json:"workspaceId"`
	ProjectID   string `json:"projectId"`
}

type RemoteCard struct {
	ID          string         `json:"id"`
	WorkspaceID string         `json:"workspace_id"`
	ProjectID   string         `json:"project_id"`
	ParentID    string         `json:"parent_issue_id"`
	Description string         `json:"description"`
	Metadata    map[string]any `json:"metadata"`
}

type CLI struct {
	config     Config
	run        func(context.Context, string, []string, string) ([]byte, []byte, error)
	target     Target
	silentNote bool
}

func NewCLI(config Config) *CLI {
	if config.Binary == "" {
		config.Binary = "multica"
	}
	return &CLI{config: config, run: runCLI}
}

func runCLI(ctx context.Context, binary string, args []string, stdin string) ([]byte, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, binary, args...)
	command.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	// Export writes are standalone operations, even when the exporter was started
	// inside an agent runtime. Clear its request identity and task context.
	inherited := command.Environ()
	command.Env = make([]string, 0, len(inherited))
	for _, entry := range inherited {
		name, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(name, "MULTICA_") {
			command.Env = append(command.Env, entry)
		}
	}
	stdout, err := command.Output()
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return stdout, stderr.Bytes(), err
}

func (m *CLI) Prepare(ctx context.Context) (Target, error) {
	m.target = Target{}
	m.silentNote = false
	var workspace struct {
		ID string `json:"id"`
	}
	if _, err := m.request(ctx, &workspace, "", "workspace", "get", m.config.Workspace, "--output", "json"); err != nil {
		return Target{}, fmt.Errorf("%w: resolve workspace: %w", ErrTarget, err)
	}
	if !fullUUID(workspace.ID) {
		return Target{}, ErrTarget
	}
	m.target.WorkspaceID = workspace.ID

	projectID, err := m.resolveProject(ctx)
	if err != nil {
		m.target = Target{}
		return Target{}, err
	}
	m.target.ProjectID = projectID
	if err := m.confirmProject(ctx); err != nil {
		m.target = Target{}
		return Target{}, err
	}
	if m.config.NoteSupportVerified && m.config.ServerURL != "" {
		raw, _, versionErr := m.run(ctx, m.config.Binary, []string{"version"}, "")
		// This client build has the verified --content-stdin path. A different
		// build requires checking that it still preserves the first token.
		m.silentNote = versionErr == nil && strings.HasPrefix(string(raw), "multica 0.9.0 (commit: 8cd8a2db9,")
	}
	return m.target, nil
}

func (m *CLI) resolveProject(ctx context.Context) (string, error) {
	if fullUUID(m.config.Project) {
		return m.config.Project, nil
	}
	var projects []struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	if _, err := m.request(ctx, &projects, "", "project", "list", "--output", "json"); err != nil {
		return "", fmt.Errorf("%w: resolve project: %w", ErrTarget, err)
	}
	var projectID string
	for _, project := range projects {
		if strings.EqualFold(project.Title, m.config.Project) {
			if projectID != "" {
				return "", ErrAmbiguous
			}
			projectID = project.ID
		}
	}
	if !fullUUID(projectID) {
		return "", ErrTarget
	}
	return projectID, nil
}

func (m *CLI) confirmProject(ctx context.Context) error {
	var project struct {
		ID          string `json:"id"`
		WorkspaceID string `json:"workspace_id"`
	}
	if _, err := m.request(ctx, &project, "", "project", "get", m.target.ProjectID, "--output", "json"); err != nil {
		return fmt.Errorf("%w: read project: %w", ErrTarget, err)
	}
	if project.ID != m.target.ProjectID || project.WorkspaceID != m.target.WorkspaceID {
		return ErrTarget
	}
	return nil
}

// Find scans the prepared project for an exact legacy metadata key or first-line
// marker. A nil result leaves any unresolved create intent for the caller to keep.
func (m *CLI) Find(ctx context.Context, key string) (*RemoteCard, error) {
	if m.target.ProjectID == "" || key == "" {
		return nil, ErrTarget
	}
	var match *RemoteCard
	for offset := 0; ; {
		var page struct {
			Issues  []RemoteCard `json:"issues"`
			HasMore *bool        `json:"has_more"`
		}
		if _, err := m.request(ctx, &page, "", "issue", "list", "--project", m.target.ProjectID, "--limit", "100",
			"--sort", "created_at", "--direction", "asc", "--offset", strconv.Itoa(offset), "--output", "json"); err != nil {
			return nil, err
		}
		if page.HasMore == nil || (*page.HasMore && len(page.Issues) == 0) {
			return nil, ErrReceipt
		}
		for i := range page.Issues {
			card := &page.Issues[i]
			line, _, _ := strings.Cut(card.Description, "\n")
			legacy, hasLegacy := card.Metadata["superagent_export_key"]
			exactMarker := line == cardMarker(key)
			if !exactMarker && legacy != key {
				continue
			}
			if !m.inTarget(card) {
				return nil, ErrTarget
			}
			conflictingMarker := strings.HasPrefix(line, "<!-- superagent-export:") && !exactMarker
			if (hasLegacy && legacy != key) || conflictingMarker || (match != nil && match.ID != card.ID) {
				return nil, ErrAmbiguous
			}
			match = card
		}
		if !*page.HasMore {
			return match, nil
		}
		offset += len(page.Issues)
	}
}

// Get confirms scope. Only a resource-specific absence in an available target
// yields ErrCardMissing.
func (m *CLI) Get(ctx context.Context, id string) (*RemoteCard, error) {
	if m.target.ProjectID == "" || !fullUUID(id) {
		return nil, ErrTarget
	}
	var card RemoteCard
	stderr, err := m.request(ctx, &card, "", "issue", "get", id, "--output", "json")
	if err != nil {
		if errors.Is(err, ErrCommand) && missingIssue(stderr, id) {
			if targetErr := m.confirmProject(ctx); targetErr != nil {
				return nil, targetErr
			}
			return nil, ErrCardMissing
		}
		return nil, err
	}
	return m.cardReceipt(card, id)
}

func (m *CLI) Create(ctx context.Context, card Card) (*RemoteCard, error) {
	if err := m.validateCard(card); err != nil {
		return nil, err
	}
	args := []string{
		"issue", "create", "--project", m.target.ProjectID, "--title", card.Title, "--description-stdin",
		"--status", card.Status, "--pr-auto-complete", "off", "--allow-duplicate", "--output", "json",
	}
	if card.ParentID != "" {
		args = append(args, "--parent", card.ParentID)
	}
	var created RemoteCard
	if _, err := m.request(ctx, &created, card.Description, args...); err != nil {
		return nil, err
	}
	return m.cardReceipt(created, "")
}

func (m *CLI) Update(ctx context.Context, id string, card Card) (*RemoteCard, error) {
	if !fullUUID(id) {
		return nil, ErrTarget
	}
	if err := m.validateCard(card); err != nil {
		return nil, err
	}
	var updated RemoteCard
	stderr, err := m.request(ctx, &updated, card.Description, "issue", "update", id, "--title", card.Title,
		"--description-stdin", "--status", card.Status, "--parent", card.ParentID,
		"--pr-auto-complete", "off", "--no-start", "--output", "json")
	if err != nil {
		if errors.Is(err, ErrCommand) && missingIssue(stderr, id) {
			if _, readErr := m.Get(ctx, id); readErr != nil {
				return nil, readErr
			}
		}
		return nil, err
	}
	return m.cardReceipt(updated, id)
}

func (m *CLI) validateCard(card Card) error {
	if m.target.ProjectID == "" || (card.ParentID != "" && !fullUUID(card.ParentID)) {
		return ErrTarget
	}
	line, _, _ := strings.Cut(card.Description, "\n")
	if card.Key == "" || line != cardMarker(card.Key) || card.Title == "" || card.Status == "" {
		return ErrReceipt
	}
	return nil
}

func (m *CLI) cardReceipt(card RemoteCard, id string) (*RemoteCard, error) {
	if !fullUUID(card.ID) || (id != "" && card.ID != id) {
		return nil, ErrReceipt
	}
	if !m.inTarget(&card) {
		return nil, ErrTarget
	}
	return &card, nil
}

func (m *CLI) inTarget(card *RemoteCard) bool {
	return fullUUID(card.ID) && card.WorkspaceID == m.target.WorkspaceID && card.ProjectID == m.target.ProjectID
}

func (m *CLI) request(ctx context.Context, out any, stdin string, args ...string) ([]byte, error) {
	flags := []string{"--debug", "--profile", m.config.Profile}
	if m.config.ServerURL != "" {
		flags = append(flags, "--server-url", m.config.ServerURL)
	}
	if m.target.WorkspaceID != "" {
		flags = append(flags, "--workspace-id", m.target.WorkspaceID)
	}
	raw, stderr, err := m.run(ctx, m.config.Binary, append(flags, args...), stdin)
	operation := strings.Join(args[:2], " ")
	if err != nil {
		// CLI diagnostics can quote the payload and credentials. Keep them out of
		// errors while preserving cancellation and deadline information.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("%s: %w", operation, err)
		}
		return stderr, fmt.Errorf("%s: %w", operation, ErrCommand)
	}
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, out) != nil {
		return nil, fmt.Errorf("%s: %w", operation, ErrReceipt)
	}
	return stderr, nil
}

func missingIssue(stderr []byte, id string) bool {
	for line := range strings.SplitSeq(string(stderr), "\n") {
		for _, method := range []string{"GET", "PATCH", "PUT"} {
			prefix := "[debug] http: " + method + " /api/issues/" + id + " status=404 body="
			encoded, ok := strings.CutPrefix(strings.TrimSpace(line), prefix)
			if !ok {
				continue
			}
			var body struct {
				Error string `json:"error"`
			}
			if json.Unmarshal([]byte(encoded), &body) == nil && body.Error == "issue not found" {
				return true
			}
		}
	}
	return false
}

func fullUUID(value string) bool {
	return len(value) == 36 && uuid.Validate(value) == nil
}
