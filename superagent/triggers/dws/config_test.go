package dws

import (
	"bytes"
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
	dwsPath := t.TempDir()
	if err := os.Symlink(fixtureBinary, filepath.Join(dwsPath, "dws")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dwsPath)
	t.Setenv("GORACE", os.Getenv("GORACE")+" atexit_sleep_ms=0")
	t.Setenv(coreEndpointEnv, "http://127.0.0.1:1")
	t.Setenv("SUPERAGENT_GITHUB_TOKEN", "secret-value")
	validDirect := "direct:\n  match:\n    - prefix: 'please '\n"
	path := filepath.Join(t.TempDir(), "config.yaml")
	write := func(config string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(validDirect)
	t.Setenv(coreTokenEnv, "")
	for _, command := range []string{"check", "serve"} {
		if output, err := dwsCommand(t, command, "--config", path).CombinedOutput(); err == nil ||
			!bytes.Contains(output, []byte("Core credential reference")) {
			t.Fatalf("%s accepted a missing Core token: %v %s", command, err, output)
		}
	}
	t.Setenv(coreTokenEnv, triggertest.Token)
	if output, err := dwsCommand(t, "check", "--config", path).CombinedOutput(); err != nil ||
		!bytes.Contains(output, []byte(`"liveSubscriptionStarted":false`)) {
		t.Fatalf("valid direct configuration failed check: %v %s", err, output)
	}
	for _, tc := range []struct{ name, config, reason string }{
		{"unknown key", validDirect + "unknownOption: secret-value\n", "invalid configuration YAML on line"},
		{"legacy allowlist", validDirect + "allowedChats: []\n", "invalid configuration YAML on line"},
		{"duplicate YAML key", validDirect + "direct: {}\n", "invalid configuration YAML on line"},
		{"multiple documents", validDirect + "---\n{}\n", "single YAML document"},
		{"no scope", "{}\n", "at least one DWS subscription"},
		{"missing match", "direct: {}\n", "direct.match requires at least one rule"},
		{"legacy direct enable", "direct: {enabled: true, match: [{prefix: hello}]}\n", "invalid configuration YAML on line"},
		{"legacy self ID", "selfChat: {conversationId: old, match: [{prefix: hello}]}\n", "invalid configuration YAML on line"},
		{"legacy reply switch", "groups: [{conversationId: group, replyEnabled: true, match: [{prefix: hello}]}]\n", "invalid configuration YAML on line"},
		{"legacy feedback", validDirect + "feedback: false\n", "invalid configuration YAML on line"},
		{"profile without account", "profile: corp\n" + validDirect, "DWS profile must be corpId:userId"},
		{"empty matcher", "direct: {match: [{prefix: ''}]}\n", "invalid configuration YAML on line"},
		{"null matcher in rule", "direct: {match: [{prefix: null, contains: a}]}\n", "invalid configuration YAML on line"},
		{"non-string matcher", "direct: {match: [{contains: true}]}\n", "invalid configuration YAML on line"},
		{"two matchers", "direct: {match: [{prefix: a, contains: b}]}\n", "invalid configuration YAML on line"},
		{"invalid regex", "direct: {match: [{regex: 'secret-value['}]}\n", "invalid regex"},
		{"missing group rule", "groups: [{conversationId: group}]\n", "groups[1].match requires at least one rule"},
		{"prompt byte limit", "groups:\n  - conversationId: group\n    match: [{prefix: a}]\n    prompt: '" + strings.Repeat("界", 1366) + "'\n", "exceeds 4096 UTF-8 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write(tc.config)
			for _, command := range []string{"check", "serve"} {
				out, err := dwsCommand(t, command, "--config", path).CombinedOutput()
				if err == nil || !bytes.Contains(out, []byte(tc.reason)) || bytes.Contains(out, []byte("secret-value")) {
					t.Fatalf("%s expected a sanitized configuration failure for %q: %v %s", command, tc.reason, err, out)
				}
			}
		})
	}
}

func TestConfigDefaultsAndIdentity(t *testing.T) {
	dwsPath := t.TempDir()
	if err := os.Symlink(fixtureBinary, filepath.Join(dwsPath, "dws")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dwsPath)
	t.Setenv("GORACE", os.Getenv("GORACE")+" atexit_sleep_ms=0")
	t.Setenv(coreEndpointEnv, "https://core.example.test")
	t.Setenv(coreTokenEnv, triggertest.Token)
	t.Setenv("SUPERAGENT_GITHUB_TOKEN", "secret-value")
	path := configFile(t, dwsConfig{SelfChat: &selfChatConfig{Match: allTextRules()}})
	c, err := loadDWSConfig(path, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if c.CoreEndpoint != "https://core.example.test" || c.Listen != "127.0.0.1:0" ||
		c.DatabasePath != filepath.Join(filepath.Dir(path), "trigger-state", "dws.sqlite") {
		t.Fatal("unexpected deployment defaults")
	}
	checkIdentity(t, path, false)
	if err := c.resolveIdentity(t.Context()); err != nil {
		t.Fatal(err)
	}
	if c.Profile != "corp:account" || c.AccountID != "account" || c.SelfID != "self" || c.SelfChat.ConversationID != "CID:a/b%" {
		t.Fatal("active profile identity was not resolved")
	}

	t.Setenv("DWS_FIXTURE_IDENTITY", "missing_profile")
	explicit := configFile(t, dwsConfig{Profile: "other:chosen", Direct: &directConfig{Match: allTextRules()}})
	checkIdentity(t, explicit, true)
	for _, tc := range []struct{ mode, reason string }{
		{"missing_profile", "cannot resolve DWS currentProfile"},
		{"mismatch", "does not match the selected profile"},
		{"missing_self", "identity is missing"},
		{"missing_conversation", "cannot resolve the DWS selfChat conversation ID"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			t.Setenv("DWS_FIXTURE_IDENTITY", tc.mode)
			output, err := dwsCommand(t, "check", "--config", path).CombinedOutput()
			if err == nil || !strings.Contains(string(output), tc.reason) || strings.Contains(string(output), "secret-value") {
				t.Fatalf("expected sanitized error %q: %v %s", tc.reason, err, output)
			}
		})
	}
}

func checkIdentity(t *testing.T, path string, explicit bool) {
	t.Helper()
	want := "\"profileExplicit\":false"
	if explicit {
		want = "\"profileExplicit\":true"
	}
	if output, err := dwsCommand(t, "check", "--config", path).CombinedOutput(); err != nil || !strings.Contains(string(output), want) {
		t.Fatalf("DWS identity check failed: %v %s", err, output)
	}
}
