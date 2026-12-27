package supervisor

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/zoumo/mass/internal/childproc"
)

type slotKey struct {
	Role string `json:"role"`
	ID   string `json:"id,omitempty"`
}

func (slot slotKey) paths(dir string) (proof, lock string) {
	if slot.Role == "trigger" && ValidTriggerID(slot.ID) {
		return triggerSettlementFile(slot.ID), filepath.Join(dir, "triggers", slot.ID, ".trigger.lock")
	}
	if slot.ID == "" {
		switch slot.Role {
		case "core":
			return settlementFile, filepath.Join(dir, "core", ".core.lock")
		case "watchdog":
			return watchdogSettlementFile, filepath.Join(dir, "watchdog", ".watchdog.lock")
		}
	}
	return "", ""
}

type launchPhase string

const (
	launchPrepared launchPhase = "prepared"
	launchAdmitted launchPhase = "admitted"
	launchRevoked  launchPhase = "revoked"
	launchSettled  launchPhase = "settled"
)

type launchProof struct {
	slotKey
	DeploymentID string      `json:"deploymentId,omitempty"`
	Generation   string      `json:"generation"`
	Phase        launchPhase `json:"phase,omitempty"`
	ParentPID    int         `json:"parentPid,omitempty"`
	PID          int         `json:"pid,omitempty"`
}

func (proof launchProof) matches(deploymentID string, slot slotKey, generation string) bool {
	return proof.DeploymentID == deploymentID && proof.slotKey == slot &&
		proof.Generation == generation && generationPattern.MatchString(generation) && proof.ParentPID > 1
}

func readLaunchProof(dir, name string) (launchProof, bool) {
	var proof launchProof
	ok := readLaunchJSON(filepath.Join(dir, name), 1024, &proof, true)
	return proof, ok
}

func readLaunchJSON(path string, limit int64, target any, strict bool) bool {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || (limit > 0 && info.Size() > limit) || info.Mode().Perm() != 0o600 {
		return false
	}
	stat := info.Sys().(*syscall.Stat_t)
	if stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 {
		return false
	}
	var input io.Reader = file
	if limit > 0 {
		input = io.LimitReader(file, limit+1)
	}
	decoder := json.NewDecoder(input)
	if strict {
		decoder.DisallowUnknownFields()
	}
	return decoder.Decode(target) == nil && decoder.Decode(new(any)) == io.EOF
}

func prepareLaunch(dir, deploymentID string, slot slotKey, generation string) error {
	name, _ := slot.paths(dir)
	return saveJSON(dir, name, launchProof{
		slotKey: slot, DeploymentID: deploymentID, Generation: generation, Phase: launchPrepared, ParentPID: os.Getpid(),
	})
}

func safeSlotLock(dir, lock string) bool {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
		return false
	}
	resolved, err := filepath.EvalSymlinks(filepath.Dir(dir))
	if err != nil || resolved != filepath.Dir(dir) {
		return false
	}
	for path := filepath.Dir(lock); ; path = filepath.Dir(path) {
		info, err := os.Lstat(path)
		if !errors.Is(err, os.ErrNotExist) || path == dir {
			if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 ||
				info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
				return false
			}
		}
		if path == dir {
			return true
		}
	}
}

func LockManagedComponent(parent *childproc.Parent, dir, role, id, generation, path string) error {
	slot := slotKey{Role: role, ID: id}
	name, lock := slot.paths(dir)
	if lock == "" || lock != path || !safeSlotLock(dir, lock) {
		return errors.New("invalid managed slot lock identity")
	}
	if err := parent.Lock(lock); err != nil {
		return err
	}
	proof, err := admitLaunch(dir, name, slot, generation, os.Getppid())
	if err != nil {
		return err
	}
	parent.OnSettled(func() error {
		proof.Phase = launchSettled
		proof.PID = os.Getpid()
		return saveJSON(dir, name, proof)
	})
	return parent.Check()
}

func admitLaunch(dir, name string, slot slotKey, generation string, parentPID int) (launchProof, error) {
	var state intent
	if !readLaunchJSON(filepath.Join(dir, stateFile), 0, &state, false) ||
		state.DeploymentID == "" || state.Revision == 0 || state.Restarts == nil {
		return launchProof{}, errors.New("managed deployment launch state unavailable")
	}
	unsettled, blocked := state.Unsettled, state.CleanupBlocked
	switch slot.Role {
	case "trigger":
		record := state.Triggers[slot.ID]
		unsettled, blocked = record.Unsettled, record.CleanupBlocked
	case "watchdog":
		if state.Watchdog == nil {
			return launchProof{}, errors.New("managed Watchdog is not enrolled")
		}
		unsettled, blocked = state.Watchdog.Unsettled, state.Watchdog.CleanupBlocked
	}
	proof, ok := readLaunchProof(dir, name)
	if !ok || blocked || unsettled != generation || !proof.matches(state.DeploymentID, slot, generation) ||
		proof.Phase != launchPrepared || proof.PID != 0 || proof.ParentPID != parentPID {
		return launchProof{}, errors.New("managed generation has no pending admission")
	}
	proof.Phase = launchAdmitted
	return proof, saveJSON(dir, name, proof)
}

func recoverLaunch(dir, deploymentID string, slot slotKey, generation string) bool {
	name, path := slot.paths(dir)
	proof, ok := readLaunchProof(dir, name)
	if !ok || proof.Generation != generation {
		return false
	}
	if proof.Phase == "" && proof.DeploymentID == "" && proof.slotKey == (slotKey{}) && proof.ParentPID == 0 {
		return exitedReceipt(proof.PID)
	}
	if !proof.matches(deploymentID, slot, generation) {
		return false
	}
	if proof.Phase == launchSettled {
		return exitedReceipt(proof.PID)
	}
	if proof.PID != 0 || (proof.Phase != launchPrepared && proof.Phase != launchRevoked) || !safeSlotLock(dir, path) {
		return false
	}
	lock, err := childproc.LockFile(path)
	if err != nil {
		return false
	}
	defer lock.Close()
	current, ok := readLaunchProof(dir, name)
	if !ok || current != proof {
		return false
	}
	current.Phase = launchRevoked
	return saveJSON(dir, name, current) == nil
}

func exitedReceipt(pid int) bool {
	return pid > 1 && errors.Is(unix.Kill(pid, 0), unix.ESRCH)
}
