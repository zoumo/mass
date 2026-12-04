package exporter

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	testWorkspaceID = "2bb857f0-d9fe-4a0b-8c46-b8dd43f1819b"
	testProjectID   = "ec5264e1-192b-43aa-ace5-638c66d9425f"
	testIssueID     = "0f903cf5-964f-4065-b45d-bad5b8b6072a"
)

type cliCall struct {
	args  []string
	stdin string
	reply any
}

type cliFixture struct {
	test  *testing.T
	calls []cliCall
}

func (f *cliFixture) Run(_ context.Context, binary string, args []string, stdin string) ([]byte, error) {
	f.test.Helper()
	require.Equal(f.test, "fixture-multica", binary)
	require.NotEmpty(f.test, f.calls, "unexpected CLI call")
	call := f.calls[0]
	f.calls = f.calls[1:]
	require.Equal(f.test, call.args, args)
	require.Equal(f.test, call.stdin, stdin)
	return json.Marshal(call.reply)
}

func TestMulticaCLIResolvesTargetAndConstructsSafeWrites(t *testing.T) {
	config := DefaultConfig().Multica
	require.Equal(t, "zoumo-zj", config.Workspace)
	require.Equal(t, "mass", config.Project)
	config.Binary, config.Profile = "fixture-multica", "test-profile"
	prefix := []string{"--profile", "test-profile", "--server-url", "https://antmultica.alipay.com"}
	scoped := func(args ...string) []string {
		result := append([]string{}, prefix...)
		return append(append(result, "--workspace-id", testWorkspaceID), args...)
	}
	sourceKey := "mass/topic/mass-t1"
	description := descriptionMarker(sourceKey) + "\n\nTopic facts"
	issue := MirrorIssue{
		ID: testIssueID, WorkspaceID: testWorkspaceID, ProjectID: testProjectID,
		Title: "First", Description: description, Status: "in_progress",
		Metadata: map[string]any{sourceKeyMetadata: sourceKey},
	}
	fixture := &cliFixture{
		test: t,
		calls: []cliCall{
			{
				args:  append(prefix, "workspace", "get", "zoumo-zj", "--output", "json"),
				reply: map[string]any{"id": testWorkspaceID},
			},
			{
				args: scoped("project", "list", "--output", "json"),
				reply: []map[string]string{
					{"id": "4548b0e9-c0b0-4288-b34d-e4e4aefb1189", "title": "unrelated"},
					{"id": testProjectID, "title": "mass"},
				},
			},
			{
				args: scoped("issue", "create", "--project", testProjectID, "--title", "First",
					"--description-stdin", "--pr-auto-complete", "off", "--allow-duplicate", "--output", "json", "--status", "in_progress"),
				stdin: description,
				reply: MirrorIssue{ID: testIssueID},
			},
			{
				args:  scoped("issue", "metadata", "set", testIssueID, "--key", sourceKeyMetadata, "--value", sourceKey, "--type", "string", "--output", "json"),
				reply: map[string]any{sourceKeyMetadata: sourceKey},
			},
			{
				args:  scoped("issue", "get", testIssueID, "--output", "json"),
				reply: issue,
			},
			{
				args: scoped("issue", "update", testIssueID, "--title", "Second", "--description-stdin",
					"--parent", "", "--no-start", "--pr-auto-complete", "off", "--output", "json", "--status", "done"),
				stdin: description,
				reply: MirrorIssue{ID: testIssueID},
			},
		},
	}
	cli := NewMulticaCLI(config)
	cli.runner = fixture
	target, err := cli.Prepare(t.Context())
	require.NoError(t, err)
	require.Equal(t, MirrorTarget{WorkspaceID: testWorkspaceID, ProjectID: testProjectID}, target)
	created, err := cli.Create(t.Context(), CreateIssue{
		Title: "First", Description: description, Status: "in_progress",
	})
	require.NoError(t, err)
	require.Equal(t, testIssueID, created.ID)
	require.NoError(t, cli.SetMetadata(t.Context(), created.ID, sourceKeyMetadata, sourceKey))
	confirmed, err := cli.Get(t.Context(), created.ID)
	require.NoError(t, err)
	require.Equal(t, issue, *confirmed)
	_, err = cli.Update(t.Context(), created.ID, UpdateIssue{
		Title: "Second", Description: description, Status: "done",
	})
	require.NoError(t, err)
	require.Empty(t, fixture.calls)
}

func TestMulticaCLIFindChecksExactMarkerAndTarget(t *testing.T) {
	key := "mass/topic/mass-t1"
	marked := MirrorIssue{
		ID: testIssueID, WorkspaceID: testWorkspaceID, ProjectID: testProjectID,
		Description: descriptionMarker(key) + "\n\nTopic facts",
	}
	quoted := marked
	quoted.ID = "9c878866-35c4-4f34-8c3c-a8341790da72"
	quoted.Description = "Copied text from another card\n" + marked.Description
	outside := marked
	outside.ProjectID = "4548b0e9-c0b0-4288-b34d-e4e4aefb1189"
	outside.Metadata = map[string]any{sourceKeyMetadata: key}
	recorded := marked
	recorded.ID = "c8dd92a0-f36b-4e8e-9629-0aad25bd97a2"
	recorded.Metadata = map[string]any{sourceKeyMetadata: key}

	for _, test := range []struct {
		name     string
		metadata []MirrorIssue
		search   []MirrorIssue
		wantID   string
		wantErr  string
	}{
		{name: "exact marker", search: []MirrorIssue{quoted, marked}, wantID: testIssueID},
		{name: "metadata and marker agree", metadata: []MirrorIssue{recorded}, search: []MirrorIssue{recorded}, wantID: recorded.ID},
		{
			name: "pending creation with two candidates", metadata: []MirrorIssue{recorded}, search: []MirrorIssue{marked},
			wantErr: "multiple Multica issues match",
		},
		{name: "metadata on wrong project", metadata: []MirrorIssue{outside}, wantErr: "outside the prepared target"},
		{name: "marker on wrong project", search: []MirrorIssue{outside}, wantErr: "outside the prepared target"},
	} {
		t.Run(test.name, func(t *testing.T) {
			scope := []string{"--profile", "", "--workspace-id", testWorkspaceID}
			fixture := &cliFixture{test: t, calls: []cliCall{{
				args: append(append([]string{}, scope...), "issue", "list", "--metadata", sourceKeyMetadata+"="+key,
					"--project", testProjectID, "--limit", "2", "--output", "json"),
				reply: map[string]any{"issues": test.metadata, "has_more": false},
			}}}
			if test.search != nil {
				fixture.calls = append(fixture.calls, cliCall{
					args: append(append([]string{}, scope...), "issue", "search", key, "--include-closed",
						"--project", testProjectID, "--limit", "20", "--output", "json"),
					reply: map[string]any{"issues": test.search},
				})
			}
			cli := NewMulticaCLI(MulticaConfig{Binary: "fixture-multica"})
			cli.target = MirrorTarget{WorkspaceID: testWorkspaceID, ProjectID: testProjectID}
			cli.runner = fixture
			found, err := cli.Find(t.Context(), key, true)
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
			} else {
				require.NoError(t, err)
				require.NotNil(t, found)
				require.Equal(t, test.wantID, found.ID)
			}
			require.Empty(t, fixture.calls)
		})
	}
}
