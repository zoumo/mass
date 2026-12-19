package service_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/suite"

	"github.com/zoumo/mass/superagent/integration/testsupport/massdtest"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
)

type RuntimeConfigSuite struct {
	suite.Suite
	svc service.RuntimeService
}

func (s *RuntimeConfigSuite) SetupTest() {
	st, err := massdtest.OpenFileStores(s.T().TempDir(), false)
	s.Require().NoError(err)
	s.T().Cleanup(func() { s.Require().NoError(st.Close()) })
	s.svc = service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": configFactory{}}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
}

type configFactory struct{}

func (configFactory) Validate(runtime.Config) error { return nil }

func (configFactory) ValidateInitialInput(runtime.Input) error { return runtime.Unsupported() }

func (configFactory) New(string, runtime.Config) (runtime.Core, error) {
	panic("configuration must not construct a Driver")
}

func (s *RuntimeConfigSuite) TestCreationRejectsReadOnlyStatus() {
	_, err := s.svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}, Status: resource.RuntimeStatus{State: "running"}})
	s.Require().ErrorIs(err, runtime.ErrInvalidArgument)
	items, err := s.svc.ListRuntimes(resource.RuntimeQuery{})
	s.Require().NoError(err)
	s.Empty(items)
}

func (s *RuntimeConfigSuite) TestQueriesValidateBusinessArguments() {
	_, err := s.svc.GetRuntime("../agent")
	s.Require().ErrorIs(err, runtime.ErrInvalidArgument)
	_, err = s.svc.ListRuntimes(resource.RuntimeQuery{State: "imaginary"})
	s.Require().ErrorIs(err, runtime.ErrInvalidArgument)
	_, err = s.svc.UpdateRuntime("../agent", resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}})
	s.Require().ErrorIs(err, runtime.ErrInvalidArgument)
}

func (s *RuntimeConfigSuite) TestConfigurationIsJSONAndReplacesWholeSpec() {
	for _, config := range []runtime.Config{nil, {"value": make(chan int)}} {
		_, err := s.svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: config}})
		s.Require().ErrorIs(err, runtime.ErrInvalidArgument)
	}
	created, err := s.svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{"old": true, "large": json.Number("9007199254740993")}}})
	s.Require().NoError(err)
	updated, err := s.svc.UpdateRuntime("agent", resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{"large": json.Number("9007199254740993")}})
	s.Require().NoError(err)
	s.Equal(uint64(2), updated.Metadata.Generation)
	s.Equal(created.Metadata.UID, updated.Metadata.UID)
	s.Equal("stopped", updated.Status.State)
	s.Zero(updated.Status.AppliedGeneration)
	s.NotContains(updated.Spec.Config, "old")
	s.Equal(json.Number("9007199254740993"), updated.Spec.Config["large"])
	same, err := s.svc.UpdateRuntime("agent", updated.Spec)
	s.Require().NoError(err)
	s.Equal(updated.Metadata.Generation, same.Metadata.Generation)
	got, err := s.svc.GetRuntime("agent")
	s.Require().NoError(err)
	s.Equal(same, got)
	list, err := s.svc.ListRuntimes(resource.RuntimeQuery{Type: "fixture", State: "stopped"})
	s.Require().NoError(err)
	s.Equal([]resource.Runtime{got}, list)
}

func (s *RuntimeConfigSuite) TestConfigurationNamesFollowDeclaredSubdomainConstraint() {
	name := strings.Repeat("a", 64)
	_, err := s.svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: name}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
	s.Require().NoError(err)
}

func (s *RuntimeConfigSuite) TestDeepJSONAcceptedAndCyclesRejected() {
	var deep any = "leaf"
	for range 256 {
		deep = map[string]any{"nested": deep}
	}
	_, err := s.svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "deep"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{"value": deep}}})
	s.Require().NoError(err)
	cycle := map[string]any{}
	cycle["self"] = cycle
	_, err = s.svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "cycle"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{"value": cycle}}})
	s.Require().ErrorIs(err, runtime.ErrInvalidArgument)
}

func (s *RuntimeConfigSuite) TestEmptyJSONNumberCannotBeRewrittenAsZero() {
	input := resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{"number": json.Number("")}}}
	_, err := s.svc.CreateRuntime(input)
	s.Require().ErrorIs(err, runtime.ErrInvalidArgument)
	items, err := s.svc.ListRuntimes(resource.RuntimeQuery{})
	s.Require().NoError(err)
	s.Empty(items)
	input.Spec.Config["number"] = json.Number("9007199254740993")
	created, err := s.svc.CreateRuntime(input)
	s.Require().NoError(err)
	input.Spec.Config["number"] = json.Number("")
	_, err = s.svc.UpdateRuntime("agent", input.Spec)
	s.Require().ErrorIs(err, runtime.ErrInvalidArgument)
	unchanged, err := s.svc.GetRuntime("agent")
	s.Require().NoError(err)
	s.Equal(created, unchanged)
}

func (s *RuntimeConfigSuite) TestSessionDefaultsAreValidatedOnRuntimeCreateAndUpdate() {
	invalid := resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{
		Type:       "fixture",
		Config:     runtime.Config{},
		MCPServers: &[]runtime.MCPServer{{Name: "bad", Type: "stdio"}},
	}}
	_, err := s.svc.CreateRuntime(invalid)
	s.Require().ErrorIs(err, runtime.ErrInvalidArgument)

	created, err := s.svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{
		Type: "fixture", Config: runtime.Config{},
	}})
	s.Require().NoError(err)
	invalid.Spec.Config = created.Spec.Config
	_, err = s.svc.UpdateRuntime("agent", invalid.Spec)
	s.Require().ErrorIs(err, runtime.ErrInvalidArgument)
	unchanged, err := s.svc.GetRuntime("agent")
	s.Require().NoError(err)
	s.Equal(created, unchanged)
}

func TestRuntimeConfigSuite(t *testing.T) { suite.Run(t, new(RuntimeConfigSuite)) }

func (s *RuntimeConfigSuite) TestRuntimeLifecycleValidatesNamesBeforeStoreAccess() {
	_, err := s.svc.StartRuntime(context.Background(), "../agent")
	s.Require().ErrorIs(err, runtime.ErrInvalidArgument)
	_, err = s.svc.StopRuntime(context.Background(), "../agent")
	s.Require().ErrorIs(err, runtime.ErrInvalidArgument)
	s.Require().ErrorIs(s.svc.DeleteRuntime("../agent"), runtime.ErrInvalidArgument)
}
