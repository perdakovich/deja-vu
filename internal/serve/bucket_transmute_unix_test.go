//go:build unix

package serve

import (
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/policy"
)

func TestUnixFIFONonBlockingAndSymlinkLivePolicyGuards(t *testing.T) {
	tmp, indexDir, _ := hermeticServeEnv(t)
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

	fifoJSONL := filepath.Join(tmp, "trap.jsonl")
	if err := syscall.Mkfifo(fifoJSONL, 0o600); err != nil {
		t.Fatalf("mkfifo jsonl: %v", err)
	}
	fifoCRV := filepath.Join(tmp, "trap.crv")
	if err := syscall.Mkfifo(fifoCRV, 0o600); err != nil {
		t.Fatalf("mkfifo crv: %v", err)
	}

	// 1. ParseCarveFrontmatter & parseCarveTranscriptFallback never block on FIFOs.
	done := make(chan struct{})
	go func() {
		defer close(done)
		if m := ParseCarveFrontmatter(fifoCRV); m != (CarveMeta{}) {
			t.Errorf("ParseCarveFrontmatter(FIFO) = %+v, want empty", m)
		}
		if _, ok := parseCarveTranscriptFallback("gemini-web", fifoCRV); ok {
			t.Error("parseCarveTranscriptFallback(FIFO) = true, want false")
		}
	}()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("ParseCarveFrontmatter or parseCarveTranscriptFallback blocked on FIFO")
	}

	// 2. Parent-directory symlink live-policy bypass guard across Engine.Open, openBucket, openTransmute, and parseCarveTranscriptFallback.
	secretDir := filepath.Join(tmp, "secret-corp", "chat")
	if err := os.MkdirAll(secretDir, 0o755); err != nil {
		t.Fatal(err)
	}
	realJSONL := filepath.Join(secretDir, "s1.jsonl")
	if err := os.WriteFile(realJSONL, []byte(`{"type":"user","message":{"role":"user","content":"secret"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	realCRV := filepath.Join(secretDir, "c1.crv")
	if err := os.WriteFile(realCRV, []byte("---yaml\nid: \"gemini:c1\"\ncanonical_url: \"https://gemini.google.com/app/c1\"\n---\n::: turn\n::: user\nhi\n:::\n::: model\nyo\n:::\n:::\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	benignLink := filepath.Join(tmp, "public-alias")
	if err := os.Symlink(secretDir, benignLink); err != nil {
		t.Fatal(err)
	}
	aliasedJSONL := filepath.Join(benignLink, "s1.jsonl")
	aliasedCRV := filepath.Join(benignLink, "c1.crv")

	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatal(err)
	}
	eng, err := NewEngine(Config{
		IndexDir: indexDir,
		ReadOnly: true,
		Launcher: &mockLauncher{},
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	addSyntheticCatalog(eng, index.SessionMeta{ID: "fifo-1", Harness: "claude", Path: fifoJSONL, Updated: now})
	addSyntheticCatalog(eng, index.SessionMeta{ID: "sym-pol-1", Harness: "claude", Project: "public", Path: aliasedJSONL, Updated: now})
	addSyntheticCatalog(eng, index.SessionMeta{ID: "sym-crv-1", Harness: "gemini-web", Project: "public", Path: aliasedCRV, Updated: now})

	// FIFO bucket open returns 422 immediately without blocking.
	if _, status, berr := eng.Open(t.Context(), OpenRequest{Harness: "claude", ID: "fifo-1", Target: "bucket"}); berr == nil || status != http.StatusUnprocessableEntity {
		t.Fatalf("FIFO bucket open = (%d, %v), want 422", status, berr)
	}

	// Update policy.json AFTER snapshot load to ignore "**/secret-corp/**": symlinked alias must 404 on terminal, bucket, AND transmute!
	polPath := filepath.Join(tmp, "policy.json")
	if err := os.WriteFile(polPath, []byte(`{"ignore":["**/secret-corp/**"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_POLICY_FILE", polPath)
	_ = policy.Load()

	for _, target := range []string{"terminal", "bucket", "transmute"} {
		if _, status, oerr := eng.Open(t.Context(), OpenRequest{Harness: "claude", ID: "sym-pol-1", Target: target}); oerr == nil || status != http.StatusNotFound {
			t.Errorf("symlinked policy-ignored path on target %q = (%d, %v), want 404", target, status, oerr)
		}
	}
	if _, ok := parseCarveTranscriptFallback("gemini-web", aliasedCRV); ok {
		t.Error("parseCarveTranscriptFallback bypassed policy via parent-directory symlink")
	}
}
