package testenv

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
)

type ObservedProcess struct {
	PID, Parent, Group  int
	State, Birth, Entry string
}

func ObserveProcesses(ctx context.Context) ([]ObservedProcess, error) {
	output, err := exec.CommandContext(ctx, "/bin/ps", "-ax", "-ww", "-o", "pid=,ppid=,pgid=,state=,lstart=,command=").Output()
	if err != nil {
		return nil, err
	}
	var processes []ObservedProcess
	for line := range strings.SplitSeq(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 10 {
			continue
		}
		pid, pidErr := strconv.Atoi(fields[0])
		parent, parentErr := strconv.Atoi(fields[1])
		group, groupErr := strconv.Atoi(fields[2])
		if pidErr == nil && parentErr == nil && groupErr == nil && pid > 1 && group > 1 {
			processes = append(processes, ObservedProcess{
				PID: pid, Parent: parent, Group: group, State: fields[3], Birth: strings.Join(fields[4:9], " "), Entry: strings.Join(fields[9:], " "),
			})
		}
	}
	return processes, nil
}
