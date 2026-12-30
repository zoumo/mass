package service_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
)

type SessionIdentitySuite struct {
	suite.Suite
	svc *service.Service
	st  *massdtest.FileStores
}

func (s *SessionIdentitySuite) SetupTest() {
	st, err := massdtest.OpenFileStores(s.T().TempDir(), false)
	s.Require().NoError(err)
	s.st = st
	s.T().Cleanup(func() { s.Require().NoError(st.Close()) })
	s.svc = service.NewWithOptions(
		st.Meta, st.Events, nil,
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
}

func (s *SessionIdentitySuite) TestUUIDCreateNameRejectedBeforeRuntimeAccess() {
	for _, name := range []string{"00000000-0000-0000-0000-000000000000", "12345678-abcd-ffff-0000-123456789abc", "12345678-ABCD-FFFF-0000-123456789ABC"} {
		_, err := s.svc.CreateSession(context.Background(), resource.Session{Metadata: resource.Metadata{Namespace: "default", Name: name}, Spec: resource.SessionSpec{RuntimeRef: "missing", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}}})
		var public *runtime.OperationError
		s.Require().ErrorAs(err, &public)
		s.Equal("invalid_argument", public.Code)
		s.Equal("session_name_is_uuid", public.Reason)
	}
	page, err := s.svc.ListSessions(resource.SessionQuery{})
	s.Require().NoError(err)
	s.Empty(page.Items)
}
func TestSessionIdentitySuite(t *testing.T) { suite.Run(t, new(SessionIdentitySuite)) }

func serviceTestSessionID(nativeID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(nativeID)).String()
}

func serviceTestRecovery(t *testing.T, svc *service.Service) resource.SessionRecovery {
	t.Helper()
	owner, err := svc.GetRuntime("agent")
	require.NoError(t, err)
	return resource.SessionRecovery{RuntimeUID: owner.Metadata.UID}
}

func (s *SessionIdentitySuite) seed(ns, name, id string) resource.Session {
	r, err := s.st.Meta.CreateSession(resource.Session{Metadata: resource.Metadata{Namespace: ns, Name: name}, Spec: resource.SessionSpec{RuntimeRef: "agent"}, Status: resource.SessionStatus{SessionID: serviceTestSessionID(id), NativeID: id, State: "offline"}})
	s.Require().NoError(err)
	return r
}

func (s *SessionIdentitySuite) TestNameOrIDResolvesNamespaceAndDetectsAmbiguity() {
	first := s.seed("one", "alpha", "beta")
	s.seed("two", first.Status.SessionID, "elsewhere")
	for _, target := range []string{"alpha", first.Status.SessionID} {
		ref, err := s.svc.ResolveSession("one", target)
		s.Require().NoError(err)
		s.Equal(resource.SessionRef{SessionID: first.Status.SessionID}, ref)
		got, err := s.svc.GetSession(ref)
		s.Require().NoError(err)
		s.Equal(first, got)
	}
	_, err := s.svc.ResolveSession("two", "alpha")
	s.Require().ErrorIs(err, store.ErrNotFound)
	s.seed("one", first.Status.SessionID, "other")
	_, err = s.svc.ResolveSession("one", first.Status.SessionID)
	s.Require().ErrorIs(err, store.ErrConflict)
	same := s.seed("one", serviceTestSessionID("same"), "same")
	ref, err := s.svc.ResolveSession("one", same.Status.SessionID)
	s.Require().NoError(err)
	got, err := s.svc.GetSession(ref)
	s.Require().NoError(err)
	s.Equal(same, got)
}

func (s *SessionIdentitySuite) TestInvalidIDsRejectedAtEveryServiceEntry() {
	for _, id := range []string{".", "..", string([]byte{0xff})} {
		ref := resource.SessionRef{SessionID: id}
		_, err := s.svc.GetSession(ref)
		s.invalidID(err)
		_, err = s.svc.ResolveSession("one", id)
		s.invalidID(err)
		_, err = s.svc.ResumeSession(context.Background(), ref)
		s.invalidID(err)
		_, err = s.svc.CloseSession(context.Background(), ref)
		s.invalidID(err)
		_, err = s.svc.SendPrompt(context.Background(), ref, runtime.Input{})
		s.invalidID(err)
		_, err = s.svc.Cancel(context.Background(), ref)
		s.invalidID(err)
		_, err = s.svc.AnswerInteraction(context.Background(), ref, "interaction", nil)
		s.invalidID(err)
		_, err = s.svc.ListHistoryEvents(ref, store.HistoryQuery{})
		s.invalidID(err)
		_, err = s.svc.SubscribeEvents(ref)
		s.invalidID(err)
	}
}

func (s *SessionIdentitySuite) invalidID(err error) {
	var public *runtime.OperationError
	s.Require().ErrorAs(err, &public)
	s.Equal("invalid_argument", public.Code)
	s.Equal("invalid_session_id", public.Reason)
}

func (s *SessionIdentitySuite) TestDirectoryFiltersAndPaginationWorkOffline() {
	s.seed("one", "a", "a/b")
	s.seed("one", "b", "a%2Fb")
	s.seed("two", "a", "unicode 空间")
	_, err := s.svc.CloseSession(context.Background(), resource.SessionRef{SessionID: serviceTestSessionID("a/b")})
	s.Require().NoError(err)
	page, err := s.svc.ListSessions(resource.SessionQuery{Limit: 1})
	s.Require().NoError(err)
	s.Len(page.Items, 1)
	s.NotEmpty(page.Next)
	all := append([]resource.Session{}, page.Items...)
	for page.Next != "" {
		page, err = s.svc.ListSessions(resource.SessionQuery{Limit: 1, After: page.Next})
		s.Require().NoError(err)
		all = append(all, page.Items...)
	}
	s.Len(all, 3)
	filtered, err := s.svc.ListSessions(resource.SessionQuery{Namespace: "one", RuntimeRef: "agent", State: "offline"})
	s.Require().NoError(err)
	s.Require().Len(filtered.Items, 2)
	s.Equal([]string{serviceTestSessionID("a/b"), serviceTestSessionID("a%2Fb")}, []string{filtered.Items[0].Status.SessionID, filtered.Items[1].Status.SessionID})
	for _, q := range []resource.SessionQuery{{Namespace: "../bad"}, {RuntimeRef: "/bad"}, {State: "invented"}, {Limit: -1}} {
		_, err := s.svc.ListSessions(q)
		s.Require().ErrorIs(err, runtime.ErrInvalidArgument)
	}
}

func (s *SessionIdentitySuite) TestSessionCreateRejectsSystemStatusBeforeSideEffects() {
	_, err := s.svc.CreateSession(context.Background(), resource.Session{Metadata: resource.Metadata{Namespace: "one", Name: "demo"}, Spec: resource.SessionSpec{RuntimeRef: "missing", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}}, Status: resource.SessionStatus{SessionID: "forged"}})
	s.Require().ErrorIs(err, runtime.ErrInvalidArgument)
}

type failingIDDirectory struct{ metastore.MetaStore }

func (f failingIDDirectory) GetSession(ref resource.SessionRef) (resource.Session, error) {
	if ref.SessionID != "" {
		return resource.Session{}, errors.New("injected directory failure")
	}
	return f.MetaStore.GetSession(ref)
}

func (s *SessionIdentitySuite) TestNameHitDoesNotHideDirectoryFailure() {
	s.seed("one", "demo", "native")
	svc := service.NewWithOptions(
		failingIDDirectory{s.st.Meta}, s.st.Events, nil,
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	_, err := svc.ResolveSession("one", "demo")
	s.Require().ErrorContains(err, "injected directory failure")
	s.NotErrorIs(err, store.ErrNotFound)
}

func (s *SessionIdentitySuite) TestReferenceFormsRemainExclusive() {
	s.seed("one", "demo", "native")
	for _, ref := range []resource.SessionRef{{SessionID: "native", Namespace: "one"}, {SessionID: "native", Name: "demo"}, {Namespace: "one"}, {Name: "demo"}, {}} {
		_, err := s.svc.GetSession(ref)
		s.Require().ErrorIs(err, runtime.ErrInvalidArgument)
	}
}
