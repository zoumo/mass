// Synthetic stdio-to-owned-TCP relay. No Agent, model or personal data access.
package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"os"

	"github.com/zoumo/mass/massd/tests/testdata/integration/clipeer"
)

func main() {
	if clipeer.Version() {
		return
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(context.Background(), "tcp", os.Getenv("CONFIG_PEER_ADDR"))
	if err != nil {
		panic(err)
	}
	defer conn.Close()
	cwd, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	if err := json.NewEncoder(conn).Encode(map[string]any{"peerOpen": true, "cwd": cwd, "args": os.Args[1:], "pid": os.Getpid()}); err != nil {
		panic(err)
	}
	go func() { _, _ = io.Copy(conn, os.Stdin); _ = conn.(*net.TCPConn).CloseWrite() }()
	_, _ = io.Copy(os.Stdout, conn)
}
