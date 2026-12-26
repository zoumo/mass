// Package faults supplies process controls for instrumented Core test builds.
package faults

import (
	"net/netip"
	"os"
	"path/filepath"
	"time"
)

// PauseAt holds the selected boundary until the test releases or kills Core.
func PauseAt(stage string) {
	if os.Getenv("SUPERAGENT_TEST_GATE_STAGE") != stage {
		return
	}
	pauseAt(os.Getenv("SUPERAGENT_TEST_GATE_DIR"), stage)
}

func PauseCoordinateScan() {
	dir := os.Getenv("SUPERAGENT_TEST_COORDINATE_GATE_DIR")
	if dir != "" {
		if _, err := os.Stat(filepath.Join(dir, "hold")); err == nil {
			pauseAt(dir, "coordinate_before_scan")
		}
	}
}

func pauseAt(dir, stage string) {
	if dir == "" {
		return
	}
	if err := os.WriteFile(filepath.Join(dir, stage), []byte("reached"), 0o600); err != nil {
		panic(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "release")); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Now reads a clock that the test can advance across Core restarts.
func Now(env string) time.Time {
	path := os.Getenv(env)
	if path == "" {
		return time.Now().UTC()
	}
	b, err := os.ReadFile(path)
	if err != nil {
		panic(err)
	}
	if string(b) == "live" {
		return time.Now().UTC()
	}
	at, err := time.Parse(time.RFC3339Nano, string(b))
	if err != nil {
		panic(err)
	}
	return at.UTC()
}

// GitHubOrigin confines instrumented GitHub requests to the local test server.
func GitHubOrigin() string {
	addr, err := netip.ParseAddrPort(os.Getenv("MASS_FIXTURE_GITHUB_ADDR"))
	if err != nil || !addr.Addr().IsLoopback() || addr.Port() == 0 {
		panic("expected a loopback GitHub fixture address")
	}
	return "http://" + addr.String()
}
