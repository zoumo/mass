package exporter

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/zoumo/mass/superagent/exporter/pkg/mirror"
)

const (
	testServerURL      = "https://multica.example.test"
	fixtureCLIEnv      = "MASS_EXPORTER_TEST_MULTICA_STATE"
	testWorkspaceID    = "00000000-0000-4000-8000-000000000001"
	testOtherWorkspace = "00000000-0000-4000-8000-000000000007"
	testProjectID      = "00000000-0000-4000-8000-000000000002"
	testOtherProject   = "00000000-0000-4000-8000-000000000003"
	testLegacyCard     = "00000000-0000-4000-8000-000000000004"
	testSameSourceCard = "00000000-0000-4000-8000-000000000006"
	testBlockedCard    = "00000000-0000-4000-8000-000000000005"
)

type fixtureCard struct {
	mirror.RemoteCard
	Title    string           `json:"title"`
	Status   string           `json:"status"`
	Assignee string           `json:"assignee"`
	Labels   []string         `json:"labels"`
	Notes    []fixtureComment `json:"notes"`
}

type fixtureComment struct {
	ID      string `json:"id"`
	IssueID string `json:"issue_id"`
	Content string `json:"content"`
}

type fixtureMultica struct {
	Cards        map[string]*fixtureCard
	Calls        [][]string
	Denied       string
	Invisible    string
	HideFromList string
	LoseCreate   string
	LoseComment  bool
	DenyComment  bool
	Next         int
	Server       string
	NotLoggedIn  bool
}

func runMulticaFixture(path string, args []string) error {
	if slices.Equal(args, []string{"version"}) {
		_, err := fmt.Println("multica 0.9.0 (commit: 8cd8a2db9, built: fixture)")
		return err
	}
	state, err := loadMulticaFixture(path)
	if err != nil {
		return err
	}
	if slices.Contains(args, "--server-url") || slices.Contains(args, "--profile") ||
		os.Getenv("MULTICA_SERVER_URL") != "" || os.Getenv("MULTICA_TASK_ID") != "" {
		return errors.New("fixture CLI default routing was overridden")
	}
	service := args[1:]
	if slices.Equal(service, []string{"config", "show"}) {
		if err := pauseFixtureCLI(path, "preflight"); err != nil {
			return err
		}
		server := state.Server
		if server == "" {
			server = testServerURL
		}
		_, err := fmt.Println("server_url: " + server)
		return err
	}
	if service[0] != "workspace" || fixtureFlag(args, "--workspace-id") != "" {
		if fixtureFlag(args, "--workspace-id") != testWorkspaceID {
			return errors.New("fixture target is not scoped")
		}
		service = service[2:]
	}
	state.Calls = append(state.Calls, service)
	body, err := io.ReadAll(os.Stdin)
	if err != nil {
		return err
	}
	out, requestErr := state.request(service, string(body))
	if err := saveMulticaFixture(path, state); err != nil {
		return err
	}
	if requestErr != nil {
		return requestErr
	}
	if service[0] == "issue" && (service[1] == "create" || (service[1] == "comment" && service[2] == "add")) {
		if err := pauseFixtureCLI(path, "receipt"); err != nil {
			return err
		}
	}
	return json.NewEncoder(os.Stdout).Encode(out)
}

func loadMulticaFixture(path string) (fixtureMultica, error) {
	var state fixtureMultica
	raw, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(raw, &state)
	}
	return state, err
}

func saveMulticaFixture(path string, state fixtureMultica) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o600)
}

func (f *fixtureMultica) request(args []string, body string) (any, error) {
	switch args[0] + " " + args[1] {
	case "workspace get":
		if f.NotLoggedIn {
			return nil, errors.New("not authenticated")
		}
		return map[string]string{"id": testWorkspaceID}, nil
	case "project list":
		return []map[string]string{
			{"id": testProjectID, "title": "Sample Project"},
			{"id": testOtherProject, "title": "Other Project"},
		}, nil
	case "project get":
		if args[2] != testProjectID && args[2] != testOtherProject {
			return nil, errors.New("project not found")
		}
		return map[string]string{"id": args[2], "workspace_id": testWorkspaceID}, nil
	case "issue list":
		if slices.Contains(args, "--project") {
			return nil, errors.New("recovery must scan the workspace")
		}
		var cards []*fixtureCard
		for card := range maps.Values(f.Cards) {
			if card.WorkspaceID == testWorkspaceID && card.ID != f.Invisible && card.ID != f.HideFromList {
				cards = append(cards, card)
			}
		}
		return map[string]any{"issues": cards, "has_more": false}, nil
	case "issue get":
		return f.get(args[2])
	case "issue create":
		return f.create(args, body)
	case "issue update":
		return f.update(args, body)
	case "issue comment":
		return f.comment(args, body)
	}
	return nil, errors.New("unexpected fixture command")
}

func (f *fixtureMultica) get(id string) (*fixtureCard, error) {
	if id == f.Denied {
		return nil, fmt.Errorf("[debug] http: GET /api/issues/%s status=403 body=%s", id, `{"error":"issue not found"}`)
	}
	card := f.Cards[id]
	if card == nil || id == f.Invisible {
		return nil, fmt.Errorf("[debug] http: GET /api/issues/%s status=404 body=%s", id, `{"error":"issue not found"}`)
	}
	return card, nil
}

func (f *fixtureMultica) create(args []string, body string) (*fixtureCard, error) {
	projectID := fixtureFlag(args, "--project")
	if !slices.Contains(args, "--allow-duplicate") || !fixtureManagedFlags(args) ||
		(slices.Contains(args, "--project") && projectID != testProjectID && projectID != testOtherProject) {
		return nil, errors.New("unexpected fixture create flags")
	}
	if parentID := fixtureFlag(args, "--parent"); parentID != "" {
		parent := f.Cards[parentID]
		if parent == nil || parent.WorkspaceID != testWorkspaceID {
			return nil, errors.New("parent issue not found in this workspace")
		}
		if projectID == "" {
			projectID = parent.ProjectID
		}
	}
	card := &fixtureCard{ID: f.nextID(), WorkspaceID: testWorkspaceID, ProjectID: projectID}
	f.setFields(card, args, body)
	if f.LoseCreate != "" && card.Title == f.LoseCreate {
		f.LoseCreate = ""
		return nil, errors.New("synthetic create response lost")
	}
	return card, nil
}

func (f *fixtureMultica) update(args []string, body string) (*fixtureCard, error) {
	card, err := f.get(args[2])
	if err != nil {
		return nil, err
	}
	if !slices.Contains(args, "--no-start") || !fixtureManagedFlags(args) || slices.Contains(args, "--project") {
		return nil, errors.New("unexpected fixture update flags")
	}
	if parentID := fixtureFlag(args, "--parent"); parentID != "" {
		parent := f.Cards[parentID]
		if parent == nil || parent.WorkspaceID != testWorkspaceID {
			return nil, errors.New("parent issue not found in this workspace")
		}
	}
	f.setFields(card, args, body)
	// A normalized receipt must be enough for the exporter.
	receipt := *card
	receipt.Description = strings.TrimSpace(body)
	return &receipt, nil
}

func fixtureManagedFlags(args []string) bool {
	return fixtureFlag(args, "--pr-auto-complete") == "off" && slices.Contains(args, "--description-stdin") &&
		!slices.Contains(args, "--assignee") && !slices.Contains(args, "--agent") && !slices.Contains(args, "--labels")
}

func (f *fixtureMultica) setFields(card *fixtureCard, args []string, body string) {
	card.ParentID = fixtureFlag(args, "--parent")
	card.Title = fixtureFlag(args, "--title")
	card.Status = fixtureFlag(args, "--status")
	card.Description = strings.TrimSpace(body)
	f.Cards[card.ID] = card
}

func (f *fixtureMultica) comment(args []string, body string) (any, error) {
	card, err := f.get(args[3])
	if err != nil {
		return nil, err
	}
	if args[2] == "list" {
		return append([]fixtureComment{}, card.Notes...), nil
	}
	if args[2] != "add" || !strings.HasPrefix(body, "/note\n\n<!-- superagent-reply:") ||
		!slices.Contains(args, "--content-stdin") || slices.Contains(args, "--parent") || strings.Contains(body, "mention://") {
		return nil, errors.New("expected a top-level silent note")
	}
	if f.DenyComment {
		f.DenyComment = false
		return nil, fmt.Errorf("[debug] http: POST /api/issues/%s/comments status=403 body=%s", card.ID, `{"error":"forbidden"}`)
	}
	note := fixtureComment{ID: f.nextID(), IssueID: card.ID, Content: body}
	card.Notes = append(card.Notes, note)
	if f.LoseComment {
		f.LoseComment = false
		return nil, errors.New("synthetic comment response lost")
	}
	return note, nil
}

func (f *fixtureMultica) nextID() string {
	f.Next++
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", f.Next+10)
}

func fixtureFlag(args []string, name string) string {
	index := slices.Index(args, name)
	if index < 0 || index+1 >= len(args) {
		return ""
	}
	return args[index+1]
}
