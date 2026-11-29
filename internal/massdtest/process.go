package massdtest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// RunOwnedProcesses creates a package-local executable root, checks for
// processes running from it, and removes it even if setup or tests fail.
func RunOwnedProcesses(prefix string, run func(string) int) (code int) {
	root, err := os.MkdirTemp("", prefix)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Println("owned integration resource root:", root)
	defer func() {
		if err := cleanupProcesses(root); err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = 1
		}
		if err := os.RemoveAll(root); err != nil {
			fmt.Fprintln(os.Stderr, "FAIL remove owned integration resource root:", err)
			code = 1
		}
		if _, err := os.Stat(root); !os.IsNotExist(err) {
			fmt.Fprintln(os.Stderr, "FAIL owned integration resource root cleanup readback:", root, err)
			code = 1
		} else {
			fmt.Println("PASS owned integration resource root removed:", root)
		}
	}()
	return run(root)
}

func cleanupProcesses(root string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pids, err := ownedProcesses(ctx, root)
	if err != nil {
		return err
	}
	var result error
	if len(pids) != 0 {
		result = fmt.Errorf("FAIL: leaked owned child; cleanup SIGTERM sent (PIDs %v)", pids)
		for _, pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGTERM)
		}
		deadline := time.Now().Add(2 * time.Second)
		for len(pids) != 0 && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
			pids, err = ownedProcesses(ctx, root)
			if err != nil {
				return errors.Join(result, err)
			}
		}
		for _, pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		deadline = time.Now().Add(2 * time.Second)
		for len(pids) != 0 && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
			pids, err = ownedProcesses(ctx, root)
			if err != nil {
				return errors.Join(result, err)
			}
		}
		if len(pids) != 0 {
			return errors.Join(result, fmt.Errorf("FAIL owned process cleanup readback: %v", pids))
		}
	}
	fmt.Println("PASS no owned test-peer/application processes remain")
	return result
}

func ownedProcesses(ctx context.Context, root string) ([]int, error) {
	output, err := exec.CommandContext(ctx, "ps", "-ww", "-axo", "pid=,args=").Output()
	if err != nil {
		return nil, fmt.Errorf("FAIL process cleanup readback: %w", err)
	}
	var pids []int
	prefix := root + string(filepath.Separator)
	for line := range strings.SplitSeq(string(output), "\n") {
		pidText, args, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok || !strings.HasPrefix(strings.TrimSpace(args), prefix) {
			continue
		}
		pid, err := strconv.Atoi(pidText)
		if err != nil {
			return nil, fmt.Errorf("FAIL parse owned PID %q: %w", pidText, err)
		}
		pids = append(pids, pid)
	}
	return pids, nil
}
