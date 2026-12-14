package sources

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWalAtRestTreatsZeroByteWALAsImmutableWithoutTouchingSHM(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 not installed")
	}
	dir := t.TempDir()
	db := filepath.Join(dir, "store.db")
	mk := exec.CommandContext(t.Context(), "sqlite3", db,
		"pragma journal_mode=wal; create table t(x); insert into t values(7);")
	if out, err := mk.CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v: %s", err, out)
	}

	// Simulate the post-checkpoint resting state Cursor/Hermes leave behind:
	// a 0-byte -wal and a 32 KiB -shm file.
	if err := os.WriteFile(db+"-wal", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(db+"-shm", make([]byte, 32768), 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	if err := os.Chtimes(db+"-shm", past, past); err != nil {
		t.Fatal(err)
	}

	if !walAtRest(db) {
		t.Fatal("walAtRest = false for 0-byte -wal, want true")
	}
	target := sqliteTarget(db)
	if !strings.Contains(target, "immutable=1") {
		t.Fatalf("sqliteTarget = %q, want immutable=1 for 0-byte -wal", target)
	}

	out, err := sqliteOutput(db, "select x from t")
	if err != nil {
		t.Fatalf("sqliteOutput: %v", err)
	}
	if strings.TrimSpace(string(out)) != "7" {
		t.Fatalf("sqliteOutput = %q, want 7", strings.TrimSpace(string(out)))
	}

	fi, err := os.Stat(db + "-shm")
	if err != nil {
		t.Fatalf("stat -shm: %v", err)
	}
	if !fi.ModTime().Equal(past) {
		t.Fatalf("-shm mtime mutated by immutable read: got %v, want %v", fi.ModTime(), past)
	}

	// Non-empty -wal MUST NOT be treated as immutable so live WAL frames remain visible.
	if err := os.WriteFile(db+"-wal", []byte("non-empty-wal-frames"), 0o600); err != nil {
		t.Fatal(err)
	}
	if walAtRest(db) {
		t.Fatal("walAtRest = true for non-empty -wal, want false")
	}
	if got := sqliteTarget(db); got != db {
		t.Fatalf("sqliteTarget with non-empty -wal = %q, want raw path %q", got, db)
	}
}
