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
	items, _, err := s.listRuntimes(q, "", 0)
	return items, err
}

type runtimeCursor struct {
	Kind  string                `json:"kind"`
	Query resource.RuntimeQuery `json:"query"`
	Name  string                `json:"name"`
}

func (s *Store) ListRuntimePage(q resource.RuntimeQuery, page resource.PageRequest) (resource.RuntimePage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result resource.RuntimePage
	if err := s.usable(false); err != nil {
		return result, err
	}
	limit := page.Limit
	if limit == 0 {
		limit = 100
	}
	if limit < 1 {
		return result, runtime.InvalidArgument("limit must be positive")
	}
	const kind = "runtimes-v1"
	var after string
	if page.After != "" {
		var cursor runtimeCursor
		if !decodeDirectoryCursor(s.cursorKey, page.After, &cursor) || cursor.Kind != kind ||
			cursor.Query != q || !fileio.SafeComponent(cursor.Name) {
			return result, runtime.InvalidArgument("cursor does not match resource query")
		}
		after = cursor.Name
	}
	items, more, err := s.listRuntimes(q, after, limit)
	if err != nil {
		return result, err
	}
	result.Items = items
	if more {
		result.Next, err = encodeDirectoryCursor(s.cursorKey, runtimeCursor{Kind: kind, Query: q, Name: items[len(items)-1].Metadata.Name})
	}
	return result, err
}

func (s *Store) listRuntimes(q resource.RuntimeQuery, after string, limit int) ([]resource.Runtime, bool, error) {
	if s.sql != nil {
		return s.sql.listRuntimes(q, after, limit)
	}
	items := []resource.Runtime{}
	for _, r := range s.data.Runtimes {
		if r.Metadata.Name > after && (q.Type == "" || q.Type == r.Spec.Type) && (q.State == "" || q.State == r.Status.State) {
			items = append(items, r)
		}
	}
	slices.SortFunc(items, func(a, b resource.Runtime) int { return cmp.Compare(a.Metadata.Name, b.Metadata.Name) })
	more := limit > 0 && len(items) > limit
	if more {
		items = items[:limit]
	}
	copied, err := fileio.CopyValue(items)
	return copied, more, err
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
	var cursor directoryCursor
	if !decodeDirectoryCursor(key, token, &cursor) ||
		cursor.Kind != sessionCursorKind || !fileio.Equal(cursor.Query, query) ||
		(query.Namespace != "" && query.Namespace != cursor.Position.Namespace) ||
		!fileio.SafeComponent(cursor.Position.Namespace) || !fileio.SafeComponent(cursor.Position.Name) {
		return sessionPosition{}, runtime.InvalidArgument("cursor does not match resource query")
	}
	return cursor.Position, nil
}

func encodeSessionCursor(key string, query resource.SessionQuery, position sessionPosition) (string, error) {
	return encodeDirectoryCursor(key, directoryCursor{Kind: sessionCursorKind, Query: query, Position: position})
}

func decodeDirectoryCursor(key, token string, cursor any) bool {
	payload, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(payload) <= sha256.Size {
		return false
	}
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write(payload[sha256.Size:])
	return hmac.Equal(payload[:sha256.Size], mac.Sum(nil)) && fileio.Decode(payload[sha256.Size:], cursor) == nil
}

func encodeDirectoryCursor(key string, cursor any) (string, error) {
	b, err := json.Marshal(cursor)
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
		if (!q.PublishedOnly || !r.Recovery.ImportPending) &&
			(q.Namespace == "" || q.Namespace == r.Metadata.Namespace) &&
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
	if session.Spec.RuntimeRef == name || saved {
		return true
	}
	for _, target := range session.Recovery.Retired {
		if target.RuntimeRef == name && !target.ReleaseConfirmed {
			return true
		}
	}
	return false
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
