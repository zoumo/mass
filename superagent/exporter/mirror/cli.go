package mirror

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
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
	ErrCLIRoute               = errors.New("server unavailable or changed in the Multica CLI. Check the selected profile with multica config show and restart")
	ErrCLINotStarted          = errors.New("could not start the Multica CLI process")
	ErrCreateProject          = errors.New("could not confirm the initial project before creating the card")
	ErrCommand                = errors.New("command failed")
	ErrReceipt                = errors.New("invalid Multica receipt")
	ErrSilentNotesUnavailable = errors.New("silent notes are unverified")
)

type Config struct {
	Binary    string `json:"binary,omitempty"`
	Profile   string `json:"profile,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Project   string `json:"project,omitempty"`

	// NoteSupportVerified attests that the CLI profile's server implements /note before
	// mention and assignee dispatch. A CLI version alone cannot attest a server.
	NoteSupportVerified bool `json:"noteSupportVerified,omitempty"`
}

type Target struct {
	WorkspaceID      string `json:"workspaceId"`
	RouteFingerprint string `json:"-"`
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
	return NewCLIWithEnvironment(config, nil)
}

// NewCLIWithEnvironment limits what the CLI inherits in a supervised stack.
// A nil environment inherits the process environment.
func NewCLIWithEnvironment(config Config, environment []string) *CLI {
	if config.Binary == "" {
		config.Binary = "multica"
	}
	return &CLI{
		config: config,
		run: func(ctx context.Context, binary string, args []string, stdin string) ([]byte, []byte, error) {
			return runCLI(ctx, binary, args, stdin, environment)
		},
	}
}

func runCLI(ctx context.Context, binary string, args []string, stdin string, environment []string) ([]byte, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, binary, args...)
	command.WaitDelay = time.Second
	command.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	// Export writes are standalone operations, even when the exporter was started
	// inside an agent runtime. Use the CLI account on disk without inherited
	// routing overrides, request identity or task context.
	command.Env = environment
	inherited := command.Environ()
	command.Env = make([]string, 0, len(inherited))
	for _, entry := range inherited {
		name, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(name, "MULTICA_") {
			command.Env = append(command.Env, entry)
		}
	}
	stdout, err := command.Output()
	if err != nil && command.Process == nil {
		// Output can fail after launching the process. Only a missing process
		// proves that the CLI could not have sent the request.
		return nil, nil, errors.Join(ErrCLINotStarted, ctx.Err())
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return stdout, stderr.Bytes(), err
}

// RouteFingerprint compares CLI routing without storing the server URL.
func RouteFingerprint(raw string) string {
	raw = strings.TrimRight(raw, "/")
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(raw)))
}

func (m *CLI) flags() []string {
	flags := []string{"--debug"}
	if m.config.Profile != "" {
		flags = append(flags, "--profile", m.config.Profile)
	}
	return flags
}

func (m *CLI) readRoute(ctx context.Context) (string, error) {
	out, _, err := m.run(ctx, m.config.Binary, append(m.flags(), "config", "show"), "")
	if err != nil {
		return "", ErrCLIRoute
	}
	var fingerprint string
	for line := range strings.SplitSeq(string(out), "\n") {
		if raw, ok := strings.CutPrefix(line, "server_url:"); ok {
			if fingerprint != "" {
				return "", ErrCLIRoute
			}
			fingerprint = RouteFingerprint(strings.TrimSpace(raw))
			if fingerprint == "" {
				return "", ErrCLIRoute
			}
		}
	}
	if fingerprint == "" {
		return "", ErrCLIRoute
	}
	return fingerprint, nil
}

func (m *CLI) Prepare(ctx context.Context) (Target, error) {
	m.target = Target{}
	m.silentNote = false
	route, err := m.readRoute(ctx)
	if err != nil {
		return Target{}, err
	}
	workspaceID, err := m.readWorkspace(ctx, m.config.Workspace)
	if err != nil {
		return Target{}, fmt.Errorf("%w: cannot read Multica workspace; verify multica auth status for the selected profile, sign in if needed, and check multica.workspace: %w", ErrTarget, err)
	}
	m.target = Target{WorkspaceID: workspaceID, RouteFingerprint: route}
	if m.config.NoteSupportVerified {
		raw, _, versionErr := m.run(ctx, m.config.Binary, []string{"version"}, "")
		// This client build has the verified --content-stdin path. A different
		// build requires checking that it still preserves the first token.
		m.silentNote = versionErr == nil && strings.HasPrefix(string(raw), "multica 0.9.0 (commit: 8cd8a2db9,")
	}
	return m.target, nil
}

func (m *CLI) readWorkspace(ctx context.Context, ref string) (string, error) {
	var workspace struct {
		ID string `json:"id"`
	}
	if _, err := m.request(ctx, &workspace, "", "workspace", "get", ref, "--output", "json"); err != nil {
		return "", err
	}
	if !fullUUID(workspace.ID) || (fullUUID(ref) && !strings.EqualFold(workspace.ID, ref)) {
		return "", ErrTarget
	}
	return workspace.ID, nil
}

func (m *CLI) resolveProject(ctx context.Context, ref string) (string, error) {
	if fullUUID(ref) {
		return ref, nil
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
		if strings.EqualFold(project.Title, ref) {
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

func (m *CLI) confirmProject(ctx context.Context, id string) error {
	var project struct {
		ID          string `json:"id"`
		WorkspaceID string `json:"workspace_id"`
	}
	if _, err := m.request(ctx, &project, "", "project", "get", id, "--output", "json"); err != nil {
		return err
	}
	if !strings.EqualFold(project.ID, id) || project.WorkspaceID != m.target.WorkspaceID {
		return ErrTarget
	}
	return nil
}

// Find scans the prepared workspace for the source and this create attempt.
// A nil result leaves the intent unresolved.
func (m *CLI) Find(ctx context.Context, key, attempt string) (*RemoteCard, error) {
	if m.target.WorkspaceID == "" || key == "" || attempt == "" {
		return nil, ErrTarget
	}
	var match *RemoteCard
	for offset := 0; ; {
		var page struct {
			Issues  []RemoteCard `json:"issues"`
			HasMore *bool        `json:"has_more"`
		}
		if _, err := m.request(ctx, &page, "", "issue", "list", "--limit", "100",
			"--sort", "created_at", "--direction", "asc", "--offset", strconv.Itoa(offset), "--output", "json"); err != nil {
			return nil, err
		}
		if page.HasMore == nil || (*page.HasMore && len(page.Issues) == 0) {
			return nil, ErrReceipt
		}
		for i := range page.Issues {
			card := &page.Issues[i]
			if !hasCreateMarker(card.Description, key, attempt) {
				continue
			}
			if !m.inTarget(card) {
				return nil, ErrTarget
			}
			if match != nil && match.ID != card.ID {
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

// Get confirms scope. Only a resource-specific absence in an available workspace
// yields ErrCardMissing.
func (m *CLI) Get(ctx context.Context, id string) (*RemoteCard, error) {
	if m.target.WorkspaceID == "" || !fullUUID(id) {
		return nil, ErrTarget
	}
	var card RemoteCard
	stderr, err := m.request(ctx, &card, "", "issue", "get", id, "--output", "json")
	if err != nil {
		if errors.Is(err, ErrCommand) && missingIssue(stderr, id) {
			if _, workspaceErr := m.readWorkspace(ctx, m.target.WorkspaceID); workspaceErr != nil {
				return nil, fmt.Errorf("%w: verify workspace access: %w", ErrTarget, workspaceErr)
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
		"issue", "create", "--title", card.Title, "--description-stdin",
		"--status", card.Status, "--pr-auto-complete", "off", "--allow-duplicate", "--output", "json",
	}
	if ref := strings.TrimSpace(m.config.Project); ref != "" {
		projectID, err := m.resolveProject(ctx, ref)
		if err == nil {
			err = m.confirmProject(ctx, projectID)
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrCreateProject, err)
		}
		args = append(args, "--project", projectID)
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
	if m.target.WorkspaceID == "" || (card.ParentID != "" && !fullUUID(card.ParentID)) {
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
	return fullUUID(card.ID) && card.WorkspaceID == m.target.WorkspaceID
}

func (m *CLI) request(ctx context.Context, out any, stdin string, args ...string) ([]byte, error) {
	// An operator can change CLI routing between separate subprocesses.
	// Never update a card, recover an intent, or post a note after a detected change.
	if args[0] == "issue" {
		route, err := m.readRoute(ctx)
		if err != nil || route != m.target.RouteFingerprint {
			return nil, ErrCLIRoute
		}
	}
	flags := m.flags()
	if m.target.WorkspaceID != "" {
		flags = append(flags, "--workspace-id", m.target.WorkspaceID)
	}
	raw, stderr, err := m.run(ctx, m.config.Binary, append(flags, args...), stdin)
	operation := strings.Join(args[:2], " ")
	if err != nil {
		// CLI diagnostics can quote the payload and credentials. Keep them out of
		// errors while preserving cancellation and deadline information.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrCLINotStarted) {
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
