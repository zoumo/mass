package core_test

import (
	"strings"
	"testing"

	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestTriggerDispatchPressure(t *testing.T) {
	test := corefixture.NewDispatchPressure(t, "")
	test.Pressured.Store(true)
	loaded := test.Burst("pressure", corefixture.PressureThread, strings.Repeat("x", 1024), 4)
	test.Backlog(loaded)
	test.CheckIndependent("during-pressure")
	test.Pressured.Store(false)
	recovered := test.Burst("after-pressure", corefixture.PressureThread, "new work", 1)
	test.VerifySettled([][]corefixture.PressureMessage{loaded, recovered})
}
