package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

type permissionResolutionWriter struct {
	io.WriteCloser
	ctx         context.Context
	cancel      context.CancelFunc
	receiptPath string
	resolved    bool
}

func newPermissionResolutionWriter(ctx context.Context, target io.WriteCloser, receiptPath string) *permissionResolutionWriter {
	ctx, cancel := context.WithCancel(ctx)
	return &permissionResolutionWriter{WriteCloser: target, ctx: ctx, cancel: cancel, receiptPath: receiptPath}
}

func (writer *permissionResolutionWriter) Write(frame []byte) (int, error) {
	var message struct{ Method string }
	if err := json.Unmarshal(frame, &message); err != nil {
		return 0, err
	}
	if message.Method == "serverRequest/resolved" {
		if writer.resolved {
			return 0, errors.New("unexpected second permission resolution")
		}
		if err := awaitPermissionReceipt(writer.ctx, writer.receiptPath); err != nil {
			return 0, fmt.Errorf("wait for permission answer receipt: %w", err)
		}
		writer.resolved = true
	}
	return writer.WriteCloser.Write(frame)
}

func (writer *permissionResolutionWriter) Close() error {
	writer.cancel()
	return writer.WriteCloser.Close()
}

func awaitPermissionReceipt(ctx context.Context, path string) error {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
