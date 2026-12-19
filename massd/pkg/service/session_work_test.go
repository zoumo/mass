package service_test

import (
	"context"
	"math"
	"testing"

	"github.com/stretchr/testify/suite"

	"github.com/zoumo/mass/superagent/integration/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
)

type SessionWorkSuite struct {
	suite.Suite
	svc    *service.Service
	driver *fixture.WorkDriver
	ref    resource.SessionRef
}

func (s *SessionWorkSuite) SetupTest() {
	s.svc, s.driver, s.ref = fixture.OpenWorkSession(s.T(), service.Options{})
}

func TestSessionWorkSuite(t *testing.T) { suite.Run(t, new(SessionWorkSuite)) }

func (s *SessionWorkSuite) TestInvalidInputRejectedBeforeDispatch() {
	close(s.driver.Release)
	for _, input := range []runtime.Input{{}, {Content: []events.ContentBlock{{Image: &events.ContentBlockImage{}}}}, {Content: []events.ContentBlock{events.Text(string([]byte{0xff}))}}} {
		_, err := s.svc.SendPrompt(context.Background(), s.ref, input)
		s.Require().ErrorIs(err, runtime.ErrInvalidArgument)
	}
	s.Equal(int32(0), s.driver.Calls.Load())
}

func (s *SessionWorkSuite) TestNonJSONAnswersAndInvalidReferencesRejectedBeforeDispatch() {
	close(s.driver.Release)
	cycle := map[string]any{}
	cycle["self"] = cycle
	for _, answer := range []any{math.NaN(), math.Inf(1), cycle, []byte("coercion"), struct{ Value string }{"coercion"}} {
		_, err := s.svc.AnswerInteraction(context.Background(), s.ref, "interaction", answer)
		s.Require().ErrorIs(err, runtime.ErrInvalidArgument)
	}
	for _, ref := range []string{"", string([]byte{0xff})} {
		_, err := s.svc.AnswerInteraction(context.Background(), s.ref, ref, nil)
		s.Require().ErrorIs(err, runtime.ErrInvalidArgument)
	}
	s.Equal(int32(0), s.driver.Calls.Load())
}

func (s *SessionWorkSuite) TestExpiredCallerDoesNotDispatchWork() {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := s.svc.SendPrompt(ctx, s.ref, runtime.Input{Content: []events.ContentBlock{events.Text("hello")}})
	s.Require().ErrorIs(err, context.Canceled)
	_, err = s.svc.AnswerInteraction(ctx, s.ref, "interaction", nil)
	s.Require().ErrorIs(err, context.Canceled)
	_, err = s.svc.Cancel(ctx, s.ref)
	s.Require().ErrorIs(err, context.Canceled)
	s.Zero(s.driver.Calls.Load())
}
