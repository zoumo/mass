package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/process"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer/daemon"
)

type phase struct {
	Name     string        `json:"name"`
	Rate     int           `json:"offered_events_per_second_per_session"`
	Duration time.Duration `json:"target_duration_ns"`
	Slow     bool          `json:"holds_slow_observer,omitempty"`
}

type phaseResult struct {
	Phase           phase           `json:"phase"`
	Generator       generatorStats  `json:"generator"`
	InputsAccepted  int             `json:"inputs_accepted"`
	TurnsCompleted  int             `json:"turns_completed"`
	Observed        int             `json:"observed_events"`
	ObservedPerS    float64         `json:"observed_events_per_second"`
	HistoryVerified int             `json:"verified_persisted_events"`
	InputLatency    percentiles     `json:"session_prompt_latency"`
	QueryLatency    percentiles     `json:"session_get_latency"`
	EventLatency    percentiles     `json:"peer_to_observer_latency"`
	Errors          int             `json:"errors"`
	Timeouts        int             `json:"timeouts"`
	Sessions        []sessionResult `json:"sessions"`
	Samples         []sample        `json:"samples"`
}

type sessionResult struct {
	Thread    string         `json:"native_session"`
	Accepted  bool           `json:"input_accepted"`
	Completed bool           `json:"turn_completed"`
	Observed  int            `json:"observed_events"`
	Error     string         `json:"error,omitempty"`
	Generator generatorStats `json:"generator"`
	eventIDs  []string
	resultErr error
}

type session struct {
	ref   resource.SessionRef
	watch *client.Subscription
}

type fixture struct {
	cfg      config
	dir      string
	url      string
	client   *client.Client
	process  *process.Process
	sessions []session
}

func phases(cfg config) []phase {
	var result []phase
	if cfg.Warmup != 0 {
		result = append(result, phase{Name: "warmup", Rate: cfg.Rate, Duration: cfg.Warmup})
	}
	if cfg.Mode == "steady" {
		for n := range cfg.Repeat {
			result = append(result, phase{
				Name: "steady-" + strconv.Itoa(n+1), Rate: cfg.Rate, Duration: cfg.Duration,
				Slow: cfg.SlowSubscriber && n == cfg.Repeat-1,
			})
		}
	} else {
		result = append(result, phase{Name: "pre-pressure", Rate: cfg.Rate, Duration: cfg.Duration})
		for n, rate := range cfg.StepRates {
			result = append(result, phase{
				Name: "stress-" + strconv.Itoa(n+1), Rate: rate, Duration: cfg.Duration,
				Slow: cfg.SlowSubscriber && n == len(cfg.StepRates)-1,
			})
		}
	}
	if cfg.Mode == "stress" || cfg.SlowSubscriber {
		result = append(result, phase{Name: "recovery", Rate: cfg.Rate, Duration: cfg.Duration})
	}
	return result
}

func run(ctx context.Context, cfg config) (value report, resultErr error) {
	value.Config = cfg
	value.Overload.Outcome = "disabled"
	if cfg.SlowSubscriber {
		value.Overload.Outcome = "not_executed"
	}
	var err error
	value.Candidate, err = inspectCandidate(cfg.Candidate)
	if err != nil {
		return value, err
	}
	dir, err := os.MkdirTemp(cfg.Scratch, "massd-perf-")
	if err != nil {
		return value, err
	}
	defer func() { resultErr = errors.Join(resultErr, os.RemoveAll(dir)) }()
	dir, err = filepath.Abs(dir)
	if err != nil {
		return value, err
	}
	value.Environment, err = collectEnvironment(ctx, dir)
	if err != nil {
		return value, fmt.Errorf("record test environment: %w", err)
	}
	value.Calibration, err = calibrate(ctx, cfg)
	if err != nil {
		return value, fmt.Errorf("calibrate controlled peer: %w", err)
	}
	readyCtx, cancel := context.WithTimeout(ctx, cfg.RPCTimeout)
	environment := []string{"HOME=" + dir, "TMPDIR=" + dir, "PATH=/usr/bin:/bin"}
	massd, err := daemon.Start(readyCtx, cfg.Candidate, dir, environment,
		[]byte("metaStore:\n  backend: "+cfg.MetaStore+"\n"),
		"--write-timeout", cfg.WriteTimeout.String(), "--session-idle-timeout", "0")
	cancel()
	if massd != nil {
		defer func() {
			var stopErr error
			value.Cleanup, stopErr = massd.Stop()
			var peerErr error
			value.PeerGone, peerErr = peerGone(dir)
			if message, readErr := os.ReadFile(filepath.Join(dir, "peer-error")); readErr == nil {
				value.PeerError = string(message)
			}
			resultErr = errors.Join(resultErr, stopErr, peerErr)
		}()
	}
	if err != nil {
		return value, err
	}

	c, err := client.New(massd.URL, "", client.Options{
		WriteTimeout: cfg.RPCTimeout, SubscriptionQueueCapacity: 1024,
	})
	if err != nil {
		return value, err
	}
	defer func() { resultErr = errors.Join(resultErr, c.Close()) }()
	ownedProcess := &process.Process{Pid: int32(massd.PID())}
	f := fixture{cfg: cfg, dir: dir, url: massd.URL, client: c, process: ownedProcess}
	if err := f.openSessions(ctx); err != nil {
		return value, err
	}
	if err := f.exercise(ctx, &value); err != nil {
		return value, err
	}
	digest, err := daemon.ExecutableSHA256(cfg.Candidate)
	if err != nil {
		return value, err
	}
	if digest != value.Candidate.SHA256 {
		return value, errors.New("candidate changed during the run")
	}
	return value, nil
}

func peerGone(dir string) (bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, "peer.pid"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil // No tracked peer startup was observed.
	}
	if err != nil {
		return false, err
	}
	pid, err := strconv.ParseInt(string(data), 10, 32)
	if err != nil || pid <= 0 {
		return false, errors.New("invalid owned peer process ID")
	}
	exists, err := process.PidExists(int32(pid))
	if err != nil {
		return false, err
	}
	if exists {
		return false, errors.New("owned peer process remains after massd exit")
	}
	return true, nil
}

func (f *fixture) openSessions(ctx context.Context) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	r := resource.Runtime{
		Metadata: resource.Metadata{Name: "load"},
		Spec: resource.RuntimeSpec{
			Type: "codex", PermissionPreset: agent.PermissionPresetManualReview,
			Config: runtime.Config{"launch": map[string]any{
				"executable": executable, "env": testpeer.RuntimeEnv(map[string]string{
					"HOME": f.dir, "CODEX_HOME": f.dir, "PATH": "/usr/bin:/bin", peerEnvironment: f.dir,
				}),
			}},
		},
	}
	runtimeCtx, cancel := context.WithTimeout(ctx, f.cfg.RPCTimeout)
	err = f.client.CreateRuntime(runtimeCtx, r, nil)
	cancel()
	if err != nil {
		return fmt.Errorf("create controlled runtime: %w", err)
	}
	for index := range f.cfg.Sessions {
		s, err := f.openSession(ctx, index)
		if err != nil {
			return err
		}
		f.sessions = append(f.sessions, s)
	}
	return nil
}

func (f *fixture) openSession(parent context.Context, index int) (session, error) {
	ctx, cancel := context.WithTimeout(parent, f.cfg.RPCTimeout)
	defer cancel()
	name := "peer-" + strconv.Itoa(index+1)
	var created resource.Session
	err := f.client.CreateSession(ctx, resource.Session{
		Metadata: resource.Metadata{Namespace: "performance", Name: name},
		Spec:     resource.SessionSpec{RuntimeRef: "load", SessionSpec: runtime.SessionSpec{Cwd: f.dir}},
	}, &created)
	if err != nil {
		return session{}, fmt.Errorf("create Session %s: %w", name, err)
	}
	ref := resource.SessionRef{SessionID: created.Status.SessionID}
	if ref.SessionID != name {
		return session{}, fmt.Errorf("expected authored native Session identity %s, observed %s", name, ref.SessionID)
	}
	for {
		var current resource.Session
		if err := f.client.GetSession(ctx, ref, &current); err != nil {
			return session{}, fmt.Errorf("wait for Session %s: %w", name, err)
		}
		if current.Status.State == events.Idle {
			break
		}
		if err := waitUntil(ctx, time.Now().Add(10*time.Millisecond)); err != nil {
			return session{}, fmt.Errorf("wait for Session %s: %w", name, err)
		}
	}
	watch, err := f.client.Subscribe(ctx, ref)
	if err != nil {
		return session{}, fmt.Errorf("subscribe to Session %s: %w", name, err)
	}
	return session{ref: ref, watch: watch}, nil
}

func (f *fixture) exercise(ctx context.Context, value *report) error {
	var slowErr error
	for index, stage := range phases(f.cfg) {
		result, slow, phaseErr := f.runPhase(ctx, index, stage)
		value.Phases = append(value.Phases, result)
		if stage.Slow {
			value.Overload = slow
			slowErr = phaseErr
		} else if phaseErr != nil {
			return errors.Join(slowErr, fmt.Errorf("%s: %w", stage.Name, phaseErr))
		}
		if stage.Name == "recovery" {
			value.Overload.RecoveryWorkCompleted = result.TurnsCompleted
		}
	}
	historyErr := f.verifyHistory(ctx, value)
	if value.Calibration.Overran || value.Calibration.Sent != value.Calibration.Scheduled {
		return errors.Join(slowErr, historyErr, errors.New("generator calibration did not sustain the offered schedule"))
	}
	return errors.Join(slowErr, historyErr)
}

func (f *fixture) runPhase(parent context.Context, index int, stage phase) (phaseResult, slowResult, error) {
	result := phaseResult{Phase: stage, Sessions: make([]sessionResult, len(f.sessions))}
	slow := slowResult{Outcome: "not_executed"}
	var watch *slowWatch
	if stage.Slow {
		setupCtx, cancel := context.WithTimeout(parent, f.cfg.RPCTimeout)
		var err error
		watch, err = openSlowWatch(setupCtx, f.url, f.sessions[0].ref)
		cancel()
		if err != nil {
			return result, slow, fmt.Errorf("open slow subscriber: %w", err)
		}
		defer watch.conn.Close()
	}

	ctx, cancel := context.WithTimeout(parent, stage.Duration+f.cfg.RPCTimeout)
	defer cancel()
	job := workload{Phase: index, Rate: stage.Rate, EventBytes: f.cfg.EventBytes, Duration: stage.Duration}
	metrics := &latencyMetrics{}
	started := time.Now()
	monitorCtx, stopMonitor := context.WithCancel(ctx)
	monitored := make(chan monitorResult, 1)
	go func() { monitored <- f.monitor(monitorCtx, metrics, started) }()
	finished := make(chan int, len(f.sessions))
	for n, s := range f.sessions {
		go func() {
			result.Sessions[n] = f.runTurn(ctx, s, job, metrics)
			finished <- n
		}()
	}
	for range f.sessions {
		<-finished
	}
	elapsed := time.Since(started)
	stopMonitor()
	monitoring := <-monitored
	monitoring.Samples = append(monitoring.Samples, sampleProcess(parent, f.process, started))
	result.Samples = monitoring.Samples
	result.Samples[len(result.Samples)-1].WindowEvents = metrics.finishWindow()
	result.Errors = monitoring.Errors
	result.Timeouts = monitoring.Timeouts
	result.InputLatency = metrics.input.summarize()
	result.QueryLatency = metrics.query.summarize()
	result.EventLatency = metrics.event.summarize()
	var errs []error
	for n, s := range result.Sessions {
		result.Generator.accumulate(s.Generator)
		result.Observed += s.Observed
		if s.Accepted {
			result.InputsAccepted++
		}
		if s.Completed {
			result.TurnsCompleted++
		}
		if s.resultErr != nil {
			result.Errors++
			if isTimeout(s.resultErr) {
				result.Timeouts++
			}
			errs = append(errs, fmt.Errorf("session %s: %w", s.Thread, s.resultErr))
		}
		if stage.Slow && n > 0 && s.Completed {
			slow.IndependentSessionsDuringPeak++
		}
	}
	result.Generator.Scheduled = job.count() * len(f.sessions)
	result.Generator.finish(elapsed)
	result.ObservedPerS = float64(result.Observed) / elapsed.Seconds()
	var slowErr error
	if stage.Slow {
		readCtx, cancelRead := context.WithTimeout(parent, f.cfg.RPCTimeout)
		progress := slow.IndependentSessionsDuringPeak
		slow, slowErr = watch.readTermination(readCtx)
		cancelRead()
		slow.IndependentSessionsDuringPeak = progress
		if progress == 0 {
			slowErr = errors.Join(slowErr, errors.New("no independent Session completed while the slow subscriber was paused"))
		}
	}
	return result, slow, errors.Join(errors.Join(errs...), slowErr)
}

type monitorResult struct {
	Samples  []sample
	Errors   int
	Timeouts int
}

func (f *fixture) monitor(ctx context.Context, metrics *latencyMetrics, started time.Time) monitorResult {
	result := monitorResult{Samples: []sample{sampleProcess(ctx, f.process, started)}}
	tick := time.NewTicker(f.cfg.SampleInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return result
		case <-tick.C:
			reading := sampleProcess(ctx, f.process, started)
			reading.WindowEvents = metrics.finishWindow()
			queryStart := time.Now()
			err := f.getForSample(ctx)
			if ctx.Err() != nil {
				return result
			}
			if err != nil {
				result.Errors++
				if isTimeout(err) {
					result.Timeouts++
				}
				reading.Errors = append(reading.Errors, "session/get: "+err.Error())
			} else {
				duration := time.Since(queryStart)
				metrics.query.add(duration)
				reading.QueryNS = duration.Nanoseconds()
			}
			result.Samples = append(result.Samples, reading)
		}
	}
}

func (f *fixture) getForSample(parent context.Context) error {
	ctx, cancel := context.WithTimeout(parent, f.cfg.RPCTimeout)
	defer cancel()
	var queried resource.Session
	return f.client.GetSession(ctx, f.sessions[len(f.sessions)-1].ref, &queried)
}

func isTimeout(err error) bool {
	var network net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &network) && network.Timeout())
}

func (f *fixture) runTurn(ctx context.Context, s session, job workload, metrics *latencyMetrics) (result sessionResult) {
	result.Thread = s.ref.SessionID
	turn := turnKey(job.Phase, result.Thread)
	err := f.turn(ctx, s, job, turn, metrics, &result)
	data, readErr := os.ReadFile(filepath.Join(f.dir, turn+".json"))
	if readErr == nil {
		readErr = json.Unmarshal(data, &result.Generator)
	}
	result.resultErr = errors.Join(err, readErr)
	if result.resultErr != nil {
		result.Error = result.resultErr.Error()
	}
	return result
}

func (f *fixture) turn(ctx context.Context, s session, job workload, turn string, metrics *latencyMetrics, result *sessionResult) error {
	input, err := json.Marshal(job)
	if err != nil {
		return err
	}
	var receipt runtime.InputReceipt
	rpcCtx, cancel := context.WithTimeout(ctx, f.cfg.RPCTimeout)
	start := time.Now()
	err = f.client.SendPrompt(rpcCtx, s.ref, (runtime.Input{Content: []events.ContentBlock{events.Text(string(input))}}).WithID(), &receipt)
	cancel()
	if err != nil {
		return fmt.Errorf("session/prompt: %w", err)
	}
	metrics.trackInput(time.Since(start))
	if receipt.Result != agent.InputApplied || receipt.Submission != turn ||
		receipt.Acceptance.NativeAccepted == nil || !*receipt.Acceptance.NativeAccepted {
		return fmt.Errorf("invalid receipt for new work %s: %+v", turn, receipt)
	}
	result.Accepted = true
	result.eventIDs = make([]string, job.count())
	for {
		event, err := s.watch.Next(ctx)
		if err != nil {
			return fmt.Errorf("wait for completion of %s: %w", turn, err)
		}
		switch payload := event.Payload().(type) {
		case events.AgentMessage:
			id, err := readFact(payload, job.EventBytes)
			if err != nil {
				return err
			}
			if id.phase != job.Phase || id.index < 0 || id.index >= len(result.eventIDs) || result.eventIDs[id.index] != "" {
				return fmt.Errorf("unexpected or duplicate live fact for %s: position %d:%d", turn, id.phase, id.index)
			}
			result.eventIDs[id.index] = event.EventID
			result.Observed++
			metrics.trackEvent(time.Since(id.sent))
		case events.StateUpdate:
			if payload.State == events.Idle && result.Observed == len(result.eventIDs) {
				result.Completed = true
				return nil
			}
		case events.SessionError:
			return fmt.Errorf("session error during %s: %s", turn, payload.Reason)
		}
	}
}

type fact struct {
	phase int
	index int
	sent  time.Time
}

func readFact(message events.AgentMessage, eventBytes int) (fact, error) {
	if len(message.Content) != 1 || message.Content[0].Text == nil {
		return fact{}, errors.New("expected one synthetic text fact")
	}
	text := message.Content[0].Text.Text
	if len(text) != eventBytes || !strings.HasPrefix(text, "mass-perf:") {
		return fact{}, errors.New("unexpected fact size or prefix")
	}
	values := strings.SplitN(text, ":", 5)
	if len(values) != 5 || strings.Trim(values[4], "x") != "" {
		return fact{}, errors.New("malformed synthetic fact")
	}
	phase, phaseErr := strconv.Atoi(values[1])
	index, indexErr := strconv.Atoi(values[2])
	nanos, timeErr := strconv.ParseInt(values[3], 10, 64)
	if err := errors.Join(phaseErr, indexErr, timeErr); err != nil {
		return fact{}, err
	}
	return fact{phase: phase, index: index, sent: time.Unix(0, nanos)}, nil
}

func (f *fixture) verifyHistory(ctx context.Context, value *report) error {
	for index, s := range f.sessions {
		if err := f.verifySessionHistory(ctx, s, value, index); err != nil {
			return fmt.Errorf("history of %s: %w", s.ref.SessionID, err)
		}
	}
	for _, p := range value.Phases {
		if p.HistoryVerified != p.Observed || p.HistoryVerified != p.Generator.Sent {
			return fmt.Errorf("%s: native sends, live facts and verified historical facts disagree", p.Phase.Name)
		}
	}
	return nil
}

func (f *fixture) verifySessionHistory(ctx context.Context, s session, value *report, sessionIndex int) error {
	query := store.HistoryQuery{Types: []string{string(agent.EventAgentMessage)}, Limit: 32}
	for {
		page, err := f.historyPage(ctx, s.ref, query)
		if err != nil {
			return err
		}
		for _, event := range page.Events {
			payload, ok := event.Payload().(events.AgentMessage)
			if !ok {
				return errors.New("unexpected non-Agent event in filtered history")
			}
			id, err := readFact(payload, f.cfg.EventBytes)
			if err != nil {
				return err
			}
			if id.phase < 0 || id.phase >= len(value.Phases) {
				return fmt.Errorf("unexpected historical phase %d", id.phase)
			}
			phase := &value.Phases[id.phase]
			ids := phase.Sessions[sessionIndex].eventIDs
			if id.index < 0 || id.index >= len(ids) || event.EventID == "" || ids[id.index] != event.EventID {
				return fmt.Errorf("duplicate or unobserved historical event for phase %d, fact %d", id.phase, id.index)
			}
			ids[id.index] = ""
			phase.HistoryVerified++
		}
		if page.Next == "" {
			return nil
		}
		if page.Next == query.After {
			return errors.New("history cursor did not advance")
		}
		query.After = page.Next
	}
}

func (f *fixture) historyPage(parent context.Context, ref resource.SessionRef, query store.HistoryQuery) (store.HistoryPage, error) {
	ctx, cancel := context.WithTimeout(parent, f.cfg.RPCTimeout)
	defer cancel()
	var page store.HistoryPage
	err := f.client.History(ctx, ref, query, &page)
	return page, err
}
