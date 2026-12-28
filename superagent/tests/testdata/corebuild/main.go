// Command corebuild instruments the Core process for integration tests.
// The Go overlay is private to this build. A moved fault boundary fails the build.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func main() {
	if err := build(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func build() error {
	mod, err := exec.CommandContext(context.Background(), "go", "env", "GOMOD").Output()
	if err != nil {
		return err
	}
	root := filepath.Dir(strings.TrimSpace(string(mod)))
	superagent := filepath.Join(root, "superagent")
	dir, err := os.MkdirTemp("", "core-overlay-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	files := make(map[string]string)
	for _, name := range []string{"store", "storage", "routing_admission", "routing_route", "execution", "session_dispatch", "internal_event_store", "internal_event_dispatch", "work_stop", "scheduledtask_mutation", "scheduledtask_runtime", "outbox_channel", "component", "github_egress", "supervisor", "managed", "supervisor_reconcile"} {
		path := filepath.Join(superagent, "core", "pkg", "server", name+".go")
		if name == "store" {
			path = filepath.Join(superagent, "core", "pkg", "server", "core_store.go")
		}
		if name == "storage" {
			path = filepath.Join(superagent, "core", "pkg", "storage", "store.go")
		}
		if name == "internal_event_store" {
			path = filepath.Join(superagent, "core", "pkg", "delivery", "internal_event_store.go")
		}
		if name == "routing_route" {
			path = filepath.Join(superagent, "core", "pkg", "routing", "route.go")
		}
		if name == "routing_admission" {
			path = filepath.Join(superagent, "core", "pkg", "routing", "admission.go")
		}
		if name == "scheduledtask_mutation" {
			path = filepath.Join(superagent, "core", "pkg", "scheduledtask", "mutation.go")
		}
		if name == "outbox_channel" {
			path = filepath.Join(superagent, "core", "pkg", "delivery", "outbox_channel.go")
		}
		if name == "component" {
			path = filepath.Join(superagent, "triggers", "pkg", "github", "component.go")
		}
		if name == "supervisor" || name == "managed" {
			path = filepath.Join(root, "cmd", "superagent", "subcommand", name+".go")
		}
		if name == "supervisor_reconcile" {
			path = filepath.Join(superagent, "supervisor", "supervisor.go")
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		source := instrument(name, string(raw))
		files[path] = filepath.Join(dir, name+".go")
		if err := os.WriteFile(files[path], []byte(source), 0o600); err != nil {
			return err
		}
	}
	data, err := json.Marshal(map[string]any{"Replace": files})
	if err != nil {
		return err
	}
	overlay := filepath.Join(dir, "overlay.json")
	if err := os.WriteFile(overlay, data, 0o600); err != nil {
		return err
	}
	args := append([]string{"build", "-race", "-overlay", overlay}, os.Args[1:]...)
	cmd := exec.CommandContext(context.Background(), "go", args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

func instrument(name, source string) string {
	replace := func(anchor, replacement string) {
		if strings.Count(source, anchor) != 1 {
			panic(fmt.Sprintf("%s: expected one occurrence of %q", name, anchor))
		}
		source = strings.Replace(source, anchor, replacement, 1)
	}
	before := func(anchor, code string) { replace(anchor, code+"\n"+anchor) }
	clock := func(env string, count int) {
		const now = "time.Now().UTC()"
		if strings.Count(source, now) != count {
			panic("clock sites changed in " + name)
		}
		source = strings.ReplaceAll(source, now, "faults.Now(\"SUPERAGENT_TEST_"+env+"_CLOCK\")")
	}
	switch name {
	case "supervisor_reconcile":
		before("handle, err := childproc.Start(startup, spec)", `faults.PauseAt("core_launch_persisted_before_fork")`)
	case "component":
		replace("newGitHubAPI(githubAPIOrigin,", "newGitHubAPI(faults.GitHubOrigin(),")
	case "github_egress":
		replace("githubProviderOrigin+input.URI", "faults.GitHubOrigin()+input.URI")
	case "supervisor":
		before("if err := renameManagementTokenExclusive(file.Name(), path); err != nil {",
			`faults.PauseAt("management_token_before_publish")`)
		before("renamed = true", `faults.PauseAt("management_token_after_publish")`)
		replace(`case "HOME", "PATH", "TMPDIR", "XDG_CONFIG_HOME", "CODEX_HOME", "CLAUDE_CONFIG_DIR",`,
			`case "SUPERAGENT_TEST_GATE_STAGE", "SUPERAGENT_TEST_GATE_DIR", "MASS_FIXTURE_GITHUB_ADDR", "HOME", "PATH", "TMPDIR", "XDG_CONFIG_HOME", "CODEX_HOME", "CLAUDE_CONFIG_DIR",`)
		replace(`case "HOME", "PATH", "TMPDIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME",`,
			`case "MASS_FIXTURE_GITHUB_ADDR", "HOME", "PATH", "TMPDIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME",`)
	case "managed":
		before("pipeSignals := make(chan os.Signal, 1)", `faults.PauseAt("core_before_parent_check")`)
	case "store":
		clock("SCHEDULED_TASK", 1)
		source = strings.Replace(source, "\n\t\"time\"", "", 1)
	case "storage":
		const install = "if _, err := tx.ExecContext(indexCtx, QueryIndexSchema); err != nil {\n\t\t\treturn nil, storageError()\n\t\t}"
		replace(install, install+"\n"+`faults.PauseAt("query_indexes_before_commit")`)
	case "routing_route":
		source = instrumentCommit(name, source, "Decide", "route_")
		source = instrumentCommit(name, source, "DeclineMessage", "return_")
	case "routing_admission":
		source = instrumentCommit(name, source, "submitMessage", "")
	case "execution":
		before("throughSeq := s.store.internalEventScanEnd(ctx)", `faults.PauseCoordinateScan()`)
		before("if !s.coordinateInternalEvents(", `if b.Role == "ticket" { faults.PauseAt("ticket_before_claim") }`)
	case "session_dispatch":
		before("var watch *ticketWatch", `if b.Role == "ticket" || b.Role == "issue" { faults.PauseAt(b.Role+"_before_rpc") }`)
		before(`if method == "inject" {`, `faults.PauseAt("after_session_input_admission")`)
	case "internal_event_store":
		replace("create.SetCreatedAt(model.Now())", `create.SetCreatedAt(faults.Now("SUPERAGENT_TEST_INTERNAL_EVENT_CLOCK").Format(model.UTCTimestamp))`)
	case "internal_event_dispatch":
		before("settled := persistInputSettlement(", `faults.PauseAt("internal_event_before_settlement")`)
	case "work_stop":
		before("if b.MayHaveSession() {", `faults.PauseAt("stop_before_rpc")`)
	case "scheduledtask_mutation":
		clock("SCHEDULED_TASK", 3)
		source = strings.Replace(source, "\n\t\"time\"", "", 1)
	case "scheduledtask_runtime":
		clock("SCHEDULED_TASK", 3)
		before("if err := s.fireScheduledTask(", `faults.PauseAt("scheduled_task_before_fire")`)
		source = instrumentCommit(name, source, "fireScheduledTask", "scheduled_task_")
	case "outbox_channel":
		clock("OUTBOX", 2)
	}
	replace("import (\n", "import (\n"+`"github.com/zoumo/mass/superagent/tests/testdata/corebuild/faults"`+"\n")
	return source
}

// Use the full if statement so the second pause follows a successful commit only.
func instrumentCommit(name, source, method, prefix string) string {
	files := token.NewFileSet()
	file, err := parser.ParseFile(files, name+".go", source, 0)
	if err != nil {
		panic(err)
	}
	var check *ast.IfStmt
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != method {
			continue
		}
		for _, stmt := range fn.Body.List {
			branch, ok := stmt.(*ast.IfStmt)
			if !ok || branch.Init == nil {
				continue
			}
			init := source[files.Position(branch.Init.Pos()).Offset:files.Position(branch.Init.End()).Offset]
			if strings.HasSuffix(init, "= tx.Commit()") {
				if check != nil {
					panic("ambiguous commit in " + method)
				}
				check = branch
			}
		}
	}
	if check == nil {
		panic("missing commit in " + method)
	}
	start, end := files.Position(check.Pos()).Offset, files.Position(check.End()).Offset
	return source[:start] + fmt.Sprintf("faults.PauseAt(%q)\n%s\nfaults.PauseAt(%q)", prefix+"before_commit", source[start:end], prefix+"after_commit") + source[end:]
}
