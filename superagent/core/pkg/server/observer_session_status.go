package server

import (
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"

	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

type sessionAvatarStatus struct {
	Ref       string `json:"ref"`
	BindingID string `json:"bindingId"`
	State     string `json:"state" enum:"unknown,running,idle,requires_action,offline"`
}

type sessionAvatarBinding struct {
	sessionpkg.SessionBinding
	Current bool
}

const sessionAvatarBindings = `
WITH refs AS (
 SELECT value AS ref,substr(value,1,instr(value||'/','/')-1) AS kind,
 CASE WHEN instr(value,'/')>0 THEN substr(value,instr(value,'/')+1) ELSE '' END AS owner
 FROM json_each(?)
), matches AS (
 SELECT refs.ref,b.body,` + currentSessionBinding + ` AS is_current
 FROM refs
 JOIN session_bindings b ON (refs.kind='binding' AND b.id=refs.owner)
  OR (b.role=refs.kind AND b.owner_id=refs.owner)
 LEFT JOIN issues i ON b.role='issue' AND i.id=b.owner_id
 LEFT JOIN tickets t ON b.role='ticket' AND t.id=b.owner_id
)
SELECT ref,body,is_current FROM matches WHERE is_current OR ref LIKE 'binding/%'`

func (s *Store) resolveSessionAvatarBindings(ctx context.Context, refs []string) (map[string]sessionAvatarBinding, error) {
	data, err := json.Marshal(refs)
	if err != nil {
		return nil, storageError()
	}
	rows, err := s.database().QueryContext(ctx, sessionAvatarBindings, string(data))
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = rows.Close() }()
	bindings := make(map[string]sessionAvatarBinding, len(refs))
	for rows.Next() {
		var ref string
		var raw []byte
		var binding sessionAvatarBinding
		if err := rows.Scan(&ref, &raw, &binding.Current); err != nil || json.Unmarshal(raw, &binding.SessionBinding) != nil {
			return nil, storageError()
		}
		bindings[ref] = binding
	}
	if rows.Err() != nil {
		return nil, storageError()
	}
	return bindings, nil
}

func (s *Server) readSessionAvatarStatuses(w http.ResponseWriter, r *http.Request) {
	params, err := url.ParseQuery(r.URL.RawQuery)
	query := params["ref"]
	if err != nil || len(params) != 1 || len(query) < 1 || len(query) > 100 {
		s.fail(w, model.Problem("invalid_argument", "supply between 1 and 100 Session references"))
		return
	}
	seen := make(map[string]bool, len(query))
	refs := make([]string, 0, len(query))
	for _, ref := range query {
		kind, owner, hasOwner := strings.Cut(ref, "/")
		if ref != "router" && (!hasOwner || len(owner) == 0 || len(owner) > 512 ||
			(kind != "binding" && kind != "issue" && kind != "ticket")) {
			s.fail(w, model.Problem("invalid_argument", "invalid Session reference"))
			return
		}
		if !seen[ref] {
			seen[ref] = true
			refs = append(refs, ref)
		}
	}
	bindings, err := s.store.resolveSessionAvatarBindings(r.Context(), refs)
	if err != nil {
		s.fail(w, err)
		return
	}
	states := s.observeSessionAvatarStates(r.Context(), bindings)
	current, err := s.store.resolveSessionAvatarBindings(r.Context(), refs)
	if err != nil {
		s.fail(w, err)
		return
	}
	items := make([]sessionAvatarStatus, 0, len(refs))
	for _, ref := range refs {
		binding := current[ref]
		state := "unknown"
		if before := bindings[ref]; before.Current && binding.Current && before.ID == binding.ID &&
			before.SessionID == binding.SessionID && before.SessionUID == binding.SessionUID &&
			before.Namespace == binding.Namespace && before.Name == binding.Name && states[binding.ID] != "" {
			state = states[binding.ID]
		}
		items = append(items, sessionAvatarStatus{Ref: ref, BindingID: binding.ID, State: state})
	}
	w.Header().Set("Cache-Control", "no-store")
	s.write(w, http.StatusOK, items)
}

func (s *Server) observeSessionAvatarStates(ctx context.Context, bindings map[string]sessionAvatarBinding) map[string]string {
	eligible := make(map[string]sessionpkg.SessionBinding, len(bindings))
	for _, binding := range bindings {
		if binding.Current && binding.SessionID != "" && binding.SessionUID != "" {
			eligible[binding.ID] = binding.SessionBinding
		}
	}
	if len(eligible) == 0 {
		return nil
	}
	c, err := s.massClient()
	if err != nil {
		return nil
	}
	defer func() { _ = c.Close() }()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	jobs := make(chan sessionpkg.SessionBinding, len(eligible))
	for _, binding := range eligible {
		jobs <- binding
	}
	close(jobs)
	states := make(map[string]string, len(eligible))
	var lock sync.Mutex
	var workers sync.WaitGroup
	for range min(8, len(eligible)) {
		workers.Go(func() {
			for binding := range jobs {
				var session resource.Session
				if c.GetSession(ctx, bindingSessionRef(binding), &session) != nil || !previewSessionMatches(session, binding) {
					continue
				}
				switch session.Status.State {
				case events.Running, events.Idle, events.RequiresAction, "offline":
					lock.Lock()
					states[binding.ID] = string(session.Status.State)
					lock.Unlock()
				}
			}
		})
	}
	workers.Wait()
	return states
}
