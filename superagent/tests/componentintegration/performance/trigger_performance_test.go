package performance_test

import (
	"debug/buildinfo"
	"encoding/json"
	"flag"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v4/host"
	osprocess "github.com/shirou/gopsutil/v4/process"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/testpeer/daemon"
	"github.com/zoumo/mass/superagent/internal/corefixture"
)

type dispatchPerfConfig struct {
	Warmup      time.Duration `json:"warmup_ns"`
	Duration    time.Duration `json:"phase_duration_ns"`
	Interval    time.Duration `json:"burst_interval_ns"`
	Concurrency int           `json:"base_concurrency"`
	EventBytes  int           `json:"event_text_bytes"`
}

var (
	runDispatchPerf = flag.Bool("perf-run", false, "run Trigger dispatch measurements")
	perfCore        = flag.String("core", "", "absolute release-built Superagent executable")
	perfReport      = flag.String("report", "", "path for the JSON measurement report")
	dispatchConfig  dispatchPerfConfig
)

func init() {
	flag.DurationVar(&dispatchConfig.Warmup, "warmup", time.Second, "warmup duration, zero skips warmup")
	flag.DurationVar(&dispatchConfig.Duration, "duration", 5*time.Second, "duration per measured phase")
	flag.DurationVar(&dispatchConfig.Interval, "interval", 100*time.Millisecond, "interval between request bursts")
	flag.IntVar(&dispatchConfig.Concurrency, "concurrency", 1, "concurrent requests per base burst")
	flag.IntVar(&dispatchConfig.EventBytes, "event-bytes", 4096, "UTF-8 bytes per Trigger message text")
}

type dispatchPerfReport struct {
	Config              dispatchPerfConfig `json:"config"`
	CoreSHA256          string             `json:"core_sha256"`
	CoreGoVersion       string             `json:"core_go_version"`
	CoreBuild           map[string]string  `json:"core_build"`
	OS                  string             `json:"os"`
	OSVersion           string             `json:"os_version"`
	Arch                string             `json:"arch"`
	LogicalCPUs         int                `json:"logical_cpus"`
	Phases              []*dispatchPhase   `json:"phases"`
	RejectedPeerBatches int64              `json:"rejected_peer_batches"`
	IsolationVerified   bool               `json:"isolation_verified"`
	RecoveryVerified    bool               `json:"recovery_verified"`
	CleanupVerified     bool               `json:"cleanup_verified"`
	Passed              bool               `json:"passed"`
}

type dispatchPhase struct {
	Name                 string          `json:"name"`
	Concurrency          int             `json:"concurrency"`
	OfferWindowNS        int64           `json:"offer_window_ns"`
	DelayedBursts        int             `json:"delayed_bursts"`
	Accepted             int             `json:"accepted"`
	AcceptedPerSecond    float64         `json:"accepted_per_second"`
	SettledInOfferWindow int             `json:"settled_in_offer_window"`
	SettledPerSecond     float64         `json:"settled_per_second_in_offer_window"`
	Settled              int             `json:"settled"`
	BacklogAtReadback    int             `json:"backlog_at_readback"`
	RejectedPeerBatches  int64           `json:"rejected_peer_batches_during_phase"`
	AdmissionLatencyNS   dispatchLatency `json:"admission_latency_ns"`
	SettlementLatencyNS  dispatchLatency `json:"settlement_latency_ns"`
	RSSBeforeBytes       uint64          `json:"core_rss_before_bytes"`
	RSSAfterBytes        uint64          `json:"core_rss_after_offering_bytes"`
	messages             []corefixture.PressureMessage
	start, end           time.Time
}

type dispatchLatency struct {
	P50 int64 `json:"p50"`
	P95 int64 `json:"p95"`
	P99 int64 `json:"p99"`
}

func TestTriggerDispatchPerformance(t *testing.T) {
	if !*runDispatchPerf {
		t.Skip("run mise run superagent:test:perf with a candidate executable")
	}
	cfg := dispatchConfig
	require.Positive(t, cfg.Interval)
	require.GreaterOrEqual(t, cfg.Duration, cfg.Interval)
	require.True(t, cfg.Warmup == 0 || cfg.Warmup >= cfg.Interval, "warmup must be zero or at least one interval")
	require.Positive(t, cfg.EventBytes)
	require.Positive(t, cfg.Concurrency)
	require.LessOrEqual(t, cfg.Concurrency, int(^uint(0)>>1)/4)

	digest, err := daemon.ExecutableSHA256(*perfCore)
	require.NoError(t, err)
	build, err := buildinfo.ReadFile(*perfCore)
	require.NoError(t, err)
	report := dispatchPerfReport{
		Config: cfg, CoreSHA256: digest, CoreGoVersion: build.GoVersion, CoreBuild: map[string]string{},
		OS: runtime.GOOS, Arch: runtime.GOARCH, LogicalCPUs: runtime.NumCPU(),
	}
	_, _, report.OSVersion, err = host.PlatformInformationWithContext(t.Context())
	require.NoError(t, err)
	for _, setting := range build.Settings {
		switch setting.Key {
		case "-race", "-tags", "-trimpath", "CGO_ENABLED", "GOARCH", "GOOS", "vcs.revision", "vcs.modified":
			report.CoreBuild[setting.Key] = setting.Value
		}
	}
	require.Equal(t, "true", report.CoreBuild["-trimpath"])
	require.NotEqual(t, "true", report.CoreBuild["-race"])
	require.NotContains(t, strings.Split(report.CoreBuild["-tags"], ","), "coretest")

	var test *corefixture.DispatchPressure
	t.Cleanup(func() {
		report.CleanupVerified = test != nil && test.Cleaned
		if test != nil {
			report.RejectedPeerBatches = test.Rejected.Load()
		}
		report.Passed = !t.Failed() && report.CleanupVerified && report.RecoveryVerified
		data, err := json.MarshalIndent(report, "", "  ")
		require.NoError(t, err)
		t.Logf("Trigger dispatch report\n%s", data)
		if *perfReport != "" {
			require.NoError(t, os.WriteFile(*perfReport, append(data, '\n'), 0o600))
		}
	})
	test = corefixture.NewDispatchPressure(t, *perfCore)
	pid := &osprocess.Process{Pid: int32(test.Process.Cmd.Process.Pid)}
	payload := strings.Repeat("x", cfg.EventBytes)
	offer := func(name string, duration time.Duration, concurrency int) *dispatchPhase {
		phase := &dispatchPhase{Name: name, Concurrency: concurrency}
		report.Phases = append(report.Phases, phase)
		phase.offer(test, payload, duration, cfg.Interval, pid)
		return phase
	}
	settle := func(phases ...*dispatchPhase) {
		groups := make([][]corefixture.PressureMessage, len(phases))
		for i, phase := range phases {
			groups[i] = phase.messages
		}
		test.VerifySettled(groups)
		for _, phase := range phases {
			phase.recordSettlement()
		}
	}
	if cfg.Warmup > 0 {
		settle(offer("warmup", cfg.Warmup, cfg.Concurrency))
	}
	settle(offer("steady", cfg.Duration, cfg.Concurrency))

	test.Pressured.Store(true)
	ramp := offer("pressure_step_1", cfg.Duration, 2*cfg.Concurrency)
	ramp.BacklogAtReadback = test.Backlog(ramp.messages)
	peak := offer("pressure_step_2", cfg.Duration, 4*cfg.Concurrency)
	peak.BacklogAtReadback = test.Backlog(ramp.messages, peak.messages)
	require.Greater(t, peak.BacklogAtReadback, ramp.BacklogAtReadback)
	test.CheckIndependent("performance-pressure-probe")
	report.IsolationVerified = true

	test.Pressured.Store(false)
	recovery := offer("downshift", cfg.Duration, cfg.Concurrency)
	settle(ramp, peak, recovery)
	report.RecoveryVerified = true
}

func (p *dispatchPhase) offer(test *corefixture.DispatchPressure, payload string, duration, interval time.Duration, pid *osprocess.Process) {
	test.T.Helper()
	readRSS := func() uint64 {
		info, err := pid.MemoryInfoWithContext(test.T.Context())
		require.NoError(test.T, err)
		require.Positive(test.T, info.RSS)
		return info.RSS
	}
	p.RSSBeforeBytes = readRSS()
	before := test.Rejected.Load()
	p.start = time.Now()
	for slot := range (duration-1)/interval + 1 {
		target := p.start.Add(slot * interval)
		if now := time.Now(); now.Before(target) {
			time.Sleep(target.Sub(now))
		} else if now.Sub(target) >= interval {
			p.DelayedBursts++
		}
		// Preserve the nominal window when the last burst finishes early.
		p.messages = append(p.messages, test.Burst(p.Name+"-"+strconv.Itoa(len(p.messages)), corefixture.PressureThread, payload, p.Concurrency)...)
		p.Accepted = len(p.messages)
	}
	if left := time.Until(p.start.Add(duration)); left > 0 {
		time.Sleep(left)
	}
	p.end = time.Now()
	p.OfferWindowNS = p.end.Sub(p.start).Nanoseconds()
	p.RejectedPeerBatches = test.Rejected.Load() - before
	p.AcceptedPerSecond = float64(p.Accepted) / p.end.Sub(p.start).Seconds()
	p.AdmissionLatencyNS = dispatchPercentiles(p.messages, func(m corefixture.PressureMessage) time.Duration { return m.Admitted.Sub(m.Started) })
	p.RSSAfterBytes = readRSS()
}

func (p *dispatchPhase) recordSettlement() {
	for _, message := range p.messages {
		if !message.Sent.After(p.end) {
			p.SettledInOfferWindow++
		}
	}
	p.Settled = len(p.messages)
	p.SettledPerSecond = float64(p.SettledInOfferWindow) / p.end.Sub(p.start).Seconds()
	p.SettlementLatencyNS = dispatchPercentiles(p.messages, func(m corefixture.PressureMessage) time.Duration { return m.Sent.Sub(m.Started) })
	p.messages = nil
}

func dispatchPercentiles(messages []corefixture.PressureMessage, latency func(corefixture.PressureMessage) time.Duration) dispatchLatency {
	values := make([]int64, len(messages))
	for i, message := range messages {
		values[i] = latency(message).Nanoseconds()
	}
	slices.Sort(values)
	at := func(percent int) int64 {
		return values[(len(values)*percent+99)/100-1]
	}
	return dispatchLatency{P50: at(50), P95: at(95), P99: at(99)}
}
