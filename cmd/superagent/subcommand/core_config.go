package subcommand

import (
	"encoding/json"
	"path/filepath"

	"github.com/spf13/cobra"

	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	"github.com/zoumo/mass/superagent/supervisor"
)

func offlineCoreConfiguration(coreDir, source, origin string, update *corehttp.ConfigUpdate) (view corehttp.ConfigView, result error) {
	initialized, err := coreserver.ComponentConfigInitialized(coreDir)
	if err != nil {
		return view, err
	}
	var seed string
	if !initialized {
		if source == "" {
			seed = "{}\n"
		} else if data, err := readPrivateRegularFile(source, corehttp.MaxConfigBytes, false); err == nil {
			seed = string(data)
		}
	}
	result = coreserver.WithOfflineComponentConfig(coreDir, coreConfigSource(coreDir, source), seed, origin, func(config *coreserver.ComponentConfig) error {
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

func newOfflineCoreConfig() *cobra.Command {
	var dir, source string
	command := &cobra.Command{Use: "core-config", Short: "Read or save Core configuration in a stopped deployment without a running Supervisor"}
	command.PersistentFlags().StringVar(&dir, "state-dir", "", "Existing deployment directory (default ~/.superagent)")
	command.PersistentFlags().StringVar(&source, "config", "", "Optional original Core bootstrap YAML path")
	for _, action := range []string{"read", "save"} {
		var inputPath string
		var expectedRevision uint64
		subcommand := &cobra.Command{Use: action, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			stateDir, err := deploymentDir(dir)
			if err != nil {
				return err
			}
			configPath := source
			if source != "" {
				configPath, err = filepath.Abs(source)
				if err != nil {
					return err
				}
			}
			var update *corehttp.ConfigUpdate
			if action == "save" {
				data, err := readPrivateRegularFile(inputPath, corehttp.MaxConfigBytes, false)
				if err != nil {
					return err
				}
				update = &corehttp.ConfigUpdate{ExpectedRevision: &expectedRevision, ConfigYAML: string(data)}
			}
			return supervisor.WithStoppedDeployment(stateDir, func() error {
				view, err := offlineCoreConfiguration(filepath.Join(stateDir, "core"), configPath, "http://"+supervisorListen, update)
				if err != nil {
					return err
				}
				return json.NewEncoder(cmd.OutOrStdout()).Encode(view)
			})
		}}
		if action == "save" {
			subcommand.Flags().StringVar(&inputPath, "file", "", "Replacement Core YAML (credential references only)")
			subcommand.Flags().Uint64Var(&expectedRevision, "expected-revision", 0, "Expected saved Core configuration revision")
			_ = subcommand.MarkFlagRequired("file")
			_ = subcommand.MarkFlagRequired("expected-revision")
		}
		command.AddCommand(subcommand)
	}
	return command
}
