package main

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

func TestMCPDispatchRunsAtLeastEightConcurrentReadCallsWithoutQueueing(t *testing.T) {
	if mcpWorkers < 8 {
		t.Fatalf("mcpWorkers = %d, want >= 8", mcpWorkers)
	}

	const concurrent = 8
	var entered atomic.Int32
	release := make(chan struct{})
	prev := mcpHandler
	mcpHandler = func(_ string, req rpcRequest) (any, int, string) {
		if entered.Add(1) == concurrent {
			close(release)
		}
		<-release
		return toolText("ok"), 0, ""
	}
	t.Cleanup(func() { mcpHandler = prev })

	setDeadline(t, 0)
	s := openMCPSession(t, t.TempDir())
	for i := range concurrent {
		s.call(100+i, fmt.Sprintf(`{"mode":"recall","query":"wave%d"}`, i))
	}

	select {
	case <-release:
	case <-time.After(5 * time.Second):
		t.Fatalf("only %d/%d concurrent read calls entered handler simultaneously (mcpWorkers=%d)", entered.Load(), concurrent, mcpWorkers)
	}

	seen := map[int]bool{}
	for range concurrent {
		got := s.next(5 * time.Second)
		if got == nil {
			t.Fatalf("missing reply after %v", seen)
		}
		seen[replyID(got)] = true
	}
	if len(seen) != concurrent {
		t.Fatalf("received %d distinct replies, want %d", len(seen), concurrent)
	}
	s.close()
}
