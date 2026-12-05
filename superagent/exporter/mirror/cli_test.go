package mirror

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	workspaceID = "00000000-0000-4000-8000-000000000001"
	projectID   = "00000000-0000-4000-8000-000000000002"
	cardID      = "00000000-0000-4000-8000-000000000003"
	parentID    = "00000000-0000-4000-8000-000000000004"
	commentID   = "00000000-0000-4000-8000-000000000005"
	otherID     = "00000000-0000-4000-8000-000000000006"
	testServer  = "https://multica.example.test"
)

type cliStep struct {
	args   []string
	stdin  string
	output string
	stderr string
	err    error
}

func sequence(t *testing.T, steps ...cliStep) func(context.Context, string, []string, string) ([]byte, []byte, error) {
	t.Helper()
	var commands []cliStep
	for _, step := range steps {
		if slices.Contains(step.args, "issue") {
			commands = append(commands, routeStep())
		}
		commands = append(commands, step)
	}
	steps = commands
	index := 0
	t.Cleanup(func() { require.Equal(t, len(steps), index) })
	return func(_ context.Context, binary string, args []string, stdin string) ([]byte, []byte, error) {
		t.Helper()
		require.Equal(t, "multica", binary)
		require.Less(t, index, len(steps), "unexpected command %v", args)
		step := steps[index]
		index++
		require.Equal(t, step.args, args)
		require.Equal(t, step.stdin, stdin)
		return []byte(step.output), []byte(step.stderr), step.err
	}
}

func routeStep() cliStep {
	return cliStep{
		args:   []string{"--debug", "--profile", "exporter", "config", "show"},
		output: "server_url: " + testServer + "\n",
	}
}

func scoped(args ...string) []string {
	return append([]string{"--debug", "--profile", "exporter", "--workspace-id", workspaceID}, args...)
}

func fixtureCLI() *CLI {
	cli := NewCLI(Config{Profile: "exporter", Workspace: "workspace", Project: "project"})
	cli.target = Target{WorkspaceID: workspaceID, RouteFingerprint: RouteFingerprint(testServer)}
	return cli
}

func workspaceStep() cliStep {
	return cliStep{
		args:   scoped("workspace", "get", workspaceID, "--output", "json"),
		output: fmt.Sprintf(`{"id":%q}`, workspaceID),
	}
}

func projectStep() cliStep {
	return cliStep{
		args:   scoped("project", "get", projectID, "--output", "json"),
		output: fmt.Sprintf(`{"id":%q,"workspace_id":%q}`, projectID, workspaceID),
	}
}

func TestCLICardPrepareCanVerifyNoteCapability(t *testing.T) {
	for _, tc := range []struct {
		name     string
		attested bool
		version  string
		allowed  bool
	}{
		{name: "unverified server"},
		{name: "unknown binary", attested: true, version: "multica 0.9.1 (commit: newer,)"},
		{name: "verified pair", attested: true, version: "multica 0.9.0 (commit: 8cd8a2db9, built: timestamp)", allowed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli := fixtureCLI()
			cli.config.NoteSupportVerified = tc.attested
			steps := []cliStep{
				routeStep(),
				{args: []string{"--debug", "--profile", "exporter", "workspace", "get", "workspace", "--output", "json"}, output: fmt.Sprintf(`{"id":%q}`, workspaceID)},
			}
			if tc.attested {
				steps = append(steps, cliStep{args: []string{"version"}, output: tc.version})
			}
			cli.run = sequence(t, steps...)
			target, err := cli.Prepare(t.Context())
			require.NoError(t, err)
			require.Equal(t, Target{WorkspaceID: workspaceID, RouteFingerprint: RouteFingerprint(testServer)}, target)
			require.Equal(t, tc.allowed, cli.SilentNotesAvailable())
			if !tc.allowed {
				_, err = cli.AddReport(t.Context(), cardID, Report{ID: "report-a"})
				require.ErrorIs(t, err, ErrSilentNotesUnavailable)
			}
		})
	}
}

func TestCLICardCreateSetsProjectButUpdateUsesWorkspace(t *testing.T) {
	cli := fixtureCLI()
	card := Card{Key: "mass/issue/a", Title: "issue", Status: "in_progress", ParentID: parentID}
	card.Description = cardMarker(card.Key) + "\n\nMarkdown \\n\n"
	output := fmt.Sprintf(`{"id":%q,"workspace_id":%q,"project_id":%q,"description":"trimmed by server"}`, cardID, workspaceID, projectID)
	cli.run = sequence(t, cliStep{
		args: scoped("project", "list", "--output", "json"), output: fmt.Sprintf(`[{"id":%q,"title":"Project"}]`, projectID),
	}, projectStep(), cliStep{
		args: scoped("issue", "create", "--title", card.Title, "--description-stdin",
			"--status", card.Status, "--pr-auto-complete", "off", "--allow-duplicate", "--output", "json", "--project", projectID, "--parent", parentID),
		stdin: card.Description, output: output,
	}, cliStep{
		args: scoped("issue", "update", cardID, "--title", card.Title, "--description-stdin",
			"--status", card.Status, "--parent", parentID, "--pr-auto-complete", "off", "--no-start", "--output", "json"),
		stdin: card.Description, output: strings.ReplaceAll(output, projectID, otherID),
	})
	created, err := cli.Create(t.Context(), card)
	require.NoError(t, err)
	require.Equal(t, cardID, created.ID)
	require.Equal(t, projectID, created.ProjectID)
	updated, err := cli.Update(t.Context(), cardID, card)
	require.NoError(t, err)
	require.Equal(t, cardID, updated.ID)
	require.Equal(t, otherID, updated.ProjectID)
}

func TestCLIProjectlessCreateOmitsProjectFlag(t *testing.T) {
	cli := fixtureCLI()
	cli.config.Project = ""
	card := Card{Key: "mass/issue/a", Title: "issue", Status: "todo", Description: cardMarker("mass/issue/a")}
	cli.run = sequence(t, cliStep{
		args: scoped("issue", "create", "--title", card.Title, "--description-stdin", "--status", card.Status,
			"--pr-auto-complete", "off", "--allow-duplicate", "--output", "json"),
		stdin: card.Description, output: fmt.Sprintf(`{"id":%q,"workspace_id":%q,"project_id":null}`, cardID, workspaceID),
	})
	created, err := cli.Create(t.Context(), card)
	require.NoError(t, err)
	require.Equal(t, cardID, created.ID)
	require.Empty(t, created.ProjectID)
}

func TestCLICardGetRejectsOtherWorkspace(t *testing.T) {
	cli := fixtureCLI()
	cli.run = sequence(t, cliStep{
		args:   scoped("issue", "get", cardID, "--output", "json"),
		output: fmt.Sprintf(`{"id":%q,"workspace_id":%q}`, cardID, otherID),
	})
	_, err := cli.Get(t.Context(), cardID)
	require.ErrorIs(t, err, ErrTarget)
	require.NotErrorIs(t, err, ErrCardMissing)
}

func TestCLIWriteNotStartedPreservesCancellation(t *testing.T) {
	cli := fixtureCLI()
	cli.config.Project = ""
	cli.config.Binary = filepath.Join(t.TempDir(), "missing-cli")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cli.run = func(ctx context.Context, binary string, args []string, stdin string) ([]byte, []byte, error) {
		if step := routeStep(); slices.Equal(args, step.args) {
			cancel()
			return []byte(step.output), nil, nil
		}
		return runCLI(ctx, binary, args, stdin, nil)
	}
	card := Card{Key: "mass/issue/a", Title: "issue", Status: "todo", Description: cardMarker("mass/issue/a")}
	_, err := cli.Create(ctx, card)
	require.ErrorIs(t, err, ErrCLINotStarted)
	require.ErrorIs(t, err, context.Canceled)
	require.NotContains(t, err.Error(), cli.config.Binary)
}

func TestCLICardFindChecksExactIdentityAcrossPages(t *testing.T) {
	key := SourceKey("issue", "a")
	const attempt = "create-attempt"
	list := func(offset string) []string {
		return scoped("issue", "list", "--limit", "100", "--sort", "created_at", "--direction", "asc", "--offset", offset, "--output", "json")
	}
	card := func(id, description, legacy string) string {
		return fmt.Sprintf(`{"id":%q,"workspace_id":%q,"project_id":%q,"description":%q,"metadata":{%s}}`, id, workspaceID, projectID, description, legacy)
	}
	unrelated := card(otherID, "quote\n"+cardMarker(key), "")
	byMarker := card(cardID, cardMarker(key)+"\n"+createMarker(attempt)+"\n", "")
	legacy := card(otherID, cardMarker("mass/issue/a"), fmt.Sprintf(`"superagent_export_key":%q`, key))
	for _, tc := range []struct {
		name   string
		second string
		want   error
		absent bool
	}{
		{name: "marker", second: byMarker},
		{name: "marker in another project", second: strings.ReplaceAll(byMarker, projectID, parentID)},
		{name: "marker without a project", second: strings.ReplaceAll(byMarker, fmt.Sprintf("%q", projectID), "null")},
		{name: "marker in another workspace", second: strings.ReplaceAll(byMarker, workspaceID, otherID), want: ErrTarget},
		{name: "old marker and legacy metadata", second: legacy, absent: true},
		{name: "new marker beside old card", second: byMarker + "," + legacy},
		{name: "same source ID different attempt", second: card(otherID, cardMarker(key)+"\n"+createMarker("other"), ""), absent: true},
		{name: "same source ID without attempt", second: card(otherID, cardMarker(key), ""), absent: true},
		{name: "multiple distinct cards", second: byMarker + "," + card(parentID, cardMarker(key)+"\n"+createMarker(attempt), ""), want: ErrAmbiguous},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli := fixtureCLI()
			cli.run = sequence(t,
				cliStep{args: list("0"), output: `{"issues":[` + unrelated + `],"has_more":true}`},
				cliStep{args: list("1"), output: `{"issues":[` + tc.second + `],"has_more":false}`},
			)
			result, err := cli.Find(t.Context(), key, attempt)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
				return
			}
			require.NoError(t, err)
			if tc.absent {
				require.Nil(t, result)
				return
			}
			require.Equal(t, cardID, result.ID)
		})
	}
}

func TestCLICardMissingRequiresSpecific404AndAvailableWorkspace(t *testing.T) {
	specific := "[debug] http: GET /api/issues/" + cardID + ` status=404 body={"error":"issue not found"}`
	get := scoped("issue", "get", cardID, "--output", "json")
	for _, tc := range []struct {
		name   string
		stderr string
		extra  []cliStep
		want   error
	}{
		{name: "removed", stderr: specific, extra: []cliStep{workspaceStep()}, want: ErrCardMissing},
		{name: "workspace failure", stderr: specific, extra: []cliStep{{args: workspaceStep().args, err: errors.New("exit 4")}}, want: ErrTarget},
		{name: "wrong issue", stderr: strings.ReplaceAll(specific, cardID, otherID), want: ErrCommand},
		{name: "workspace absent", stderr: strings.ReplaceAll(specific, "issue not found", "workspace not found"), want: ErrCommand},
		{name: "permission denied", stderr: strings.ReplaceAll(specific, "404", "403"), want: ErrCommand},
		{name: "phrase only", stderr: "issue not found and sensitive payload", want: ErrCommand},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli := fixtureCLI()
			steps := append([]cliStep{{args: get, stderr: tc.stderr, err: errors.New("exit 4")}}, tc.extra...)
			cli.run = sequence(t, steps...)
			_, err := cli.Get(t.Context(), cardID)
			require.ErrorIs(t, err, tc.want)
			require.NotContains(t, err.Error(), "sensitive payload")
		})
	}
	card := Card{Key: "mass/topic/a", Title: "topic", Description: cardMarker("mass/topic/a"), Status: "todo"}
	cli := fixtureCLI()
	cli.run = sequence(t, cliStep{
		args: scoped("issue", "update", cardID, "--title", card.Title, "--description-stdin", "--status", card.Status,
			"--parent", "", "--pr-auto-complete", "off", "--no-start", "--output", "json"),
		stdin: card.Description, stderr: strings.ReplaceAll(specific, "GET", "PATCH"), err: errors.New("exit 4"),
	}, cliStep{args: get, stderr: specific, err: errors.New("exit 4")}, workspaceStep())
	_, err := cli.Update(t.Context(), cardID, card)
	require.ErrorIs(t, err, ErrCardMissing)
}

func TestCLIReportAddUsesTopLevelNoteAndTrustsReceipt(t *testing.T) {
	cli := fixtureCLI()
	cli.silentNote = true
	report := Report{ID: "report-one", Summary: "literal \\n and [@agent](mention://agent/agent-id)"}
	args := scoped("issue", "comment", "add", cardID, "--content-stdin", "--output", "json")
	cli.run = sequence(t,
		cliStep{args: args, stdin: renderReport(report), output: fmt.Sprintf(`{"id":%q,"issue_id":%q,"parent_id":null}`, commentID, cardID)},
		cliStep{args: args, stdin: renderReport(report), output: fmt.Sprintf(`{"id":%q,"issue_id":%q,"parent_id":%q}`, commentID, cardID, otherID)},
		cliStep{args: args, stdin: renderReport(report), stderr: "sensitive payload", err: context.DeadlineExceeded},
	)
	result, err := cli.AddReport(t.Context(), cardID, report)
	require.NoError(t, err)
	require.Equal(t, commentID, result)
	_, err = cli.AddReport(t.Context(), cardID, report)
	require.ErrorIs(t, err, ErrReceipt)
	_, err = cli.AddReport(t.Context(), cardID, report)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotContains(t, err.Error(), "sensitive")
}

func TestCLIReportFindPagesExactRootNotes(t *testing.T) {
	const reportID = "report-one"
	const before = "2026-12-01T01:02:03.123456Z"
	list := scoped("issue", "comment", "list", cardID, "--recent", notePageSize, "--summary", "--output", "json")
	next := append(slices.Clone(list), "--before", before, "--before-id", otherID)
	cursor := "Next thread cursor: --before " + before + " --before-id " + otherID + "\n"
	encode := func(id, parent, body string) string {
		return fmt.Sprintf(`{"id":%q,"issue_id":%q,"parent_id":%q,"content":%q,"content_truncated":true}`, id, cardID, parent, body)
	}
	post := renderReport(Report{ID: reportID})
	reply := encode(otherID, cardID, post)
	quoted := encode(otherID, "", "manual quote\n"+post)
	near := encode(otherID, "", renderReport(Report{ID: reportID + "more"}))
	match := encode(commentID, "", post)
	first := "[" + strings.Join([]string{reply, quoted, near}, ",") + "]"
	for _, tc := range []struct {
		name       string
		first      string
		second     string
		nextCursor string
		want       string
		wantErr    error
	}{
		{name: "later page", first: first, second: "[" + match + "]", want: commentID},
		{name: "no reliable match", first: first, second: "[]"},
		{name: "ambiguous", first: "[" + match + "]", second: "[" + encode(otherID, "", post) + "]", wantErr: ErrAmbiguous},
		{name: "looping cursor", first: first, second: first, nextCursor: cursor, wantErr: ErrReceipt},
		{name: "malformed cursor", first: first, second: "[" + match + "]", nextCursor: "Next thread cursor: --before " + before, wantErr: ErrReceipt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli := fixtureCLI()
			cli.run = sequence(t,
				cliStep{args: list, output: tc.first, stderr: cursor},
				cliStep{args: next, output: tc.second, stderr: tc.nextCursor},
			)
			got, err := cli.FindReport(t.Context(), cardID, reportID)
			require.ErrorIs(t, err, tc.wantErr)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestCLIDefaultProfileAndAuthFailure(t *testing.T) {
	cli := NewCLI(Config{Workspace: workspaceID, Project: projectID})
	cli.run = sequence(t,
		cliStep{args: []string{"--debug", "config", "show"}, output: "server_url: " + testServer},
		cliStep{
			args:   []string{"--debug", "workspace", "get", workspaceID, "--output", "json"},
			stderr: "Not authenticated. Synthetic sensitive value.",
			err:    errors.New("exit 1"),
		},
	)
	_, err := cli.Prepare(t.Context())
	require.ErrorIs(t, err, ErrTarget)
	require.ErrorContains(t, err, "multica auth status")
	require.NotContains(t, err.Error(), "Synthetic sensitive value")
}

func TestCLIRefusesWriteAfterRouteChange(t *testing.T) {
	cli := fixtureCLI()
	cli.silentNote = true
	step := routeStep()
	step.output = "server_url: https://different.example.test"
	cli.run = sequence(t, step)
	_, err := cli.AddReport(t.Context(), cardID, Report{ID: "report-one"})
	require.ErrorIs(t, err, ErrCLIRoute)
}
