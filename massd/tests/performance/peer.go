package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

type workload struct {
	Phase      int
	Rate       int
	EventBytes int
	Duration   time.Duration
}

func (w workload) count() int {
	return int(math.Ceil(w.Duration.Seconds() * float64(w.Rate)))
}

type generatorStats struct {
	Scheduled  int     `json:"scheduled"`
	Sent       int     `json:"sent"`
	EventsPerS float64 `json:"events_per_second"`
	ElapsedNS  int64   `json:"elapsed_ns"`
	MaxLateNS  int64   `json:"max_schedule_lag_ns"`
	Overran    bool    `json:"overran_target_window"`
}

type peerWriter struct {
	encoder *json.Encoder
	mu      sync.Mutex
}

func (w *peerWriter) write(frame any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.encoder.Encode(frame)
}

type protocolNotification struct {
	Method string         `json:"method"`
	Params map[string]any `json:"params"`
}

func (w *peerWriter) notify(method string, params map[string]any) error {
	return w.write(protocolNotification{Method: method, Params: params})
}

func (w *peerWriter) fact(thread, turn string, job workload, index int, padding string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	// Take this timestamp at the protocol boundary, before encoding. It needs
	// the same host clock as the Go client, but no shared memory or daemon clock.
	sent := time.Now()
	prefix := fmt.Sprintf("mass-perf:%d:%d:%d:", job.Phase, index, sent.UnixNano())
	return w.encoder.Encode(protocolNotification{
		Method: "item/completed",
		Params: map[string]any{
			"threadId": thread, "turnId": turn, "completedAtMs": sent.UnixMilli(),
			"item": map[string]any{
				"id": turn + "-fact-" + strconv.Itoa(index), "type": "agentMessage",
				"text": prefix + padding[:job.EventBytes-len(prefix)],
			},
		},
	})
}

func pace(ctx context.Context, writer *peerWriter, thread, turn string, job workload) (generatorStats, error) {
	stats := generatorStats{Scheduled: job.count()}
	padding := strings.Repeat("x", job.EventBytes)
	start := time.Now()
	for index := range stats.Scheduled {
		when := start.Add(time.Duration(float64(index) * float64(time.Second) / float64(job.Rate)))
		if err := waitUntil(ctx, when); err != nil {
			return stats, err
		}
		if err := writer.fact(thread, turn, job, index, padding); err != nil {
			return stats, err
		}
		stats.Sent++
		stats.MaxLateNS = max(stats.MaxLateNS, time.Since(when).Nanoseconds())
	}
	if err := waitUntil(ctx, start.Add(job.Duration)); err != nil {
		return stats, err
	}
	stats.ElapsedNS = time.Since(start).Nanoseconds()
	stats.Overran = time.Duration(stats.ElapsedNS)-job.Duration > max(job.Duration/10, 25*time.Millisecond)
	stats.EventsPerS = float64(stats.Sent) / time.Duration(stats.ElapsedNS).Seconds()
	return stats, nil
}

func waitUntil(ctx context.Context, when time.Time) error {
	if ahead := time.Until(when); ahead > 0 {
		timer := time.NewTimer(ahead)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
		}
	}
	return ctx.Err()
}

type peerRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		Cwd    string `json:"cwd"`
		Thread string `json:"threadId"`
		Input  []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"input"`
	} `json:"params"`
}

func servePeer(dir string) error {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println("codex-cli 0.133.0")
		return nil
	}
	pidPath := filepath.Join(dir, "peer.pid")
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		return err
	}
	dec := json.NewDecoder(os.Stdin)
	writer := &peerWriter{encoder: json.NewEncoder(os.Stdout)}
	threads := map[string]string{}
	for {
		var request peerRequest
		if err := dec.Decode(&request); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		respond := func(result any) error {
			return writer.write(map[string]any{"id": request.ID, "result": result})
		}
		var err error
		switch request.Method {
		case "initialize":
			err = respond(map[string]any{"userAgent": "mass-perf", "codexHome": dir, "platformFamily": "unix", "platformOs": "synthetic"})
		case "", "initialized":
			continue
		case "config/read":
			err = respond(testpeer.CodexConfigReadResult())
		case "thread/start":
			id := "peer-" + strconv.Itoa(len(threads)+1)
			threads[id] = request.Params.Cwd
			err = respond(map[string]any{
				"thread": threadInfo(id, request.Params.Cwd), "approvalPolicy": "on-request",
				"approvalsReviewer": "user", "cwd": request.Params.Cwd,
				"model": "synthetic", "modelProvider": "synthetic",
				"sandbox": map[string]any{"type": "workspaceWrite"},
			})
			if err == nil {
				err = writer.notify("thread/status/changed", map[string]any{"threadId": id, "status": map[string]any{"type": "idle"}})
			}
		case "thread/read":
			err = respond(map[string]any{"thread": threadInfo(request.Params.Thread, threads[request.Params.Thread])})
		case "thread/unsubscribe":
			err = respond(map[string]any{"status": "unsubscribed"})
			if err == nil {
				err = writer.notify("thread/closed", map[string]any{"threadId": request.Params.Thread})
			}
		case "turn/start":
			if _, ok := threads[request.Params.Thread]; !ok || len(request.Params.Input) != 1 || request.Params.Input[0].Type != "text" {
				return errors.New("expected one protocol workload for a known thread")
			}
			var job workload
			if err = json.Unmarshal([]byte(request.Params.Input[0].Text), &job); err != nil {
				return fmt.Errorf("decode workload: %w", err)
			}
			if job.Phase < 0 || job.Rate < 1 || job.EventBytes < minEventBytes || job.Duration <= 0 {
				return errors.New("invalid protocol workload")
			}
			thread := request.Params.Thread
			turn := turnKey(job.Phase, thread)
			err = respond(map[string]any{"turn": turnInfo(turn, "inProgress")})
			if err == nil {
				go runPeerTurn(writer, dir, thread, turn, job)
			}
		default:
			return fmt.Errorf("unexpected synthetic Codex method %q", request.Method)
		}
		if err != nil {
			return err
		}
	}
}

func threadInfo(id, cwd string) map[string]any {
	return map[string]any{
		"id": id, "sessionId": id, "turns": []any{}, "cliVersion": "synthetic", "createdAt": 1,
		"updatedAt": 1, "cwd": cwd, "ephemeral": false, "modelProvider": "synthetic",
		"preview": "", "projectId": nil, "source": "appServer", "status": map[string]any{"type": "idle"},
	}
}

func turnInfo(turn, status string) map[string]any {
	return map[string]any{"id": turn, "status": status, "items": []any{}}
}

func turnKey(phase int, thread string) string {
	return "phase-" + strconv.Itoa(phase) + "-" + thread
}

func runPeerTurn(writer *peerWriter, dir, thread, turn string, job workload) {
	err := writer.notify("turn/started", map[string]any{"threadId": thread, "turn": turnInfo(turn, "inProgress")})
	if err == nil {
		err = sendPeerFacts(writer, dir, thread, turn, job)
	}
	if err != nil {
		failPeer(dir, err)
	}
}

func sendPeerFacts(writer *peerWriter, dir, thread, turn string, job workload) error {
	stats, err := pace(context.Background(), writer, thread, turn, job)
	if err != nil {
		return err
	}
	report, err := json.Marshal(stats)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, turn+".json"), report, 0o600); err != nil {
		return err
	}
	return writer.notify("turn/completed", map[string]any{"threadId": thread, "turn": turnInfo(turn, "completed")})
}

func failPeer(dir string, err error) {
	_ = os.WriteFile(filepath.Join(dir, "peer-error"), []byte(err.Error()), 0o600)
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
