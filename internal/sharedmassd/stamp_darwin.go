package sharedmassd

import "syscall"

func changeTimeNS(info *syscall.Stat_t) int64 { return info.Ctimespec.Nano() }
