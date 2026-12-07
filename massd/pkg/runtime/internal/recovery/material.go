// Package recovery stores adapter-private material. It contains no public
// resources or events and is not passed through Service or Store DTOs.
package recovery

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"

	"github.com/zoumo/mass/massd/pkg/internal/fileio"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

type Material struct {
	Format     int                 `json:"format"`
	Kind       string              `json:"kind"`
	Owner      string              `json:"owner"`
	ID         string              `json:"id"`
	Executable string              `json:"executable"`
	Address    runtime.Address     `json:"address"`
	Spec       runtime.SessionSpec `json:"spec"`
	Context    json.RawMessage     `json:"context"`
}
type Vault struct{ Dir, Kind, Owner, Executable string }

func digest(s string) string { b := sha256.Sum256([]byte(s)); return hex.EncodeToString(b[:]) }
func (v Vault) path(id string) (string, error) {
	if !filepath.IsAbs(v.Dir) || v.Owner == "" {
		return "", errors.New("absolute private recovery directory and owner required")
	}
	return filepath.Join(v.Dir, v.Kind, digest(v.Owner), digest(id)+".json"), nil
}

// Check validates configuration without reading or changing persistent material.
func (v Vault) Check() error { _, err := v.path("check"); return err }

func (v Vault) Save(id string, a runtime.Address, spec runtime.SessionSpec, native any) error {
	p, err := v.path(id)
	if err != nil {
		return err
	}
	context, err := json.Marshal(native)
	if err != nil {
		return err
	}
	material := Material{Format: 1, Kind: v.Kind, Owner: v.Owner, ID: id, Executable: v.Executable, Address: a, Spec: recoverySpec(spec), Context: context}
	b, err := json.Marshal(material)
	if err != nil {
		return err
	}
	if previous, e := os.ReadFile(p); e == nil {
		if bytes.Equal(previous, b) {
			return nil
		}
		existing, decodeErr := decodeMaterial(previous)
		if decodeErr != nil || !sameRecoveryMaterial(existing, material, true) {
			return errors.New("existing recovery material conflicts")
		}
	} else if !os.IsNotExist(e) {
		return e
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return fileio.ReplaceBytes(p, b)
}

func (v Vault) Load(id string, a runtime.Address, spec runtime.SessionSpec) (Material, error) {
	p, err := v.path(id)
	if err != nil {
		return Material{}, err
	}
	dir, err := os.OpenRoot(filepath.Dir(p))
	if err != nil {
		return Material{}, err
	}
	defer func() { _ = dir.Close() }()
	name := filepath.Base(p)
	b, err := dir.ReadFile(name)
	if errors.Is(err, os.ErrNotExist) {
		if _, statErr := dir.Lstat(name); errors.Is(statErr, os.ErrNotExist) {
			return Material{}, errors.Join(runtime.ErrRecoveryMaterialMissing, err)
		}
	}
	if err != nil {
		return Material{}, err
	}
	m, err := decodeMaterial(b)
	if err != nil {
		return m, err
	}
	expected := Material{Format: 1, Kind: v.Kind, Owner: v.Owner, ID: id, Executable: v.Executable, Address: a, Spec: recoverySpec(spec)}
	if !sameRecoveryMaterial(m, expected, false) || len(m.Context) == 0 {
		return m, errors.New("private recovery context mismatch")
	}
	return m, nil
}

func decodeMaterial(b []byte) (Material, error) {
	var m Material
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&m); err != nil {
		return m, err
	}
	if d.Decode(new(any)) != io.EOF {
		return m, errors.New("trailing recovery data")
	}
	return m, nil
}

func sameRecoveryMaterial(a, b Material, compareContext bool) bool {
	if a.Format != b.Format || a.Kind != b.Kind || a.Owner != b.Owner || a.ID != b.ID || a.Executable != b.Executable || a.Address != b.Address || !reflect.DeepEqual(recoverySpec(a.Spec), recoverySpec(b.Spec)) {
		return false
	}
	return !compareContext || bytes.Equal(a.Context, b.Context)
}

// Session-only options may change when a Runtime's defaults change. They are
// reapplied by a new native open/resume and are not part of recovery targeting.
func recoverySpec(spec runtime.SessionSpec) runtime.SessionSpec {
	spec.SystemPrompt = ""
	spec.Config = nil
	spec.Tools = nil
	spec.MCPServers = nil
	return spec
}
