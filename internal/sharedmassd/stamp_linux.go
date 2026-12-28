package sharedmassd

import (
	"syscall"

	"golang.org/x/sys/unix"
)

func changeTimeNS(info *syscall.Stat_t) int64 { return info.Ctim.Nano() }

func renameSocketExclusive(fromFD int, from string, toFD int, to string) error {
	return unix.Renameat2(fromFD, from, toFD, to, unix.RENAME_NOREPLACE)
}
