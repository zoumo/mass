package entrypoints_test

import (
	"encoding/json"
	"os/exec"

	"github.com/zoumo/agent-sdk-go/agent"

	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func (s *entrypointSuite) TestSessionToolsAcrossDaemonRestart() {
	t := s.T()
	peer := fixture.NewConfigNativePeer(t, fixtureBinary(t, "live-config-peer"), "codex")
	c := fixture.NewRPCClient(t, s.url, "")
	ctx := fixture.Context(t)
	r := resource.Runtime{
		Metadata: resource.Metadata{Name: "agent"},
		Spec: resource.RuntimeSpec{
			Type: "codex",
			Config: runtime.Config{"launch": map[string]any{
				"executable": peer.Executable,
				"env":        testpeer.RuntimeEnv(map[string]string{"CONFIG_PEER_ADDR": peer.Listener.Addr().String()}),
			}},
			Tools: &runtime.ToolOptions{Elicitation: new(true), RestrictLocal: new(false)},
		},
	}
	s.Require().NoError(c.CreateRuntime(ctx, r, nil))
	raw, err := exec.CommandContext(ctx, ctl, "--url", s.url, "-o", "json", "session", "create",
		"tools", "-n", "demo", "--runtime", "agent", "--cwd", peer.CWD,
		"--tools-json", `{"elicitation":false}`).CombinedOutput()
	s.Require().NoError(err, "%s", raw)

	var response struct {
		Status struct {
			EffectiveTools json.RawMessage `json:"effectiveTools"`
		} `json:"status"`
	}
	s.Require().NoError(json.Unmarshal(raw, &response))
	s.JSONEq(`{"elicitation":false,"restrictLocal":false}`, string(response.Status.EffectiveTools))

	var created rpcwire.SessionV7
	s.Require().NoError(json.Unmarshal(raw, &created))
	ref := resource.SessionRef{NativeID: created.Status.Agent.SessionID}
	s.Require().NotEmpty(ref.NativeID)
	s.Equal(&runtime.ToolOptions{Elicitation: new(false)}, created.Spec.Tools)
	s.Require().NotNil(created.Status.Capabilities)
	s.False(created.Status.Capabilities.Supports(agent.CapabilityToolElicitation))

	var closed rpcwire.SessionV7
	s.Require().NoError(fixture.SaveResult(&closed)(c.CloseSessionV7(ctx, ref, nil)))
	s.Nil(closed.Status.Capabilities)
	s.Nil(closed.Status.EffectiveTools)
	s.stopForHistory()
	s.startDaemon("")

	c = fixture.NewRPCClient(t, s.url, "")
	var saved rpcwire.SessionV7
	s.Require().NoError(fixture.SaveResult(&saved)(c.GetSessionV7(ctx, ref)))
	s.Equal(created.Metadata.CreatedAt, saved.Metadata.CreatedAt)
	s.Equal(created.Spec, saved.Spec)
	var savedRuntime resource.Runtime
	s.Require().NoError(c.GetRuntime(ctx, "agent", &savedRuntime))
	s.Equal(r.Spec.Tools, savedRuntime.Spec.Tools)

	savedRuntime.Spec.Tools.RestrictLocal = new(true)
	s.Require().NoError(c.UpdateRuntime(ctx, "agent", savedRuntime.Spec, nil))
	var resumed rpcwire.SessionV7
	s.Require().NoError(fixture.SaveResult(&resumed)(c.ResumeSessionV7(ctx, ref, resource.SessionResumeV7{})))
	s.Equal(ref.NativeID, resumed.Status.Agent.SessionID)
	s.Equal(created.Spec, resumed.Spec)
	s.Equal(&rpcwire.SessionToolsV7{RestrictLocal: true}, resumed.Status.EffectiveTools)
}
