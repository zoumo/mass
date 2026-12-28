package core_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestCoreRejectsRemovedConfigurationFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "core.yaml")
	for _, field := range []string{
		"accessToken: {triggers: ./old.token}",
		"triggerTokenFile: ./old.token",
		"sources: [{source: old}]",
		"outboxConsumers: [{source: example}]",
	} {
		t.Run(field, func(t *testing.T) {
			payload := "listen: 127.0.0.1:0\n" + field + "\n"
			corefixture.WriteFile(t, path, payload)
			_, err := coreserver.LoadConfig(path)
			require.ErrorContains(t, err, "unknown or invalid fields")
			_, err = coreserver.LoadSupervisorConfig(path, strings.NewReader(payload), "http://127.0.0.1:24370", filepath.Join(filepath.Dir(path), "core"), "")
			require.ErrorContains(t, err, "unknown or invalid fields")
		})
	}
}
