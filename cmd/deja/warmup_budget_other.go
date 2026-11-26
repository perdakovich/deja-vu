//go:build !windows && !linux

package main

import "syscall"

func lowerBackgroundPriority() {
	_ = syscall.Setpriority(syscall.PRIO_PGRP, 0, warmupNice)
	_ = syscall.Setpriority(syscall.PRIO_PROCESS, 0, warmupNice)
}
