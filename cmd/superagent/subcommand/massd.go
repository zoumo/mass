package subcommand

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/zoumo/mass/internal/sharedmassd"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
)

func connectSharedMASS(ctx context.Context, config *coreserver.Config) error {
	if config.Massd != nil {
		return errors.New("--shared-massd cannot be used with explicit massd")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	sharedRoot, err := resolveStatePath(filepath.Join(home, ".massd"))
	if err != nil {
		return err
	}
	for _, path := range [...]string{config.DataDir, config.Sessions.Router.Workspace} {
		physical, err := resolveStatePath(path)
		if err != nil {
			return err
		}
		root := sharedRoot
		if runtime.GOOS == "darwin" {
			root, physical = strings.ToLower(root), strings.ToLower(physical)
		}
		if root == physical || statePathWithin(root, physical) || statePathWithin(physical, root) {
			return fmt.Errorf("configured Core path %s overlaps the shared massd directory %s", path, sharedRoot)
		}
	}
	connection, err := sharedmassd.Ensure(ctx)
	if err != nil {
		return err
	}
	config.Massd = coreserver.NewSharedMassdConfig(connection.Endpoint, connection.Socket, connection.TokenFile, connection.Version)
	return nil
}
