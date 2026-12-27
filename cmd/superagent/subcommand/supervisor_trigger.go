package subcommand

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/zoumo/mass/internal/childproc"
	"github.com/zoumo/mass/internal/httpaddress"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	"github.com/zoumo/mass/superagent/core/pkg/triggeridentity"
	"github.com/zoumo/mass/superagent/supervisor"
	"github.com/zoumo/mass/superagent/triggers/pkg/dws"
	"github.com/zoumo/mass/superagent/triggers/pkg/github"
	"github.com/zoumo/mass/superagent/triggers/pkg/managed"
)

type managedTriggerConfig struct {
	Token          string   `json:"token"`
	CoreCredential string   `json:"coreCredential"`
	OperatorHash   [32]byte `json:"operatorHash"`
}

func parseSupervisorTriggers(flags []string, corePath, tokenPath string) (map[string]supervisor.TriggerSpec, error) {
	triggers := make(map[string]supervisor.TriggerSpec, len(flags))
	for _, flag := range flags {
		parts := strings.SplitN(flag, ":", 3)
		if len(parts) != 3 || !supervisor.ValidTriggerID(parts[0]) ||
			(parts[1] != triggerDWS && parts[1] != triggerGitHub) || parts[2] == "" {
			return nil, model.Problem("invalid_argument", "trigger must be ID:KIND:CONFIG with kind dws or github")
		}
		id := parts[0]
		if _, exists := triggers[id]; exists {
			return nil, model.Problem("invalid_argument", fmt.Sprintf("duplicate Trigger ID %q", id))
		}
		path, err := filepath.Abs(parts[2])
		if err != nil {
			return nil, err
		}
		if info, err := os.Stat(path); err == nil {
			for _, protected := range []string{corePath, tokenPath} {
				if other, err := os.Stat(protected); err == nil && os.SameFile(info, other) {
					return nil, model.Problem("invalid_argument", "Trigger bootstrap file aliases Core configuration or the management credential")
				}
			}
		}
		triggers[id] = supervisor.TriggerSpec{Kind: parts[1], Seed: path}
	}
	return triggers, nil
}

func newSupervisedTrigger() *cobra.Command {
	var parentPID int
	command := &cobra.Command{Use: supervisedTriggerEntry + " ID KIND SEED STATE_DIR ORIGIN GENERATION", Hidden: true, Args: cobra.ExactArgs(6),
		RunE: func(cmd *cobra.Command, args []string) error {
			pipeSignals := make(chan os.Signal, 1)
			signal.Notify(pipeSignals, syscall.SIGPIPE)
			defer signal.Stop(pipeSignals)
			return componentSignals(cmd, true, parentPID, triggerShutdownTimeout, func(ctx context.Context, parent *childproc.Parent) error {
				id, spec := args[0], supervisor.TriggerSpec{Kind: args[1], Seed: args[2]}
				if !supervisor.ValidTriggerID(id) {
					return model.Problem("invalid_argument", "invalid Trigger ID")
				}
				if _, err := httpaddress.ParseOrigin(args[4]); err != nil {
					return model.Problem("invalid_argument", "invalid Trigger Core origin")
				}
				return runSupervisedTrigger(ctx, cmd, parent, id, spec, args[3], args[4], args[5])
			})
		},
	}
	command.Flags().IntVar(&parentPID, managedParentFlag, 0, "Expected direct parent PID")
	_ = command.MarkFlagRequired(managedParentFlag)
	return command
}

func runSupervisedTrigger(ctx context.Context, cmd *cobra.Command, parent *childproc.Parent, id string, spec supervisor.TriggerSpec, stateDir, origin, generation string) error {
	var input managedTriggerConfig
	decoder := json.NewDecoder(io.LimitReader(cmd.InOrStdin(), 4096))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF ||
		input.Token == "" || !triggeridentity.ValidToken(input.CoreCredential) {
		return model.Problem("invalid_argument", "invalid managed Trigger startup configuration")
	}
	if err := parent.Check(); err != nil {
		return err
	}
	parent.OnSettled(func() error { return supervisor.RecordTriggerSettlement(stateDir, id, generation) })
	control := &managed.Control{Generation: generation, Token: input.Token, CheckParent: parent.Check}
	output := parent.Output(cmd.OutOrStdout())
	dir := filepath.Join(stateDir, "triggers", id)
	validate := func(raw string) error {
		_, err := loadSupervisedTrigger(spec, raw, dir, origin, nil)
		return err
	}
	config, err := managed.Open(dir, triggerSeed(spec.Seed), validate, parent.Lock)
	if errors.Is(err, childproc.ErrLockHeld) {
		return errors.Join(err, control.Publish(output, "", "slot_conflict"))
	}
	if err != nil {
		return errors.Join(err, control.Publish(output, "", "configuration_unavailable"))
	}
	raw, revision, err := config.Begin()
	if revision == 0 {
		return errors.Join(err, control.Publish(output, "", "configuration_unavailable"))
	}
	control.Config, control.Revision = config, revision
	if err == nil {
		err = serveSupervisedTrigger(ctx, spec, raw, dir, origin, input, control, output)
	}
	if err != nil && ctx.Err() == nil {
		return errors.Join(err, config.Finish(revision, "startup_failed"))
	}
	return err
}

func serveSupervisedTrigger(ctx context.Context, spec supervisor.TriggerSpec, raw, dir, origin string, input managedTriggerConfig, control *managed.Control, output io.Writer) error {
	component, err := loadSupervisedTrigger(spec, raw, dir, origin, control)
	if err != nil {
		return err
	}
	if githubComponent, ok := component.(github.Component); ok {
		token, err := githubComponent.ResolveUpstreamToken(ctx)
		if err != nil {
			return err
		}
		core := coreserver.Config{DataDir: filepath.Join(filepath.Dir(filepath.Dir(dir)), "core")}
		if sha256.Sum256([]byte(token)) == input.OperatorHash {
			return errors.New("GitHub credential must be distinct from the Supervisor credential")
		}
		if err := core.CheckUpstreamToken(token, input.CoreCredential); err != nil {
			return err
		}
		component = githubComponent.WithUpstreamToken(token)
	}
	if err := os.Setenv("SUPERAGENT_TRIGGER_TOKEN", input.CoreCredential); err != nil {
		return err
	}
	return component.Serve(ctx, output)
}

func loadSupervisedTrigger(spec supervisor.TriggerSpec, raw, dir, origin string, control *managed.Control) (triggerComponent, error) {
	input := strings.NewReader(raw)
	switch spec.Kind {
	case triggerDWS:
		return dws.LoadSupervised(spec.Seed, input, origin, managed.DatabasePath(dir), control)
	case triggerGitHub:
		component, err := github.LoadSupervised(spec.Seed, input, origin, managed.DatabasePath(dir), control)
		if err != nil {
			return nil, err
		}
		tokenPath := component.Describe().UpstreamTokenFile
		deployment := filepath.Dir(filepath.Dir(dir))
		resolved, err := resolveComposePath(tokenPath)
		relative, relErr := filepath.Rel(deployment, resolved)
		if err != nil || relErr != nil || resolved != tokenPath || filepath.IsLocal(relative) {
			return nil, model.Problem("invalid_argument", "GitHub auth.tokenFile must be outside the deployment without aliases")
		}
		if info, err := os.Lstat(tokenPath); err == nil && (!info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1) {
			return nil, model.Problem("invalid_argument", "GitHub auth.tokenFile must be a regular file without aliases")
		}
		return component, nil
	default:
		return nil, model.Problem("invalid_argument", "unknown Trigger kind")
	}
}

func triggerSeed(path string) func() (string, error) {
	return func() (string, error) {
		resolved, err := filepath.EvalSymlinks(path)
		info, statErr := os.Lstat(path)
		if err != nil || resolved != path || statErr != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			return "", errors.New("Trigger bootstrap file is unavailable or aliased")
		}
		data, err := readPrivateRegularFile(path, corehttp.MaxConfigBytes, false)
		return string(data), err
	}
}

func offlineTriggerConfiguration(stateDir, id string, spec supervisor.TriggerSpec, origin string, update *corehttp.ConfigUpdate) (view corehttp.ConfigView, result error) {
	dir := filepath.Join(stateDir, "triggers", id)
	validate := func(raw string) error {
		_, err := loadSupervisedTrigger(spec, raw, dir, origin, nil)
		return err
	}
	result = managed.WithOffline(dir, triggerSeed(spec.Seed), validate, func(config *managed.Configuration) error {
		if update == nil {
			view = config.Read()
			return nil
		}
		var err error
		view, err = config.Save(*update)
		return err
	})
	return view, result
}

func newOfflineTriggerConfig() *cobra.Command {
	var dir string
	command := &cobra.Command{Use: "trigger-config", Short: "Read or save stopped Trigger configuration without a running Supervisor"}
	command.PersistentFlags().StringVar(&dir, "state-dir", "", "Existing Supervisor deployment directory")
	_ = command.MarkPersistentFlagRequired("state-dir")
	for _, action := range []string{"read", "save"} {
		var inputPath string
		var expectedRevision uint64
		subcommand := &cobra.Command{Use: action + " ID", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			id := args[0]
			if !supervisor.ValidTriggerID(id) {
				return model.Problem("invalid_argument", "invalid Trigger ID")
			}
			stateDir, err := filepath.Abs(dir)
			if err != nil {
				return err
			}
			var update *corehttp.ConfigUpdate
			if action == "save" {
				data, err := readPrivateRegularFile(inputPath, corehttp.MaxConfigBytes, false)
				if err != nil {
					return err
				}
				update = &corehttp.ConfigUpdate{ExpectedRevision: &expectedRevision, ConfigYAML: string(data)}
			}
			return supervisor.WithStoppedTrigger(stateDir, id, func(spec supervisor.TriggerSpec) error {
				view, err := offlineTriggerConfiguration(stateDir, id, spec, "http://"+supervisorListen, update)
				if err != nil {
					return err
				}
				return json.NewEncoder(cmd.OutOrStdout()).Encode(view)
			})
		}}
		if action == "save" {
			subcommand.Flags().StringVar(&inputPath, "file", "", "Replacement Trigger YAML (credential references only)")
			subcommand.Flags().Uint64Var(&expectedRevision, "expected-revision", 0, "Expected saved configuration revision")
			_ = subcommand.MarkFlagRequired("file")
			_ = subcommand.MarkFlagRequired("expected-revision")
		}
		command.AddCommand(subcommand)
	}
	return command
}
