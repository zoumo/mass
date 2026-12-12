// Package cursorkeys owns the durable signing keys shared by the stores.
package cursorkeys

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zoumo/mass/massd/pkg/internal/fileio"
)

const (
	fileName = ".cursor-keys.json"
	keySize  = 32
)

type Keys struct {
	SessionList  string `json:"sessionList"`
	EventHistory string `json:"eventHistory"`
}

// Load reads the data-root keys or installs them once for a fresh writable
// root. The keys outlive both stores and any replaceable SQLite projection.
func Load(root string, readOnly bool) (Keys, error) {
	keys, err := load(root)
	if err == nil {
		// Another opener may have linked the complete file just before us.
		if !readOnly {
			err = fileio.SyncDirectory(root)
		}
		return keys, err
	}
	if readOnly || !os.IsNotExist(err) {
		return keys, err
	}
	if err := checkFresh(root); err != nil {
		// The other store may have published keys and started creating its
		// files since the initial lookup. In that case use those keys.
		if published, lookupErr := load(root); !os.IsNotExist(lookupErr) {
			if lookupErr == nil {
				lookupErr = fileio.SyncDirectory(root)
			}
			return published, lookupErr
		}
		return Keys{}, err
	}
	data := make([]byte, 2*keySize)
	if _, err := rand.Read(data); err != nil {
		return Keys{}, err
	}
	keys = Keys{
		SessionList:  base64.RawURLEncoding.EncodeToString(data[:keySize]),
		EventHistory: base64.RawURLEncoding.EncodeToString(data[keySize:]),
	}
	err = publish(root, keys)
	if os.IsExist(err) {
		keys, err = load(root)
	}
	if err == nil {
		err = fileio.SyncDirectory(root)
	}
	return keys, err
}

func load(root string) (Keys, error) {
	var keys Keys
	if err := fileio.ReadJSON(filepath.Join(root, fileName), &keys); err != nil {
		return Keys{}, err
	}
	if !valid(keys.SessionList) || !valid(keys.EventHistory) || keys.SessionList == keys.EventHistory {
		return Keys{}, errors.New("invalid cursor keys")
	}
	return keys, nil
}

func valid(key string) bool {
	b, err := base64.RawURLEncoding.Strict().DecodeString(key)
	return err == nil && len(b) == keySize && base64.RawURLEncoding.EncodeToString(b) == key
}

func publish(root string, keys Keys) error {
	f, err := os.CreateTemp(root, ".cursor-keys-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(keys)
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	// The link publishes the completed file without replacing a concurrent winner.
	return os.Link(f.Name(), filepath.Join(root, fileName))
}

func checkFresh(root string) error {
	for _, name := range []string{
		".events.json", "history.sqlite", ".metadata-sqlite.json", "metadata-authority.sqlite",
		"metadata.sqlite", ".store.json", ".pending.json", "runtime.jsonl", "session_index.jsonl",
	} {
		if err := requireAbsent(filepath.Join(root, name)); err != nil {
			return err
		}
	}

	// A damaged or marker-less root may still contain authoritative records.
	sessions := filepath.Join(root, "sessions")
	if err := fileio.CheckPath(sessions, true); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	namespaces, err := os.ReadDir(sessions)
	if err != nil {
		return err
	}
	for _, namespace := range namespaces {
		ns := filepath.Join(sessions, namespace.Name())
		if err := fileio.CheckPath(ns, true); err != nil {
			return err
		}
		names, err := os.ReadDir(ns)
		if err != nil {
			return err
		}
		for _, name := range names {
			binding := filepath.Join(ns, name.Name())
			if err := fileio.CheckPath(binding, true); err != nil {
				return err
			}
			for _, marker := range []string{"state.json", "eventlogs", "events.jsonl"} {
				if err := requireAbsent(filepath.Join(binding, marker)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func requireAbsent(path string) error {
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("missing cursor keys for existing store at %s; restore keys or use a new data directory", path)
	} else if !os.IsNotExist(err) {
		return err
	}
	return nil
}
