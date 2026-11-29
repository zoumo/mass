package dws

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/zoumo/mass/superagent/triggers/internal/triggertest"
)

var triggerBinary, fixtureBinary string

func TestMain(m *testing.M) {
	triggerBinary = triggertest.TriggerBinary()
	fixtureBinary = os.Getenv("SUPERAGENT_CUTOVER_DWS")
	os.Exit(triggertest.Run(m,
		triggertest.Binary{Path: &fixtureBinary, Name: "dws-fixture", Package: "./testdata/dws-fixture"},
		triggertest.Binary{Path: &triggerBinary, Name: "superagent", Package: "../../../cmd/superagent"},
	))
}

func dwsCommand(t *testing.T, args ...string) *exec.Cmd {
	return exec.CommandContext(t.Context(), triggerBinary, append([]string{"triggers", "dws"}, args...)...)
}

func allTextRules() []matchRule {
	pattern := ".+"
	return []matchRule{{Regex: &pattern}}
}

func configFile(t *testing.T, config dwsConfig) string {
	t.Helper()
	data, err := yaml.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestConfigCheckAndServeValidateYAML(t *testing.T) {
	base := fmt.Sprintf(`dwsExecutable: %q
profile: corp:account
source: dws
accountId: account
selfOpenDingtalkId: self
instanceId: fixture-instance
coreEndpoint: http://127.0.0.1:1
coreTokenEnv: TEST_CORE_TOKEN
databasePath: %q
`, fixtureBinary, filepath.Join(t.TempDir(), "dws.sqlite"))
	validDirect := "direct:\n  enabled: true\n  match:\n    - prefix: 'please '\n"
	path := filepath.Join(t.TempDir(), "config.yaml")
	write := func(config string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(base + validDirect)
	t.Setenv("TEST_CORE_TOKEN", "")
	for _, command := range []string{"check", "serve"} {
		if output, err := dwsCommand(t, command, "--config", path).CombinedOutput(); err == nil ||
			!bytes.Contains(output, []byte("Core credential reference")) {
			t.Fatalf("%s accepted a missing Core token: %v %s", command, err, output)
		}
	}
	t.Setenv("TEST_CORE_TOKEN", triggertest.Token)
	if output, err := dwsCommand(t, "check", "--config", path).CombinedOutput(); err != nil ||
		!bytes.Contains(output, []byte(`"liveSubscriptionStarted":false`)) {
		t.Fatalf("valid direct configuration failed check: %v %s", err, output)
	}
	for _, tc := range []struct{ name, config, reason string }{
		{"unknown key", validDirect + "unknownOption: secret-value\n", "invalid configuration YAML on line"},
		{"legacy allowlist", validDirect + "allowedChats: []\n", "invalid configuration YAML on line"},
		{"duplicate YAML key", validDirect + "direct: {}\n", "invalid configuration YAML on line"},
		{"multiple documents", validDirect + "---\n{}\n", "single YAML document"},
		{"no scope", "", "at least one DWS subscription"},
		{"missing match", "direct: {enabled: true}\n", "direct.match requires at least one rule"},
		{"missing self ID", "selfChat: {enabled: true, match: [{prefix: hello}]}\n", "selfChat.conversationId"},
		{"empty matcher", "direct: {enabled: true, match: [{prefix: ''}]}\n", "invalid configuration YAML on line"},
		{"null matcher in rule", "direct: {enabled: true, match: [{prefix: null, contains: a}]}\n", "invalid configuration YAML on line"},
		{"non-string matcher", "direct: {enabled: true, match: [{contains: true}]}\n", "invalid configuration YAML on line"},
		{"two matchers", "direct: {enabled: true, match: [{prefix: a, contains: b}]}\n", "invalid configuration YAML on line"},
		{"invalid regex", "direct: {enabled: true, match: [{regex: 'secret-value['}]}\n", "invalid regex"},
		{"missing group rule", "groups: [{conversationId: group}]\n", "groups[1].match requires at least one rule"},
		{"prompt byte limit", "groups:\n  - conversationId: group\n    match: [{prefix: a}]\n    prompt: '" + strings.Repeat("界", 1366) + "'\n", "exceeds 4096 UTF-8 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write(base + tc.config)
			for _, command := range []string{"check", "serve"} {
				out, err := dwsCommand(t, command, "--config", path).CombinedOutput()
				if err == nil || !bytes.Contains(out, []byte(tc.reason)) || bytes.Contains(out, []byte("secret-value")) {
					t.Fatalf("%s expected a sanitized configuration failure for %q: %v %s", command, tc.reason, err, out)
				}
			}
		})
	}
}

func TestConfigDeploymentAddresses(t *testing.T) {
	c := dwsConfig{DWS: fixtureBinary, Profile: "corp:account", Source: "dws", AccountID: "account", SelfID: "self", InstanceID: "i", CoreEndpoint: "http://127.0.0.1:9999", TokenEnv: "TOKEN", DatabasePath: filepath.Join(t.TempDir(), "dws.sqlite"), Direct: directConfig{Enabled: true, Match: allTextRules()}}
	for _, addresses := range []struct{ listen, endpoint string }{
		{"0.0.0.0:0", "http://core.example.com:24370"},
		{"localhost:0", "https://core.example.com"},
		{"[::]:0", "http://[2001:db8::10]:24370"},
	} {
		v := c
		v.Listen, v.CoreEndpoint = addresses.listen, addresses.endpoint
		cfg, err := loadDWSConfig(configFile(t, v), nil, "")
		if err != nil || cfg.Listen != v.Listen || cfg.CoreEndpoint != v.CoreEndpoint {
			t.Fatalf("deployment addresses %v: listen %q, endpoint %q, error %v", addresses, cfg.Listen, cfg.CoreEndpoint, err)
		}
	}
	for _, mutate := range []func(*dwsConfig){func(v *dwsConfig) { v.Profile = "corp:wrong" }, func(v *dwsConfig) { v.InstanceID = "invalid id" }, func(v *dwsConfig) { v.Listen = "[localhost]:1" }, func(v *dwsConfig) { v.DatabasePath = "relative.sqlite" }, func(v *dwsConfig) {
		v.Groups = []groupConfig{{ConversationID: "group", Match: allTextRules()}, {ConversationID: "group", Match: allTextRules()}}
	}, func(v *dwsConfig) { v.CoreEndpoint = "http://example.com:65536" }} {
		v := c
		mutate(&v)
		if _, err := loadDWSConfig(configFile(t, v), nil, ""); err == nil {
			t.Fatal("invalid config accepted")
		}
	}
}
