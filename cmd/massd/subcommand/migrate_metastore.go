package subcommand

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/zoumo/mass/massd/pkg/metastore/backend"
)

const MigrateMetaStoreName = "migrate-metastore"

func MigrateMetaStore() *cobra.Command {
	var dir string
	cmd := &cobra.Command{
		Use:   MigrateMetaStoreName + " --data ABSOLUTE_DIR",
		Short: "Upgrade an offline SQLite MetaStore",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer cancel()
			if err := backend.MigrateSQLite(ctx, dir); err != nil {
				return err
			}
			_, err := fmt.Fprintln(cmd.OutOrStdout(), "SQLite MetaStore migration complete")
			return err
		},
	}
	cmd.Flags().StringVar(&dir, "data", "", "absolute path to an existing data directory")
	_ = cmd.MarkFlagRequired("data")
	return cmd
}
