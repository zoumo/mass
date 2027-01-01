package testenv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/zoumo/mass/internal/childproc"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/massd"
	"github.com/zoumo/mass/massd/pkg/transport"
)

const MassChildArg = "__testenv_massd"

func RunMASSChild(args []string) error {
	if len(args) != 3 {
		return errors.New("testenv MASS requires parent PID, data directory and token file")
	}
	parentPID, err := strconv.Atoi(args[0])
	if err != nil {
		return err
	}
	signals, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	return childproc.RunWithParent(signals, parentPID, massd.ShutdownTimeout+5*time.Second,
		func(ctx context.Context, parent *childproc.Parent) error {
			return serveMASS(ctx, parent, args[1], args[2])
		})
}

func serveMASS(ctx context.Context, parent *childproc.Parent, data, tokenPath string) (result error) {
	token, err := os.ReadFile(tokenPath)
	if err != nil {
		return err
	}
	if err := parent.Check(); err != nil {
		return err
	}
	instance, err := massd.Start(ctx, massd.Options{
		DataDir: data, ExplicitRuntimesOnly: true, Transport: transport.Options{FixtureV7Methods: true, Token: string(token), WriteTimeout: time.Second},
	})
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, instance.Shutdown(context.WithoutCancel(ctx))) }()
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	server := &http.Server{Handler: instance.Handler(), ReadHeaderTimeout: time.Second}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	defer server.Close()
	endpoint := fmt.Sprintf("ws://%s%s", listener.Addr(), rpcwire.WebSocketPath)
	if err := json.NewEncoder(parent.Output(os.Stdout)).Encode(map[string]string{"url": endpoint}); err != nil {
		return err
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return nil
	}
}

func (env *Environment) MassLock() string {
	return filepath.Join(env.MassData, "writer.lock")
}
