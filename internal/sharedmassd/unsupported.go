//go:build !darwin && !linux

package sharedmassd

import (
	"context"
	"errors"
	"net/http"
)

var errUnsupported = errors.New("shared massd is supported on macOS and Linux")

type Daemon struct{ Settings }

func Ensure(context.Context) (Connection, error) { return Connection{}, errUnsupported }

func Adopt(string) (*Daemon, error) { return nil, errUnsupported }

func (*Daemon) Close() error { return errUnsupported }

func (*Daemon) Publish(http.Handler, func() bool, context.CancelFunc) (http.Handler, error) {
	return nil, errUnsupported
}

func Stop(context.Context) error { return errUnsupported }
