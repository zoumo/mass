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

func resolveMassd(ctx context.Context, config *coreserver.Config, shared, composed bool) error {
	if !shared {
		return nil
	}
	if composed || config.Massd != nil || config.Runtimes != nil {
		return errors.New("--shared-massd cannot be used with Compose, explicit massd, or embedded runtimes")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	sharedRoot, err := resolveComposePath(filepath.Join(home, ".massd"))
	if err != nil {
		return err
	}
	for _, path := range [...]string{config.DataDir, config.Sessions.Router.Workspace} {
		physical, err := resolveComposePath(path)
		if err != nil {
			return err
		}
		root := sharedRoot
		if runtime.GOOS == "darwin" {
			root, physical = strings.ToLower(root), strings.ToLower(physical)
		}
		if root == physical || composePathWithin(root, physical) || composePathWithin(physical, root) {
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
