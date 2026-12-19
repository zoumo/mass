// This command measures a candidate massd and also implements its synthetic
// Codex peer. It runs only through the explicit acceptance task.
package main

import (
	"context"
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer/daemon"
)

const (
	peerEnvironment = "MASSD_PERF_PEER_ROOT"
	minEventBytes   = 96
)

type config struct {
	Candidate      string        `json:"candidate"`
	Mode           string        `json:"mode"`
	MetaStore      string        `json:"meta_store"`
	Sessions       int           `json:"sessions"`
	Rate           int           `json:"events_per_second_per_session"`
	EventBytes     int           `json:"event_text_bytes"`
	Warmup         time.Duration `json:"warmup_ns"`
	Duration       time.Duration `json:"duration_ns"`
	Repeat         int           `json:"repeat"`
	StepRates      []int         `json:"stress_step_rates_per_session,omitempty"`
	SlowSubscriber bool          `json:"slow_subscriber"`
	WriteTimeout   time.Duration `json:"daemon_write_timeout_ns"`
	RPCTimeout     time.Duration `json:"rpc_timeout_ns"`
	SampleInterval time.Duration `json:"sample_interval_ns"`
	Scratch        string        `json:"-"`
}

type candidateBuild struct {
	SHA256    string            `json:"sha256"`
	GoVersion string            `json:"go_version"`
	Settings  map[string]string `json:"settings"`
}

type report struct {
	Config      config         `json:"config"`
	Candidate   candidateBuild `json:"candidate"`
	Environment environment    `json:"environment"`
	Calibration generatorStats `json:"calibration"`
	Phases      []phaseResult  `json:"phases,omitempty"`
	Overload    slowResult     `json:"slow_subscriber_result"`
	Cleanup     daemon.Cleanup `json:"daemon_cleanup"`
	PeerGone    bool           `json:"owned_peer_gone"`
	Error       string         `json:"error,omitempty"`
	PeerError   string         `json:"peer_error,omitempty"`
}

func main() {
	if dir := os.Getenv(peerEnvironment); dir != "" {
		if err := servePeer(dir); err != nil {
			failPeer(dir, err)
		}
		return
	}
	options, err := parseConfig(os.Args[1:])
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	value, runErr := run(ctx, options)
	stop()
	if runErr != nil {
		value.Error = runErr.Error()
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if runErr != nil {
		os.Exit(1)
	}
}

func parseConfig(args []string) (config, error) {
	var cfg config
	var stepRates, slow string
	flags := flag.NewFlagSet("massd:test:perf", flag.ContinueOnError)
	flags.StringVar(&cfg.Candidate, "massd", "", "absolute release-built massd executable")
	flags.StringVar(&cfg.Mode, "mode", "steady", "steady or stress")
	flags.StringVar(&cfg.MetaStore, "meta-store", "sqlite", "sqlite or file metadata store")
	flags.IntVar(&cfg.Sessions, "sessions", 3, "number of concurrent active Sessions")
	flags.IntVar(&cfg.Rate, "rate", 10, "offered Agent events per second per Session")
	flags.IntVar(&cfg.EventBytes, "event-bytes", 8192, "UTF-8 bytes per Agent fact's text")
	flags.DurationVar(&cfg.Warmup, "warmup", 2*time.Second, "warmup duration, zero skips warmup")
	flags.DurationVar(&cfg.Duration, "duration", 6*time.Second, "duration of each measured phase")
	flags.IntVar(&cfg.Repeat, "repeat", 2, "number of identical measured steady phases")
	flags.StringVar(&stepRates, "step-rates", "16,22", "comma-separated stress rates per Session, strictly increasing above -rate")
	flags.StringVar(&slow, "slow-subscriber", "auto", "auto (stress), on, or off")
	flags.DurationVar(&cfg.WriteTimeout, "write-timeout", 500*time.Millisecond, "candidate WebSocket write deadline")
	flags.DurationVar(&cfg.RPCTimeout, "rpc-timeout", 10*time.Second, "deadline per RPC and for draining a phase")
	flags.DurationVar(&cfg.SampleInterval, "sample-interval", time.Second, "interval for latency and process samples")
	flags.StringVar(&cfg.Scratch, "scratch", "", "existing parent directory for private temporary data")
	if err := flags.Parse(args); err != nil {
		return cfg, err
	}
	if flags.NArg() != 0 || cfg.Candidate == "" {
		return cfg, errors.New("provide -massd with an absolute executable path and no positional arguments")
	}
	if cfg.Mode != "steady" && cfg.Mode != "stress" {
		return cfg, errors.New("-mode must be steady or stress")
	}
	if cfg.MetaStore != "sqlite" && cfg.MetaStore != "file" {
		return cfg, errors.New("-meta-store must be sqlite or file")
	}
	if cfg.Sessions <= 0 || cfg.Rate <= 0 || cfg.EventBytes < minEventBytes || cfg.Repeat <= 0 {
		return cfg, fmt.Errorf("sessions, rate and repeat must be positive and event-bytes must be at least %d", minEventBytes)
	}
	if cfg.Warmup < 0 || cfg.Duration <= 0 || cfg.WriteTimeout <= 0 || cfg.RPCTimeout <= 0 || cfg.SampleInterval <= 0 {
		return cfg, errors.New("durations must be positive, except warmup may be zero")
	}
	switch slow {
	case "auto":
		cfg.SlowSubscriber = cfg.Mode == "stress"
	case "on":
		cfg.SlowSubscriber = true
	case "off":
	default:
		return cfg, errors.New("-slow-subscriber must be auto, on, or off")
	}
	if cfg.SlowSubscriber && cfg.Sessions < 2 {
		return cfg, errors.New("slow-subscriber verification needs at least two independent Sessions")
	}
	maxRate := cfg.Rate
	if cfg.Mode == "stress" {
		for value := range strings.SplitSeq(stepRates, ",") {
			rate, err := strconv.Atoi(value)
			if err != nil || rate <= maxRate {
				return cfg, errors.New("stress -step-rates must be strictly increasing integers above -rate")
			}
			cfg.StepRates = append(cfg.StepRates, rate)
			maxRate = rate
		}
	}
	// The schedule uses integral nanoseconds and event positions.
	if maxRate > int(time.Second) ||
		float64(max(cfg.Duration, cfg.Warmup).Seconds())*float64(maxRate)*float64(cfg.Sessions) >= float64(math.MaxInt) ||
		max(cfg.Duration, cfg.Warmup) > time.Duration(math.MaxInt64)-cfg.RPCTimeout {
		return cfg, errors.New("event schedule exceeds the supported duration, rate, or event count")
	}
	return cfg, nil
}

func inspectCandidate(path string) (candidateBuild, error) {
	digest, err := daemon.ExecutableSHA256(path)
	if err != nil {
		return candidateBuild{}, err
	}
	info, err := buildinfo.ReadFile(path)
	if err != nil {
		return candidateBuild{}, fmt.Errorf("read candidate Go build information: %w", err)
	}
	build := candidateBuild{SHA256: digest, GoVersion: info.GoVersion, Settings: map[string]string{}}
	for _, setting := range info.Settings {
		switch setting.Key {
		case "GOOS", "GOARCH", "CGO_ENABLED", "-race", "-trimpath", "vcs.revision", "vcs.modified":
			build.Settings[setting.Key] = setting.Value
		}
	}
	if build.Settings["-race"] == "true" || build.Settings["-trimpath"] != "true" {
		return build, errors.New("candidate must use the release -trimpath build without -race")
	}
	return build, nil
}
