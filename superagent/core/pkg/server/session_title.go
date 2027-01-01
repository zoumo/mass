package server

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/core/internal/ent/sessionbinding"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

type sessionTitleTarget struct {
	bindingID  string
	sessionUID string
}

func (s *Store) bindingTitle(ctx context.Context, binding sessionpkg.SessionBinding) string {
	var query, role string
	switch binding.Role {
	case "router":
		return "[R]"
	case "issue":
		role = "I"
		query = `SELECT title FROM work_items WHERE type='issue' AND id=? AND ` + issuepkg.IssueBindingID + `=?`
	case "ticket":
		role = "T"
		query = `SELECT title FROM work_items WHERE type='ticket' AND id=? AND ` + ticketBindingID + `=?`
	default:
		return ""
	}
	var title string
	if s.database().QueryRowContext(ctx, query, binding.OwnerID, binding.ID).Scan(&title) != nil ||
		resource.ValidateSessionTitle(title) != nil {
		return ""
	}
	return "[" + role + " " + binding.OwnerID + "] " + title
}

func (s *Store) queueEditedSessionTitle(ctx context.Context, bindingID string) {
	if bindingID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	binding, err := readBinding(ctx, s.entClient().SessionBinding, sessionbinding.BusinessIDEQ(bindingID), sessionbinding.StateEQ("ready"))
	if err == nil {
		s.queueReadySessionTitle(binding)
	}
}

func (s *Store) queueReadySessionTitle(binding sessionpkg.SessionBinding) {
	if binding.State == "ready" && binding.RetiredAt == "" && binding.SessionID != "" && binding.SessionUID != "" &&
		(binding.Role == "router" || binding.Role == "issue" || binding.Role == "ticket") {
		s.pendingSessionTitles.Store(binding.SessionID, &sessionTitleTarget{bindingID: binding.ID, sessionUID: binding.SessionUID})
	}
}

func (s *Server) coordinateSessionTitles(ctx context.Context, running *sync.WaitGroup) {
	s.store.pendingSessionTitles.Range(func(key, value any) bool {
		if ctx.Err() != nil {
			return false
		}
		if _, busy := s.sessionTitleWrites.LoadOrStore(key, struct{}{}); busy {
			return true
		}
		running.Go(func() {
			defer s.sessionTitleWrites.Delete(key)
			s.syncSessionTitle(ctx, key.(string), value.(*sessionTitleTarget))
		})
		return true
	})
}

func (s *Server) syncSessionTitle(ctx context.Context, sessionID string, target *sessionTitleTarget) {
	defer s.store.pendingSessionTitles.CompareAndDelete(sessionID, target)
	call, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	c, err := s.massClient()
	if err != nil {
		return
	}
	defer func() { _ = c.Close() }()

	ref := resource.SessionRef{NativeID: sessionID}
	var observed resource.Session
	if err := c.GetSession(call, ref, &observed); err != nil || observed.Spec.Archived ||
		observed.Status.NativeID != sessionID || sessionpkg.StableSessionKey(observed) != target.sessionUID || !sessionPrepared(observed) {
		return
	}
	title := s.store.claimSessionTitle(call, target, observed)
	if title == "" || title == observed.Metadata.Annotations[resource.SessionTitleAnnotation] {
		return
	}
	change := runtime.ConfigChange{ID: runtime.ConfigTitle, Value: title}
	var updated resource.ConfigUpdated
	if err := c.SetSessionConfig(call, resource.SessionRef{Namespace: observed.Metadata.Namespace, Name: observed.Metadata.Name}, change, &updated); err != nil {
		if code := errorCode(err); code != "unsupported" {
			slog.Warn("Core Session title sync was not confirmed", "sessionBindingId", target.bindingID, "errorCode", code)
		}
	}
}

func (s *Store) claimSessionTitle(ctx context.Context, target *sessionTitleTarget, observed resource.Session) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	sessionID := observed.Status.NativeID
	pending, ok := s.pendingSessionTitles.Load(sessionID)
	if !ok || *pending.(*sessionTitleTarget) != *target || ctx.Err() != nil {
		return ""
	}
	s.pendingSessionTitles.Delete(sessionID)
	binding, err := readBinding(ctx, s.entClient().SessionBinding, sessionbinding.BusinessIDEQ(target.bindingID), sessionbinding.StateEQ("ready"))
	if err != nil || binding.RetiredAt != "" || binding.SessionID != sessionID || binding.SessionUID != sessionpkg.StableSessionKey(observed) ||
		binding.Namespace != observed.Metadata.Namespace || binding.Name != observed.Metadata.Name {
		return ""
	}
	return s.bindingTitle(ctx, binding)
}
