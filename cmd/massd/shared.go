package main

import (
	"errors"

	"github.com/spf13/cobra"

	"github.com/zoumo/mass/internal/sharedmassd"
	"github.com/zoumo/mass/massd/pkg/massd"
	"github.com/zoumo/mass/massd/pkg/service"
)

func addSharedCommands(root *cobra.Command) {
	root.AddCommand(&cobra.Command{
		Use: sharedmassd.ServeCommand + " VERSION", Hidden: true, Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) (result error) {
			owner, err := sharedmassd.Adopt(args[0])
			if err != nil {
				return err
			}
			defer func() { result = errors.Join(result, owner.Close()) }()
			return run(cmd.Context(), options{
				local: owner, Socket: owner.Socket, Data: owner.DataRoot, TokenFile: owner.TokenFile,
				SessionIdleTimeout: service.DefaultSessionIdleTimeout, WriteTimeout: massd.DefaultWriteTimeout,
			})
		},
	})
	shared := &cobra.Command{Use: "shared", Short: "Operate the current user's shared massd"}
	shared.AddCommand(&cobra.Command{
		Use: "stop", Short: "Stop the verified shared instance without signaling a PID", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return sharedmassd.Stop(cmd.Context()) },
	})
	root.AddCommand(shared)
}
