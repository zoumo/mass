package supervisor

import (
	"maps"
	"time"

	"github.com/zoumo/mass/internal/childproc"
)

type logDiagnostics struct {
	Components map[string]componentLogDiagnostic `json:"components,omitempty"`
	Relay      *relayLogDiagnostic               `json:"relay,omitempty"`
}

type componentLogDiagnostic struct {
	Generation       string `json:"generation"`
	PipeDroppedBytes uint64 `json:"pipeDroppedBytes"`
	LogError         bool   `json:"logError"`
	PipeWriteFailed  bool   `json:"pipeWriteFailed"`
}

type relayLogDiagnostic struct {
	Outcome string    `json:"outcome"`
	At      time.Time `json:"at"`
}

func (next intent) withLogResult(slot slotKey, generation string, result childproc.Result) intent {
	if result.DroppedLogBytes == 0 && result.LogErr == nil {
		return next
	}
	diagnostics := next.logDiagnostics()
	diagnostics.Components = maps.Clone(diagnostics.Components)
	if diagnostics.Components == nil {
		diagnostics.Components = make(map[string]componentLogDiagnostic)
	}
	key := slot.Role
	if slot.ID != "" {
		key += ":" + slot.ID
	}
	diagnostics.Components[key] = componentLogDiagnostic{
		Generation: generation, PipeDroppedBytes: result.DroppedLogBytes,
		LogError: result.LogErr != nil, PipeWriteFailed: result.LogWriteFailed,
	}
	next.LogDiagnostics = &diagnostics
	return next
}

func (next intent) logDiagnostics() logDiagnostics {
	if next.LogDiagnostics == nil {
		return logDiagnostics{}
	}
	return *next.LogDiagnostics
}

func (s *service) recordRelayLogExit(outcome string) {
	switch outcome {
	case "drained", "drain_cutoff", "sink_write_failed", "source_read_failed", "unexpected_exit":
	default:
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fatal != nil {
		return
	}
	next := s.intent
	diagnostics := next.logDiagnostics()
	diagnostics.Relay = &relayLogDiagnostic{Outcome: outcome, At: time.Now().UTC()}
	next.LogDiagnostics = &diagnostics
	if saveState(s.config.StateDir, next) == nil {
		s.intent = next
	}
}
