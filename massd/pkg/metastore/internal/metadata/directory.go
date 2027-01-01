package metadata

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"slices"

	"github.com/zoumo/mass/massd/pkg/internal/fileio"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

func (s *Store) ListRuntimes(q resource.RuntimeQuery) ([]resource.Runtime, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(false); err != nil {
		return nil, err
	}
	if s.sql != nil {
		return s.sql.listRuntimes(q)
	}
	items := []resource.Runtime{}
	for _, r := range s.data.Runtimes {
		if (q.Type == "" || q.Type == r.Spec.Type) && (q.State == "" || q.State == r.Status.State) {
			items = append(items, r)
		}
	}
	slices.SortFunc(items, func(a, b resource.Runtime) int { return cmp.Compare(a.Metadata.Name, b.Metadata.Name) })
	return fileio.CopyValue(items)
}

const sessionCursorKind = "sessions-v2"

type directoryCursor struct {
	Kind     string                `json:"kind"`
	Query    resource.SessionQuery `json:"query"`
	Position sessionPosition       `json:"position"`
}

type sessionPosition struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

func sessionOrder(r resource.Session) sessionPosition {
	return sessionPosition{Namespace: r.Metadata.Namespace, Name: r.Metadata.Name}
}

func compareSessionPosition(a, b sessionPosition) int {
	return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
}

func (s *Store) ListSessions(q resource.SessionQuery) (resource.SessionPage, error) {
	if err := resource.ValidateSessionState(q.State); err != nil {
		return resource.SessionPage{}, err
	}
	if err := resource.ValidateSessionArchiveFilter(q.Archive); err != nil {
		return resource.SessionPage{}, err
	}
	if q.Archive == resource.SessionArchiveAll {
		q.Archive = ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	empty := resource.SessionPage{}
	if err := s.usable(false); err != nil {
		return empty, err
	}
	limit := q.Limit
	if limit == 0 {
		limit = 100
	}
	if limit < 1 {
		return empty, runtime.InvalidArgument("limit must be positive")
	}
	after := q.After
	q.After, q.Limit = "", 0
	cursorKey := s.cursorKey
	var position sessionPosition
	if after != "" {
		var err error
		position, err = decodeSessionCursor(cursorKey, after, q)
		if err != nil {
			return empty, err
		}
	}
	var items []resource.Session
	var more bool
	var err error
	if s.sql != nil {
		items, more, err = s.sql.listSessions(q, position, limit)
	} else {
		items, more, err = s.listFileSessions(q, position, limit)
	}
	if err != nil {
		return empty, err
	}
	page := resource.SessionPage{Items: items}
	if more {
		page.Next, err = encodeSessionCursor(cursorKey, q, sessionOrder(items[len(items)-1]))
		if err != nil {
			return empty, err
		}
	}
	return page, nil
}

func decodeSessionCursor(key, token string, query resource.SessionQuery) (sessionPosition, error) {
	b, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(b) <= sha256.Size {
		return sessionPosition{}, runtime.InvalidArgument("invalid resource cursor")
	}
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write(b[sha256.Size:])
	var cursor directoryCursor
	if !hmac.Equal(b[:sha256.Size], mac.Sum(nil)) || fileio.Decode(b[sha256.Size:], &cursor) != nil ||
		cursor.Kind != sessionCursorKind || !fileio.Equal(cursor.Query, query) ||
		(query.Namespace != "" && query.Namespace != cursor.Position.Namespace) ||
		!fileio.SafeComponent(cursor.Position.Namespace) || !fileio.SafeComponent(cursor.Position.Name) {
		return sessionPosition{}, runtime.InvalidArgument("cursor does not match resource query")
	}
	return cursor.Position, nil
}

func encodeSessionCursor(key string, query resource.SessionQuery, position sessionPosition) (string, error) {
	b, err := json.Marshal(directoryCursor{Kind: sessionCursorKind, Query: query, Position: position})
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write(b)
	return base64.RawURLEncoding.EncodeToString(append(mac.Sum(nil), b...)), nil
}

func (s *Store) listFileSessions(q resource.SessionQuery, after sessionPosition, limit int) ([]resource.Session, bool, error) {
	items := []resource.Session{}
	for _, r := range s.data.Sessions {
		if (q.Namespace == "" || q.Namespace == r.Metadata.Namespace) &&
			(q.RuntimeRef == "" || q.RuntimeRef == r.Spec.RuntimeRef) &&
			(q.State == "" || q.State == r.Status.State) &&
			(q.SessionID == "" || q.SessionID == r.Status.SessionID) &&
			(q.Archive == "" || r.Spec.Archived == (q.Archive == resource.SessionArchiveOnly)) &&
			compareSessionPosition(sessionOrder(r), after) > 0 {
			items = append(items, r)
		}
	}
	slices.SortFunc(items, func(a, b resource.Session) int {
		return compareSessionPosition(sessionOrder(a), sessionOrder(b))
	})
	more := len(items) > limit
	if more {
		items = items[:limit]
	}
	for index, session := range items {
		var err error
		items[index], err = copySession(session)
		if err != nil {
			return nil, false, err
		}
	}
	return items, more, nil
}

func (s *Store) DeleteRuntime(name, version string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sql != nil {
		return s.deleteRuntimeSQL(name, version)
	}
	n, err := s.next()
	if err != nil {
		return err
	}
	r, ok := n.Runtimes[name]
	if !ok {
		return store.ErrNotFound
	}
	if version != r.Metadata.ResourceVersion {
		return store.ErrConflict
	}
	for _, session := range n.Sessions {
		if sessionReferencesRuntime(session, name) {
			return runtime.FailedPrecondition("runtime has persistent session references")
		}
	}
	delete(n.Runtimes, name)
	return s.commit(n)
}

func sessionReferencesRuntime(session resource.Session, name string) bool {
	_, saved := session.Recovery.Previous[name]
	return session.Spec.RuntimeRef == name || saved
}

func (s *Store) DeleteSession(ref resource.SessionRef, version string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sql != nil {
		return s.deleteSessionSQL(ref, version)
	}
	n, err := s.next()
	if err != nil {
		return err
	}
	r, err := resolve(n, ref)
	if err != nil {
		return err
	}
	if err := canDeleteSession(r, version); err != nil {
		return err
	}
	delete(n.Sessions, key(r.Metadata.Namespace, r.Metadata.Name))
	return s.commit(n)
}

func canDeleteSession(session resource.Session, version string) error {
	if version != session.Metadata.ResourceVersion {
		return store.ErrConflict
	}
	if !session.Recovery.ImportPending {
		return runtime.FailedPrecondition("committed session names cannot be deleted")
	}
	return nil
}
