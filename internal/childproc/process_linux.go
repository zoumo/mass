package childproc

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func checkObservation() error {
	_, err := readProcess(os.Getpid())
	return err
}

func readProcess(pid int) (processInfo, error) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return processInfo{}, err
	}
	end := strings.LastIndexByte(string(raw), ')')
	if end < 0 {
		return processInfo{}, fmt.Errorf("invalid stat for PID %d", pid)
	}
	fields := strings.Fields(string(raw[end+1:]))
	if len(fields) < 20 {
		return processInfo{}, fmt.Errorf("incomplete stat for PID %d", pid)
	}
	parent, parentErr := strconv.Atoi(fields[1])
	group, groupErr := strconv.Atoi(fields[2])
	if err := errors.Join(parentErr, groupErr); err != nil {
		return processInfo{}, err
	}
	return processInfo{parent: parent, group: group, start: fields[19], exited: fields[0] == "Z" || fields[0] == "X"}, nil
}

func groupIdle(group, ignorePID int) (bool, error) {
	directory, err := os.Open("/proc")
	if err != nil {
		return false, err
	}
	defer directory.Close()
	for {
		names, err := directory.Readdirnames(64)
		for _, name := range names {
			pid, err := strconv.Atoi(name)
			if err != nil || pid == ignorePID {
				continue
			}
			process, err := readProcess(pid)
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ESRCH) || errors.Is(err, os.ErrPermission) {
				continue
			}
			if err != nil {
				return false, err
			}
			if process.group == group && !process.exited {
				return false, nil
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return true, nil
			}
			return false, err
		}
	}
}
