//go:build !darwin && !linux

package unixsocket

import (
	"context"
	"errors"
	"net"
)

var errUnsupported = errors.New("MASS Unix sockets are supported on macOS and Linux")

func ValidatePath(string) error { return errUnsupported }

func Listen(string) (net.Listener, error) { return nil, errUnsupported }

func DialContext(context.Context, string) (net.Conn, error) { return nil, errUnsupported }
