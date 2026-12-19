package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/zoumo/agent-sdk-go/replay"

	"github.com/zoumo/mass/superagent/integration/testsupport/recordingtest/replaybridge"
)

func recordClaude(ctx context.Context, fixture *replay.Fixture, options replay.RecordAgentOptions, observeEffort bool) error {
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

	forward := func(source io.Reader, target io.Writer) error {
		_, err := io.Copy(target, source)
		return err
	}
	forwardInput, forwardOutput := forward, forward
	if observeEffort {
		observation := replaybridge.NewEffortObservation()
		forwardInput, forwardOutput = observation.ForwardInput, observation.ForwardOutput
	}
	var clientEOF atomic.Bool
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	defer signal.Stop(term)
	go cancelClaudeRecordingOnTERM(ctx, cancel, term, &clientEOF)

	inputDone, outputDone := make(chan error, 1), make(chan error, 1)
	go func() {
		err := forwardInput(client, send)
		clientEOF.Store(err == nil)
		inputDone <- errors.Join(err, send.Close())
	}()
	go func() {
		err := forwardOutput(receive, os.Stdout)
		outputDone <- errors.Join(err, receive.Close())
	}()
	recordErr := record(ctx, fixture, options, replay.Streams{In: captureIn, Out: captureOut, Err: os.Stderr})
	_ = captureOut.Close()
	_ = captureIn.Close()
	_ = client.Close()
	return errors.Join(recordErr, <-inputDone, <-outputDone)
}

func cancelClaudeRecordingOnTERM(ctx context.Context, cancel context.CancelFunc, term <-chan os.Signal, clientEOF *atomic.Bool) {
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
