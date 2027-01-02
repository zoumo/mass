package runtime

import (
	"context"
	"time"

	"github.com/zoumo/agent-sdk-go/agent"
)

const (
	ImportRecordLimit = 10000
	ImportByteLimit   = 64 << 20
)

type HistoryImporter interface {
	ReadImportHistory(context.Context, string, SessionSpec) (ImportHistory, error)
}

type ImportHistory struct {
	LocalCwd string
	Facts    []ImportFact
}

type ImportAssistantSource string

const (
	ImportAssistantMainline   ImportAssistantSource = "mainline"
	ImportAssistantSynthetic  ImportAssistantSource = "synthetic"
	ImportAssistantSubtask    ImportAssistantSource = "subtask"
	ImportAssistantUnverified ImportAssistantSource = "unverified"
)

type ImportUserSource string

const (
	ImportUserMainline   ImportUserSource = "mainline"
	ImportUserReplay     ImportUserSource = "replay"
	ImportUserSummary    ImportUserSource = "summary"
	ImportUserInternal   ImportUserSource = "internal"
	ImportUserSubtask    ImportUserSource = "subtask"
	ImportUserUnverified ImportUserSource = "unverified"
)

type ImportFact struct {
	RecordID        string
	ParentID        string
	Ordinal         int
	Time            time.Time
	AssistantSource ImportAssistantSource
	UserSource      ImportUserSource
	Meta            map[string]any
	Payload         agent.Payload
}

func ImportMissing() error {
	return &OperationError{Code: "not_found", Reason: "import_source_missing", Message: "Saved native session was not found"}
}

func ImportSourceChanged() error {
	return &OperationError{Code: "failed_precondition", Reason: "import_source_unverified", Message: "Saved native session identity, directory or history could not be verified"}
}

func ImportContentUnsupported() error {
	return UnsupportedOption("import_content_unsupported", "Saved native history contains unsupported content")
}
