package service_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

func tokenTurn(id string, count int64) *agent.TurnUsagePayload {
	return &agent.TurnUsagePayload{TurnID: id, TotalTokens: count, Coverage: agent.UsageCoverageTree, CacheReadTokens: new(int64(5)), CacheWriteTokens: new(int64(0))}
}

func tokenTotals(scope agent.UsageScope, count int64) *agent.TotalsPayload {
	return &agent.TotalsPayload{Scope: scope, Coverage: agent.UsageCoverageNative, TotalTokens: &count}
}

func waitTokens(t *testing.T, svc *service.Service, ref resource.SessionRef, count int64) resource.SessionStatus {
	t.Helper()
	var status resource.SessionStatus
	require.Eventually(t, func() bool {
		current, err := svc.GetSession(ref)
		status = current.Status
		return err == nil && status.TokenUsage != nil && status.TokenUsage.TotalTokens == count
	}, 3*time.Second, 5*time.Millisecond)
	return status
}

func TestTokenUsageRestart(t *testing.T) {
	for _, name := range []string{"file", "sqlite"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			meta, history := openContextUsageBackend(t, dir, name)
			svc, driver, ref := newContextUsageService(t, meta, history)
			first := usagePayload(nil, tokenTurn("a", 100), nil)
			for range 2 {
				require.NoError(t, driver.send(t, ref, first, driver.currentSource()))
			}
			require.NoError(t, driver.pipe.Flush(t.Context()))
			shutdownContextUsage(t, svc, true)
			require.NoError(t, history.Close())
			require.NoError(t, meta.Close())

			meta, history = openContextUsageBackend(t, dir, name)
			defer func() { require.NoError(t, history.Close()); require.NoError(t, meta.Close()) }()
			driver = &contextUsageDriver{pipe: runtimefixture.NewOutputs(32)}
			registry := runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": contextUsageFactory{driver: driver}})
			svc = service.NewWithOptions(meta, history, registry, service.Options{})
			defer shutdownContextUsage(t, svc, true)
			require.NoError(t, svc.Prepare(t.Context()))
			status := waitTokens(t, svc, ref, 100)
			require.Nil(t, status.ContextUsage)
			require.Equal(t, new(int64(5)), status.TokenUsage.CacheReadTokens)
			_, err := svc.StartRuntime(t.Context(), "agent")
			require.NoError(t, err)
			_, err = svc.ResumeSession(t.Context(), ref)
			require.NoError(t, err)
			cost := &agent.TotalsPayload{Scope: agent.UsageScopeSession, Coverage: agent.UsageCoverageNative, Cost: &agent.UsageCost{Amount: "0.25", Currency: "USD"}}
			require.NoError(t, driver.send(t, ref, usagePayload(nil, nil, cost), driver.currentSource()))
			require.NoError(t, driver.send(t, ref, usagePayload(nil, tokenTurn("b", 50), cost), driver.currentSource()))
			status = waitTokens(t, svc, ref, 150)
			require.Equal(t, new(int64(10)), status.TokenUsage.CacheReadTokens)
			require.Equal(t, new(int64(0)), status.TokenUsage.CacheWriteTokens)
			require.NoError(t, driver.send(t, ref, usagePayload(nil, tokenTurn("c", 40), tokenTotals(agent.UsageScopeSession, 180)), driver.currentSource()))
			require.Equal(t, &resource.TokenUsage{TotalTokens: 180}, waitTokens(t, svc, ref, 180).TokenUsage)
		})
	}
}

func TestTokenUsageRebind(t *testing.T) {
	meta, history := openContextUsageBackend(t, t.TempDir(), "sqlite")
	defer func() { require.NoError(t, history.Close()); require.NoError(t, meta.Close()) }()
	svc, driver, ref := newContextUsageService(t, meta, history)
	defer shutdownContextUsage(t, svc, true)
	send := func(usage events.UsageUpdate, count int64) resource.SessionStatus {
		t.Helper()
		require.NoError(t, driver.send(t, ref, usage, driver.currentSource()))
		return waitTokens(t, svc, ref, count)
	}
	resume := func() {
		t.Helper()
		_, err := svc.CloseSession(t.Context(), ref)
		require.NoError(t, err)
		_, err = svc.ResumeSession(t.Context(), ref)
		require.NoError(t, err)
	}
	old := driver.currentSource()
	send(usagePayload(nil, nil, tokenTotals(agent.UsageScopeAttachment, 2164)), 2164)
	resume()
	require.NoError(t, driver.send(t, ref, usagePayload(nil, tokenTurn("late", 1000), nil), old))
	send(usagePayload(nil, tokenTurn("fallback", 10), nil), 2174)
	claude := tokenTotals(agent.UsageScopeSession, 4587)
	claude.CacheReadTokens, claude.CacheWriteTokens = new(int64(1536)), new(int64(0))
	status := send(usagePayload(nil, tokenTurn("result", 2423), claude), 4587)
	require.Equal(t, &resource.TokenUsage{TotalTokens: 4587, CacheReadTokens: new(int64(1536)), CacheWriteTokens: new(int64(0))}, status.TokenUsage)
	resume()
	for _, count := range []int64{20, 50} {
		attachment := tokenTotals(agent.UsageScopeAttachment, count)
		attachment.CacheWriteTokens = new(int64(7))
		status = send(usagePayload(nil, nil, attachment), 4587+count)
		require.Nil(t, status.TokenUsage.CacheReadTokens)
		require.Equal(t, new(int64(7)), status.TokenUsage.CacheWriteTokens)
	}
	send(usagePayload(nil, nil, tokenTotals(agent.UsageScopeSession, 18612)), 18612)
	resume()
	codex := tokenTotals(agent.UsageScopeSession, 40681)
	codex.CacheReadTokens = new(int64(8704))
	status = send(usagePayload(nil, tokenTurn("codex", 22069), codex), 40681)
	require.Equal(t, &resource.TokenUsage{TotalTokens: 40681, CacheReadTokens: new(int64(8704))}, status.TokenUsage)
	send(usagePayload(nil, nil, tokenTotals(agent.UsageScopeSession, 501)), 501)
	resume()
	require.NoError(t, driver.send(t, ref, usagePayload(nil, nil, tokenTotals(agent.UsageScopeSession, 501)), driver.currentSource()))
	status = send(usagePayload(availableContext(553, time.Now().UTC()), nil, tokenTotals(agent.UsageScopeSession, 1054)), 1054)
	require.Equal(t, new(int64(553)), status.ContextUsage.UsedTokens)
	require.NoError(t, driver.send(t, ref, usagePayload(availableContext(0, time.Now().UTC()), tokenTurn("ignored", 99), tokenTotals(agent.UsageScopeAttachment, 99)), driver.currentSource()))
	current := waitContextUsage(t, svc, ref, func(value resource.ContextUsage) bool { return value.UsedTokens != nil && *value.UsedTokens == 0 })
	require.Equal(t, status.TokenUsage, current.Status.TokenUsage)
	send(usagePayload(nil, nil, tokenTotals(agent.UsageScopeSession, 0)), 0)
}
