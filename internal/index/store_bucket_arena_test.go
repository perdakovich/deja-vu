package index

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestReadBucketDirSingleArenaAllocsAndBounds(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "arena.bin")

	const tokenCount = 2000
	data := make(map[string][]posting, tokenCount)
	for i := range tokenCount {
		tok := fmt.Sprintf("tarena_token_%05d", i)
		data[tok] = []posting{{Off: int64((i + 1) * 16), Sid: uint32(i % 17)}}
	}
	if err := writeBucket(path, data); err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}

	entries, err := readBucketDir(f, fi)
	if err != nil {
		t.Fatalf("readBucketDir failed: %v", err)
	}
	if len(entries) != tokenCount {
		t.Fatalf("readBucketDir returned %d entries, want %d", len(entries), tokenCount)
	}

	allocs := testing.AllocsPerRun(20, func() {
		if _, seekErr := f.Seek(0, 0); seekErr != nil {
			t.Fatal(seekErr)
		}
		got, rerr := readBucketDir(f, fi)
		if rerr != nil || len(got) != tokenCount {
			t.Fatalf("readBucketDir = %d, %v", len(got), rerr)
		}
	})
	// O(1) allocations per file (bufio.Reader + entries slice + byte arena + string arena),
	// down from 2*tokenCount (4,000+) per-token allocations.
	if allocs > 16 {
		t.Fatalf("readBucketDir allocated %.1f objects for %d tokens, want O(1) <= 16", allocs, tokenCount)
	}

	// Cumulative token-length overflow: individual ln <= fileSize, but sum exceeds fileSize.
	var cumTok bytes.Buffer
	cumTok.Write(bucketMagic)
	var scratch [binary.MaxVarintLen64]byte
	cumTok.Write(scratch[:binary.PutUvarint(scratch[:], 3)])
	for range 3 {
		cumTok.Write(scratch[:binary.PutUvarint(scratch[:], 24)])
		cumTok.WriteString("t01234567890123456789012")
		cumTok.Write(scratch[:binary.PutUvarint(scratch[:], 1)])
	}
	// Truncate into the third token so ln <= fileSize holds on entry 1 & 2,
	// while cumulative bounds reject entry 3 cleanly as errCorruptIndex.
	truncBytes := cumTok.Bytes()[:len(cumTok.Bytes())-10]
	truncPath := filepath.Join(dir, "cum-tok.bin")
	if err := os.WriteFile(truncPath, truncBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, cf, cerr := openBucketDir(truncPath); cerr == nil || !errors.Is(cerr, errCorruptIndex) {
		if cf != nil {
			_ = cf.Close()
		}
		t.Fatalf("cumulative truncated token dir err = %v, want errCorruptIndex", cerr)
	}

	// Cumulative posting-block overflow: each block size <= fileSize individually,
	// but their running sum exceeds fileSize.
	var cumPost bytes.Buffer
	cumPost.Write(bucketMagic)
	cumPost.Write(scratch[:binary.PutUvarint(scratch[:], 2)])
	for _, tok := range []string{"taaa", "tbbb"} {
		cumPost.Write(scratch[:binary.PutUvarint(scratch[:], uint64(len(tok)))])
		cumPost.WriteString(tok)
		cumPost.Write(scratch[:binary.PutUvarint(scratch[:], 20)])
	}
	cumPost.Write(make([]byte, 25)) // total fileSize > 20, < dirLen+40
	cumPostPath := filepath.Join(dir, "cum-post.bin")
	if err := os.WriteFile(cumPostPath, cumPost.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, pf, perr := openBucketDir(cumPostPath); perr == nil || !errors.Is(perr, errCorruptIndex) {
		if pf != nil {
			_ = pf.Close()
		}
		t.Fatalf("cumulative posting block overflow err = %v, want errCorruptIndex", perr)
	}
}

func BenchmarkReadBucketDirArena(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "bench.bin")
	const tokenCount = 2000
	data := make(map[string][]posting, tokenCount)
	for i := range tokenCount {
		tok := fmt.Sprintf("tbench_token_%05d", i)
		data[tok] = []posting{{Off: int64((i + 1) * 16), Sid: uint32(i % 31)}}
	}
	if err := writeBucket(path, data); err != nil {
		b.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := f.Seek(0, 0); err != nil {
			b.Fatal(err)
		}
		entries, err := readBucketDir(f, fi)
		if err != nil || len(entries) != tokenCount {
			b.Fatalf("entries=%d err=%v", len(entries), err)
		}
	}
}
