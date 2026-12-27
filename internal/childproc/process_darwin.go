package childproc

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

const zombie = 5

func checkObservation() error {
	_, err := readProcess(os.Getpid())
	return err
}

func readProcess(pid int) (processInfo, error) {
	process, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return processInfo{}, err
	}
	start := process.Proc.P_starttime
	return processInfo{
		parent: int(process.Eproc.Ppid), group: int(process.Eproc.Pgid),
		start: fmt.Sprintf("%d.%06d", start.Sec, start.Usec), exited: process.Proc.P_stat == zombie,
	}, nil
}

func groupIdle(group, ignorePID int) (bool, error) {
	processes, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", group)
	if err != nil {
		return false, err
	}
	for _, process := range processes {
		if int(process.Proc.P_pid) != ignorePID && process.Proc.P_stat != zombie {
			return false, nil
		}
	}
	return true, nil
}
