package massdtest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer/daemon"
)

const (
	// ParentFixtureDirEnv lets an intentionally failing child reuse its
	// parent's executables under a distinct process root.
	ParentFixtureDirEnv = "MASS_INTEGRATION_PARENT_FIXTURES"
	fixturePackage      = "github.com/zoumo/mass/massd/tests/testdata/integration"
)

// IntegrationFixtures installs the suite's executable paths in an owned
// process root. Test cases still own their processes, listeners, and data.
type IntegrationFixtures struct {
	Root, Codex, Claude, Daemon, CLI string
	parent                           string
	peers                            sync.Map // name -> func() (string, error)
}

// RunIntegrationFixtures prepares strict peers and, if needed, the two
// product commands. An offline CI bundle supplies all matching artifacts.
func RunIntegrationFixtures(prefix string, commands bool, run func(*IntegrationFixtures) int) int {
	return RunOwnedProcesses(prefix, func(root string) int {
		ctx, cancel := context.WithTimeout(context.Background(), 330*time.Second)
		fixtures, err := newIntegrationFixtures(ctx, root, commands)
		cancel()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return run(fixtures)
	})
}

func newIntegrationFixtures(ctx context.Context, root string, commands bool) (*IntegrationFixtures, error) {
	f := &IntegrationFixtures{Root: root, parent: os.Getenv(ParentFixtureDirEnv)}
	if f.parent == "" {
		f.parent = testpeer.SharedBinary("mass-integration")
	}
	var err error
	f.Codex, f.Claude, err = ProtocolPeers(ctx, root, f.parent)
	if err != nil {
		return nil, err
	}
	names := []string{"mass-testpeer-codex", "mass-testpeer-claude"}
	if commands {
		f.Daemon, err = f.executable(ctx, "massd", "github.com/zoumo/mass/cmd/massd")
		if err != nil {
			return nil, err
		}
		f.CLI, err = f.executable(ctx, "massctl", "github.com/zoumo/mass/cmd/massctl")
		if err != nil {
			return nil, err
		}
		names = append(names, "massd", "massctl")
	}
	for _, name := range names {
		hash, err := daemon.ExecutableSHA256(filepath.Join(f.Root, name))
		if err != nil {
			return nil, err
		}
		fmt.Printf("owned artifact %s sha256=%s\n", name, hash)
	}
	return f, nil
}

// ProtocolPeers installs the two launchers from one strict protocol executable.
// A nonempty parent supplies the executable. Otherwise testpeer uses the offline
// bundle when available and builds the peer on demand.
func ProtocolPeers(ctx context.Context, root, parent string) (codex, claude string, err error) {
	if parent != "" {
		codex, err = testpeer.Link(root, "codex", filepath.Join(parent, "mass-testpeer-codex"))
	} else {
		codex, err = testpeer.Build(ctx, root, "codex")
		if err == nil && testpeer.SharedBinary("mass-integration") == "" {
			fmt.Println("built integration binary github.com/zoumo/mass/superagent/integration/testsupport/testpeer/cmd/testpeer")
		}
	}
	if err != nil {
		return "", "", err
	}
	claude, err = testpeer.Link(root, "claude", filepath.Join(root, "mass-testpeer-codex"))
	return codex, claude, err
}

// Peer builds or installs a named native fixture once per suite.
func (f *IntegrationFixtures) Peer(ctx context.Context, name string) (string, error) {
	build, _ := f.peers.LoadOrStore(name, sync.OnceValues(func() (string, error) {
		if err := os.MkdirAll(filepath.Join(f.Root, "fixtures"), 0o700); err != nil {
			return "", err
		}
		return f.executable(ctx, filepath.Join("fixtures", name), fixturePackage+"/"+name)
	}))
	return build.(func() (string, error))()
}

// LinkPeer installs a peer at the per-case executable path. A repeated case
// can reuse its fixed path within the suite root.
func (f *IntegrationFixtures) LinkPeer(ctx context.Context, path, name string) error {
	source, err := f.Peer(ctx, name)
	if err != nil {
		return err
	}
	err = os.Link(source, path)
	if os.IsExist(err) {
		original, sourceErr := os.Stat(source)
		existing, pathErr := os.Stat(path)
		if sourceErr == nil && pathErr == nil && os.SameFile(original, existing) {
			return nil
		}
	}
	return err
}

func (f *IntegrationFixtures) executable(ctx context.Context, name, target string) (string, error) {
	path := filepath.Join(f.Root, name)
	if f.parent != "" {
		if err := testpeer.InstallBinary(filepath.Join(f.parent, name), path); err != nil {
			return "", fmt.Errorf("install %s into suite: %w", name, err)
		}
		return path, nil
	}
	cmd := exec.CommandContext(ctx, "go", "build", "-o", path, target)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build %s: %w\n%s", target, err, out)
	}
	fmt.Printf("built integration binary %s\n", target)
	return path, nil
}

// IntegrationTestData returns the shared massd protocol fixture directory from
// any test package in the checkout. It also supports directly run test binaries
// whose working directory is within the checkout.
func IntegrationTestData() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		path := filepath.Join(dir, "massd", "tests", "testdata", "integration")
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			return path, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("cannot locate MASS integration testdata from the test working directory")
		}
		dir = parent
	}
}
