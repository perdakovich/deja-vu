//go:build !windows

package main

import (
	"os"
	"runtime"
	"strconv"
	"testing"
)

// warmupNice is how far down the background index moves itself.
const warmupNice = 19

// takeWarmupBudget limits detached warmups and hook refreshes that build the index.
func takeWarmupBudget() {
	if os.Getenv("DEJA_WARMUP_SENTINEL") == "" && os.Getenv("DEJA_HOOK_REFRESH") == "" && os.Getenv("DEJA_HOOK_EMBED") == "" {
		return
	}
	// Half the cores, at least one, and never more than the eight a bucket
	// write already uses: past that the index pass is waiting on the disk.
	if os.Getenv("GOMAXPROCS") == "" {
		n := min(max(runtime.NumCPU()/2, 1), 8)
		runtime.GOMAXPROCS(n)
		// For anything this process spawns of its own.
		_ = os.Setenv("GOMAXPROCS", strconv.Itoa(n))
	}
	if !testing.Testing() {
		lowerBackgroundPriority()
	}
}
