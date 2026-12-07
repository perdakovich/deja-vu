package policy

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vshulcz/deja-vu/internal/atomicfile"
)

// Done records sessions a person has marked finished, keyed by canonical
// "harness:id", with when they marked them.
//
// Like settled.json, it lives beside policy.json rather than inside the derived
// index so `deja index --rebuild` preserves finished-work marks without writing
// synthetic promoted notes into notes.jsonl.
type Done map[string]time.Time

type doneFile struct {
	Sessions map[string]time.Time `json:"sessions"`
}

// DonePath returns where finished-session marks live, next to policy.json.
func DonePath() string {
	if p := strings.TrimSpace(os.Getenv("DEJA_DONE_FILE")); p != "" {
		return p
	}
	p := Path()
	if p == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(p), "done.json")
}

// NormalizeDoneKey canonicalizes a "harness:id" key (lowercasing harness while
// preserving session id case). Returns "" when either half is empty.
func NormalizeDoneKey(harness, id string) string {
	h := strings.ToLower(strings.TrimSpace(harness))
	sid := strings.TrimSpace(id)
	if h == "" || sid == "" {
		return ""
	}
	return h + ":" + sid
}

// LoadDone reads the finished-session ledger. A missing or malformed file
// marks nothing done.
func LoadDone() Done {
	p := DonePath()
	if p == "" {
		return nil
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var f doneFile
	if json.Unmarshal(b, &f) != nil || len(f.Sessions) == 0 {
		return nil
	}
	out := make(Done, len(f.Sessions))
	for rawKey, at := range f.Sessions {
		h, sid, ok := strings.Cut(rawKey, ":")
		if !ok {
			continue
		}
		if k := NormalizeDoneKey(h, sid); k != "" {
			out[k] = at
		}
	}
	return out
}

// Has reports whether (harness, id) is marked done.
func (d Done) Has(harness, id string) bool {
	if len(d) == 0 {
		return false
	}
	k := NormalizeDoneKey(harness, id)
	if k == "" {
		return false
	}
	_, ok := d[k]
	return ok
}

// At returns when (harness, id) was marked done, if present.
func (d Done) At(harness, id string) (time.Time, bool) {
	if len(d) == 0 {
		return time.Time{}, false
	}
	k := NormalizeDoneKey(harness, id)
	if k == "" {
		return time.Time{}, false
	}
	at, ok := d[k]
	return at, ok
}

// MarkDone records (harness, id) as done at at.
func MarkDone(harness, id string, at time.Time) error {
	k := NormalizeDoneKey(harness, id)
	if k == "" {
		return errors.New("harness and session id required")
	}
	if at.IsZero() {
		at = time.Now()
	}
	d := LoadDone()
	if d == nil {
		d = Done{}
	}
	d[k] = at.UTC().Truncate(time.Second)
	return writeDone(d)
}

// UnmarkDone clears the done mark on (harness, id) and reports whether one was present.
func UnmarkDone(harness, id string) (bool, error) {
	k := NormalizeDoneKey(harness, id)
	if k == "" {
		return false, errors.New("harness and session id required")
	}
	d := LoadDone()
	if _, ok := d[k]; !ok {
		return false, nil
	}
	delete(d, k)
	return true, writeDone(d)
}

func writeDone(d Done) error {
	p := DonePath()
	if p == "" {
		return errors.New("no home directory to keep done sessions in")
	}
	if d == nil {
		d = Done{}
	}
	b, err := json.MarshalIndent(doneFile{Sessions: d}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return atomicfile.Write(p, append(b, '\n'), 0o600)
}
