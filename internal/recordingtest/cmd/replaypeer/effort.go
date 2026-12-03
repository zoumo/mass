package main

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/zoumo/agent-sdk-go/replay"

	"github.com/zoumo/mass/internal/recordingtest/replaybridge"
)

func recordClaudeEffort(ctx context.Context, fixture *replay.Fixture, options replay.RecordAgentOptions) error {
	client, err := pollablePipe(os.Stdin)
	if err != nil {
		return err
	}
	defer client.Close()
	captureIn, send, err := os.Pipe()
	if err != nil {
		return err
	}
	defer captureIn.Close()
	defer send.Close()
	receive, captureOut, err := os.Pipe()
	if err != nil {
		return err
	}
	defer receive.Close()
	defer captureOut.Close()

	observation := replaybridge.NewEffortObservation()
	var clientEOF atomic.Bool
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	defer signal.Stop(term)
	go cancelEffortRecordingOnTERM(ctx, cancel, term, &clientEOF)

	inputDone, outputDone := make(chan error, 1), make(chan error, 1)
	go func() {
		err := observation.ForwardInput(client, send)
		clientEOF.Store(err == nil)
		inputDone <- errors.Join(err, send.Close())
	}()
	go func() {
		err := observation.ForwardOutput(receive, os.Stdout)
		outputDone <- errors.Join(err, receive.Close())
	}()
	recordErr := record(ctx, fixture, options, replay.Streams{In: captureIn, Out: captureOut, Err: os.Stderr})
	_ = captureOut.Close()
	_ = captureIn.Close()
	_ = client.Close()
	return errors.Join(recordErr, <-inputDone, <-outputDone)
}

func cancelEffortRecordingOnTERM(ctx context.Context, cancel context.CancelFunc, term <-chan os.Signal, clientEOF *atomic.Bool) {
	select {
	case <-ctx.Done():
		return
	case <-term:
	}
	if clientEOF.Load() {
		// massd has already closed stdin. Give the in-process recorder time
		// to reap Claude and seal the capture before the next shutdown phase.
		timer := time.NewTimer(600 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
	cancel()
}
