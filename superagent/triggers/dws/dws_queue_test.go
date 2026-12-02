package dws

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zoumo/mass/superagent/triggers/internal/triggerdb"
)

func TestDWSDatabaseIdentityAndPermissions(t *testing.T) {
	c := dwsConfig{Source: "dws", AccountID: "account", DatabasePath: filepath.Join(t.TempDir(), "private", "dws?#.sqlite")}
	queue, closeQueue, err := openDWSQueue(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	var journal string
	if err := queue.db.QueryRowContext(t.Context(), `PRAGMA journal_mode`).Scan(&journal); err != nil || journal != "wal" {
		t.Fatalf("journal %q, %v", journal, err)
	}
	for name, want := range map[string]int{
		"application_id": 0x44575354,
		"user_version":   5,
		"synchronous":    2,
		"foreign_keys":   1,
		"busy_timeout":   2000,
	} {
		var got int
		if err := queue.db.QueryRowContext(t.Context(), `PRAGMA `+name).Scan(&got); err != nil || got != want {
			t.Fatalf("%s = %d, want %d: %v", name, got, want, err)
		}
	}
	if got := queue.db.Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("maximum open connections = %d, want 1", got)
	}
	if _, _, err := queue.counts(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "-wal", "-shm", ".lock"} {
		file, err := os.Stat(c.DatabasePath + suffix)
		if err != nil || file.Mode().Perm() != 0o600 {
			t.Fatalf("database file %q is not private: %v, %v", suffix, file, err)
		}
	}
	if _, _, err := openDWSQueue(t.Context(), c); err == nil || !strings.Contains(err.Error(), "acquire") {
		t.Fatalf("concurrent database access: %v", err)
	}
	closeQueue()
	other := c
	other.AccountID = "other"
	if _, _, err := openDWSQueue(t.Context(), other); err == nil || !strings.Contains(err.Error(), "different source or account") {
		t.Fatalf("cross-account database access: %v", err)
	}
	if _, _, err := triggerdb.Open(t.Context(), c.DatabasePath, triggerdb.Identity{
		ApplicationID: 0x47485452, Version: 1, Source: "github", AccountID: c.AccountID,
	}, ""); err == nil || !strings.Contains(err.Error(), "type") {
		t.Fatalf("cross-trigger database access: %v", err)
	}
	queue, closeQueue, err = openDWSQueue(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer closeQueue()
	if count, failures, err := queue.counts(t.Context()); err != nil || count != 0 || failures != 0 {
		t.Fatalf("empty database counts %d, %d, %v", count, failures, err)
	}
}
