//go:build linux

package main

import (
	"os"
	"runtime"
	"strconv"
	"syscall"
	"unsafe"
)

type linuxSchedAttr struct {
	size     uint32
	policy   uint32
	flags    uint64
	nice     int32
	priority uint32
	runtime  uint64
	deadline uint64
	period   uint64
}

const (
	ioprioWhoPgrp   = 2
	ioprioClassIdle = 3 << 13
	linuxSchedIdle  = 5
)

func linuxBackgroundSyscalls() (sysIoprioSet, sysSchedSetattr uintptr, ok bool) {
	switch runtime.GOARCH {
	case "amd64":
		return 251, 314, true
	case "arm64":
		return 30, 274, true
	default:
		return 0, 0, false
	}
}

// lowerBackgroundPriority puts the entire process group and every pre-existing
// Go runtime OS thread (TID) into SCHED_IDLE + Nice 19 + IOPRIO_CLASS_IDLE.
// Raw syscall.Setpriority(PRIO_PROCESS, 0, ...) on Linux only affects the
// calling TID (golang/go#1435), leaving most Go runtime M threads at Nice 0.
func lowerBackgroundPriority() {
	_ = syscall.Setpriority(syscall.PRIO_PGRP, 0, warmupNice)
	sysIoprio, sysSched, hasRaw := linuxBackgroundSyscalls()
	if hasRaw {
		_, _, _ = syscall.RawSyscall(sysIoprio, ioprioWhoPgrp, 0, ioprioClassIdle)
	}

	attr := linuxSchedAttr{
		size:   uint32(unsafe.Sizeof(linuxSchedAttr{})),
		policy: linuxSchedIdle,
	}
	entries, err := os.ReadDir("/proc/self/task")
	if err != nil {
		_ = syscall.Setpriority(syscall.PRIO_PROCESS, 0, warmupNice)
		if hasRaw {
			_, _, _ = syscall.RawSyscall(sysSched, 0, uintptr(unsafe.Pointer(&attr)), 0)
		}
		return
	}
	for _, ent := range entries {
		tid, err := strconv.Atoi(ent.Name())
		if err != nil || tid <= 0 {
			continue
		}
		_ = syscall.Setpriority(syscall.PRIO_PROCESS, tid, warmupNice)
		if hasRaw {
			_, _, _ = syscall.RawSyscall(sysSched, uintptr(tid), uintptr(unsafe.Pointer(&attr)), 0)
		}
	}
}
