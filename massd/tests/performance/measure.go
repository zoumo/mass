package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/process"
)

// Logarithmic buckets bound measurement memory during long runs. A reported
// percentile is its bucket's inclusive upper bound (about 8% resolution).
type latencyHistogram [600]uint64

const bucketBase = 1.08

type percentiles struct {
	Count uint64 `json:"count"`
	P50NS int64  `json:"p50_ns,omitempty"`
	P95NS int64  `json:"p95_ns,omitempty"`
	P99NS int64  `json:"p99_ns,omitempty"`
}

func (h *latencyHistogram) add(value time.Duration) {
	index := int(math.Ceil(math.Log(float64(max(1, value.Nanoseconds()))) / math.Log(bucketBase)))
	h[index]++
}

func (h *latencyHistogram) summarize() percentiles {
	var stats percentiles
	for _, count := range h {
		stats.Count += count
	}
	if stats.Count == 0 {
		return stats
	}
	var seen uint64
	for index, count := range h {
		seen += count
		if stats.P50NS == 0 && float64(seen) >= float64(stats.Count)*0.50 {
			stats.P50NS = int64(math.Ceil(math.Pow(bucketBase, float64(index))))
		}
		if stats.P95NS == 0 && float64(seen) >= float64(stats.Count)*0.95 {
			stats.P95NS = int64(math.Ceil(math.Pow(bucketBase, float64(index))))
		}
		if float64(seen) >= float64(stats.Count)*0.99 {
			stats.P99NS = int64(math.Ceil(math.Pow(bucketBase, float64(index))))
			return stats
		}
	}
	return stats
}

type latencyMetrics struct {
	mu                               sync.Mutex
	input, query, event, windowEvent latencyHistogram
}

func (m *latencyMetrics) trackInput(value time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.input.add(value)
}

func (m *latencyMetrics) trackEvent(value time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.event.add(value)
	m.windowEvent.add(value)
}

func (m *latencyMetrics) finishWindow() percentiles {
	m.mu.Lock()
	defer m.mu.Unlock()
	stats := m.windowEvent.summarize()
	m.windowEvent = latencyHistogram{}
	return stats
}

type environment struct {
	OS          string `json:"os"`
	Arch        string `json:"arch"`
	Platform    string `json:"platform"`
	OSVersion   string `json:"os_version"`
	CPUs        int    `json:"logical_cpu_count"`
	CPU         string `json:"cpu_model"`
	Filesystem  string `json:"filesystem"`
	GeneratorGo string `json:"generator_go_version"`
}

func collectEnvironment(ctx context.Context, dir string) (environment, error) {
	env := environment{OS: runtime.GOOS, Arch: runtime.GOARCH, CPUs: runtime.NumCPU(), GeneratorGo: runtime.Version()}
	platform, _, version, platformErr := host.PlatformInformationWithContext(ctx)
	env.Platform, env.OSVersion = platform, version
	info, cpuErr := cpu.InfoWithContext(ctx)
	if len(info) > 0 {
		env.CPU = info[0].ModelName
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return env, err
	}
	partitions, diskErr := disk.PartitionsWithContext(ctx, true)
	var longestMatch int
	for _, partition := range partitions {
		path, err := filepath.Rel(partition.Mountpoint, realDir)
		if err == nil && path != ".." && !strings.HasPrefix(path, "../") && len(partition.Mountpoint) > longestMatch {
			env.Filesystem, longestMatch = partition.Fstype, len(partition.Mountpoint)
		}
	}
	if env.Filesystem == "" {
		diskErr = errors.Join(diskErr, errors.New("could not identify test data filesystem"))
	}
	return env, errors.Join(platformErr, cpuErr, diskErr)
}

type sample struct {
	ElapsedNS    int64       `json:"elapsed_ns"`
	CPUSeconds   *float64    `json:"cpu_seconds,omitempty"`
	RSSBytes     *uint64     `json:"rss_bytes,omitempty"`
	FDs          *int32      `json:"fds,omitempty"`
	QueryNS      int64       `json:"session_get_ns,omitempty"`
	WindowEvents percentiles `json:"window_event_latency"`
	Errors       []string    `json:"errors,omitempty"`
}

func sampleProcess(ctx context.Context, p *process.Process, started time.Time) sample {
	value := sample{ElapsedNS: time.Since(started).Nanoseconds()}
	cpuTime, err := p.TimesWithContext(ctx)
	if err != nil {
		value.Errors = append(value.Errors, "cpu: "+err.Error())
	} else {
		seconds := cpuTime.User + cpuTime.System
		value.CPUSeconds = &seconds
	}
	memory, err := p.MemoryInfoWithContext(ctx)
	if err != nil {
		value.Errors = append(value.Errors, "rss: "+err.Error())
	} else {
		value.RSSBytes = &memory.RSS
	}
	count, err := p.NumFDsWithContext(ctx)
	if err != nil {
		value.Errors = append(value.Errors, "fds: "+err.Error())
	} else {
		value.FDs = &count
	}
	return value
}

func calibrate(ctx context.Context, cfg config) (generatorStats, error) {
	reader, writer := io.Pipe()
	defer reader.Close()
	go func() { _, _ = io.Copy(io.Discard, reader) }()
	defer writer.Close()
	stream := &peerWriter{encoder: json.NewEncoder(writer)}
	job := workload{Phase: 0, Rate: cfg.Rate, EventBytes: cfg.EventBytes, Duration: time.Second}
	if len(cfg.StepRates) > 0 {
		job.Rate = cfg.StepRates[len(cfg.StepRates)-1]
	}
	type calibrationResult struct {
		stats generatorStats
		err   error
	}
	finished := make(chan calibrationResult, cfg.Sessions)
	started := time.Now()
	for index := range cfg.Sessions {
		go func() {
			thread := turnKey(index, "calibrate")
			stats, err := pace(ctx, stream, thread, thread, job)
			finished <- calibrationResult{stats: stats, err: err}
		}()
	}
	var result generatorStats
	var errs []error
	for range cfg.Sessions {
		worker := <-finished
		result.accumulate(worker.stats)
		errs = append(errs, worker.err)
	}
	result.finish(time.Since(started))
	return result, errors.Join(errs...)
}

func (s *generatorStats) accumulate(other generatorStats) {
	s.Scheduled += other.Scheduled
	s.Sent += other.Sent
	s.MaxLateNS = max(s.MaxLateNS, other.MaxLateNS)
	s.Overran = s.Overran || other.Overran
}

func (s *generatorStats) finish(elapsed time.Duration) {
	s.ElapsedNS = elapsed.Nanoseconds()
	s.EventsPerS = float64(s.Sent) / elapsed.Seconds()
}
