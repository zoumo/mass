package subcommand

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"go.yaml.in/yaml/v3"

	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	"github.com/zoumo/mass/superagent/exporter/pkg/exporter"
)

const composeExporterState = "exporter-state/state.sqlite"

func decodeComposeExporter(node *yaml.Node) (*exporter.Config, error) {
	const section = "exporter configuration"
	if node.Kind != yaml.MappingNode {
		return nil, errors.New(section + " must be a mapping")
	}
	if err := checkComposeKeys(node, section); err != nil {
		return nil, err
	}
	stateFile, err := composePathValue(composeMappingValue(node, "stateFile"), exporterStateField)
	if err != nil {
		return nil, err
	}
	var fields map[string]any
	if err := node.Decode(&fields); err != nil {
		return nil, errors.New("cannot read " + section)
	}
	for key, value := range fields {
		switch strings.ToLower(key) {
		case "coreendpoint", "operatortokenfile":
			return nil, errors.New(section + ": Compose supplies coreEndpoint and operatorTokenFile")
		case "multica":
			options, ok := value.(map[string]any)
			if !ok || hasNullValue(options) {
				return nil, errors.New("exporter.multica must be a mapping with non-null values")
			}
		}
	}
	if hasNullValue(fields) {
		return nil, errors.New(section + " must not contain null values")
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		return nil, errors.New("cannot read " + section)
	}
	config := exporter.DefaultConfig()
	config.CoreEndpoint = ""
	config.StateFile = composeExporterState
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil {
		return nil, errors.New(section + " contains unknown or invalid fields")
	}
	config = config.WithDefaults()
	if err := config.ValidateOptions(); err != nil {
		return nil, fmt.Errorf("%s: %w", section, err)
	}
	config.StateFile = stateFile
	return &config, nil
}

func hasNullValue(fields map[string]any) bool {
	for _, value := range fields {
		if value == nil {
			return true
		}
	}
	return false
}

func prepareComposeExporter(config *exporter.Config, path string, source coreserver.Config, triggers []composeTrigger) error {
	if !filepath.IsAbs(config.StateFile) {
		config.StateFile = filepath.Join(filepath.Dir(path), config.StateFile)
	}
	config.StateFile = filepath.Clean(config.StateFile)
	if !filepath.IsAbs(config.Multica.Binary) && strings.ContainsRune(config.Multica.Binary, filepath.Separator) {
		config.Multica.Binary = filepath.Join(filepath.Dir(path), config.Multica.Binary)
	}
	config.OperatorTokenFile = source.AdminTokenPath()

	paths := make(map[string]string)
	const state = "exporter.stateFile"
	for _, suffix := range composeSQLiteSuffixes {
		file := config.StateFile + suffix
		if err := reserveComposePath(paths, file, state); err != nil {
			return err
		}
		info, err := os.Lstat(file)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return errors.New(state + ": cannot inspect state files")
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Sys().(*syscall.Stat_t).Nlink > 1 {
			return errors.New(state + ": existing state files must be private regular files without links")
		}
	}
	// Trigger state paths are disjoint. Core paths and credentials may overlap
	// one another, so compare them to exporter state without reserving them.
	triggerPaths := maps.Clone(paths)
	for _, trigger := range triggers {
		if err := trigger.reserveState(triggerPaths); err != nil {
			return err
		}
	}
	protected := []composeResourcePath{
		{path, "Compose configuration"},
		{source.DataDir, "core dataDir"},
		{source.Sessions.Router.Workspace, "core.sessions.router.workspace"},
	}
	for _, item := range append(protected, composeCredentialPaths(source, triggers)...) {
		if item.file != "" {
			if _, err := checkComposePath(paths, item.file, item.owner); err != nil {
				return err
			}
		}
	}
	return nil
}

type composeResourcePath struct{ file, owner string }

func composeCredentialPaths(source coreserver.Config, triggers []composeTrigger) []composeResourcePath {
	var protected []composeResourcePath
	if source.Massd != nil {
		protected = append(protected, composeResourcePath{source.Massd.TokenFile, "core.massd.tokenFile"})
	}
	if source.MetricsQuery != nil {
		protected = append(protected, composeResourcePath{source.MetricsQuery.CredentialFile, "core.metricsQuery.credentialFile"})
	}
	if source.TraceQuery != nil {
		protected = append(protected, composeResourcePath{source.TraceQuery.CredentialFile, "core.traceQuery.credentialFile"})
	}
	if source.RemoteComputer != nil {
		cua := source.RemoteComputer.CUA
		protected = append(protected, composeResourcePath{cua.CAFile, "core.remoteComputer.cua.caFile"},
			composeResourcePath{cua.Auth.AdminTokenFile, "core.remoteComputer.cua.auth.adminTokenFile"},
			composeResourcePath{cua.Auth.AccessTokenFile, "core.remoteComputer.cua.auth.accessTokenFile"})
	}
	for _, trigger := range triggers {
		protected = append(protected, composeResourcePath{trigger.binding.UpstreamTokenFile, trigger.name() + ".auth.tokenFile"})
	}
	return protected
}
