package sources

import (
	"testing"
	"time"
)

func TestZstdCmdContextRespectsStoreTimeout(t *testing.T) {
	t.Setenv("DEJA_STORE_TIMEOUT", "2s")
	ctx, cancel := zstdCmdContext()
	defer cancel()
	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("expected deadline when DEJA_STORE_TIMEOUT=2s")
	}
	rem := time.Until(deadline)
	if rem <= 0 || rem > 3*time.Second {
		t.Fatalf("unexpected remaining deadline: %v", rem)
	}

	t.Setenv("DEJA_STORE_TIMEOUT", "0")
	ctxUnbounded, cancelUnbounded := zstdCmdContext()
	defer cancelUnbounded()
	if _, ok := ctxUnbounded.Deadline(); ok {
		t.Fatal("expected no deadline when DEJA_STORE_TIMEOUT=0")
	}
}
