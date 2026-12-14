package embed

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/atomicfile"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/vault"
)

func init() {
	vault.RegisterMigrator("embed", migrateVectorSidecar)
}

func hasPlainSidecarHeader(raw []byte) bool {
	if len(raw) < 6 {
		return false
	}
	h := [4]byte(raw[:4])
	if h != magic && h != magicDJV2 && h != magicDJV3 {
		return false
	}
	ver := binary.LittleEndian.Uint16(raw[4:6])
	return ver >= 1 && ver <= sidecarVersion
}

func writeEncryptedSidecarBytes(path string, dek, payload []byte) error {
	return atomicfile.WriteStream(path, 0o600, func(w io.Writer) error {
		sw, swErr := vault.NewStreamWriter(w, dek, vault.DomainEmbed)
		if swErr != nil {
			return swErr
		}
		if _, wrErr := sw.Write(payload); wrErr != nil {
			return wrErr
		}
		return sw.Close()
	})
}

func zeroRemoveFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !info.IsDir() && info.Mode()&os.ModeSymlink == 0 && info.Size() > 0 {
		f, oErr := os.OpenFile(path, os.O_WRONLY, 0)
		if os.IsPermission(oErr) {
			_ = os.Chmod(path, 0o600)
			f, oErr = os.OpenFile(path, os.O_WRONLY, 0)
		}
		if oErr != nil {
			return oErr
		}
		zeros := make([]byte, min(info.Size(), 64<<10))
		var wErr error
		for left := info.Size(); left > 0; {
			n := min(left, int64(len(zeros)))
			if _, err := f.Write(zeros[:n]); err != nil {
				wErr = err
				break
			}
			left -= n
		}
		sErr := f.Sync()
		cErr := f.Close()
		if wErr != nil {
			return wErr
		}
		if sErr != nil {
			return sErr
		}
		if cErr != nil {
			return cErr
		}
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func sidecarFromOrphanWAL(walPath string) (Sidecar, bool, error) {
	data, err := os.ReadFile(walPath)
	if err != nil {
		if os.IsNotExist(err) {
			return Sidecar{}, false, nil
		}
		return Sidecar{}, false, err
	}
	defer clear(data)
	if len(data) == 0 {
		return Sidecar{}, false, nil
	}
	if len(data) < 12 || [4]byte(data[:4]) != walFileMagic || binary.LittleEndian.Uint16(data[4:6]) != walVersion {
		return Sidecar{}, false, errors.New("invalid vector WAL")
	}
	dim := int(binary.LittleEndian.Uint16(data[6:8]))
	modelName, mErr := readString(bytes.NewReader(data[8:]))
	if mErr != nil {
		return Sidecar{}, false, mErr
	}
	gen, cov, vecs, count := readWAL(walPath, modelName, dim)
	if count == 0 && gen == "" {
		return Sidecar{}, false, errors.New("corrupt or empty vector WAL")
	}
	car := Sidecar{
		Model:      modelName,
		Generation: gen,
		Dim:        dim,
		Covered:    cov,
		Version:    sidecarVersion,
		Vectors:    mergeBaseAndWALVectors(nil, vecs),
		djv2:       true,
		djv3:       true,
	}
	if len(car.Vectors) >= 2 && dim >= 2 {
		uniq := make([][]float32, 0, min(len(car.Vectors), 128))
		for _, v := range car.Vectors {
			uniq = append(uniq, v.Values)
			if len(uniq) >= 128 {
				break
			}
		}
		car.corpusSigma = computeCorpusSigma(uniq)
	}
	return car, true, nil
}

func migrateVectorSidecar(indexDir string, dek []byte) error {
	if len(dek) == 0 {
		return nil
	}
	walPath := WALPath(indexDir)
	walInfo, walStatErr := os.Lstat(walPath)
	if walStatErr != nil && !os.IsNotExist(walStatErr) {
		return walStatErr
	}
	hasWAL := walStatErr == nil
	if hasWAL && walInfo.IsDir() {
		return fmt.Errorf("embed WAL path %s is a directory", walPath)
	}

	path := Path(indexDir)
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			if !hasWAL {
				return nil
			}
			car, ok, wErr := sidecarFromOrphanWAL(walPath)
			if wErr != nil {
				return wErr
			}
			if ok {
				var folded bytes.Buffer
				if fErr := writeDJV3Stream(&folded, car); fErr != nil {
					return fErr
				}
				defer clear(folded.Bytes())
				if encErr := writeEncryptedSidecarBytes(path, dek, folded.Bytes()); encErr != nil {
					return encErr
				}
			}
			if rErr := zeroRemoveFile(walPath); rErr != nil {
				return rErr
			}
			invalidateReadMemo()
			return nil
		}
		return err
	}
	defer clear(raw)

	if sr, sErr := vault.NewStreamReader(bytes.NewReader(raw), dek, vault.DomainEmbed); sErr == nil {
		plain, cpErr := io.ReadAll(sr)
		if cpErr == nil {
			defer clear(plain)
			if !hasWAL {
				return nil
			}
			car, cErr := readPlainFileWithWAL(indexDir, plain)
			if cErr != nil {
				return cErr
			}
			var folded bytes.Buffer
			if fErr := writeDJV3Stream(&folded, car); fErr != nil {
				return fErr
			}
			defer clear(folded.Bytes())
			if encErr := writeEncryptedSidecarBytes(path, dek, folded.Bytes()); encErr != nil {
				return encErr
			}
			if rErr := zeroRemoveFile(walPath); rErr != nil {
				return rErr
			}
			invalidateReadMemo()
			return nil
		}
		clear(plain)
	}

	if !hasPlainSidecarHeader(raw) {
		if hasWAL {
			if rErr := zeroRemoveFile(walPath); rErr != nil {
				return rErr
			}
			invalidateReadMemo()
		}
		return nil
	}

	payload := raw
	var folded bytes.Buffer
	if hasWAL {
		car, cErr := readPlainFileWithWAL(indexDir, raw)
		if cErr != nil {
			return cErr
		}
		if fErr := writeDJV3Stream(&folded, car); fErr != nil {
			return fErr
		}
		defer clear(folded.Bytes())
		payload = folded.Bytes()
	}
	if wErr := writeEncryptedSidecarBytes(path, dek, payload); wErr != nil {
		return wErr
	}
	if hasWAL {
		if rErr := zeroRemoveFile(walPath); rErr != nil {
			return rErr
		}
	}
	invalidateReadMemo()
	return nil
}

// sidecarVersion 2 adds each vector's Ident; 3 drops the record's time from
// it. A version 1 file is still read, and its vectors are rekeyed on the next
// `deja embed` while the layout they were made for holds; a version 2 file is
// rekeyed by its own identity, wherever its records now sit.
const sidecarVersion uint16 = 3

var magic = [4]byte{'D', 'J', 'V', '1'}

// Vector is one record's embedding and where to find the record.
type Vector struct {
	Offset int64
	// Ident is the record's identity (RecordIdent), what finds the record
	// again once a rewrite of records.bin has moved every offset. Zero in a
	// vector from a version 1 sidecar.
	Ident    uint64
	Key      string
	Values   []float32
	textHash [16]byte
}

// RecordIdent names a record by what it holds rather than where it sits: its
// session, role and text. Any pass that rewrites records.bin moves the
// offsets, and a sidecar keyed by offset alone was thrown away and embedded
// again from zero, 45 minutes on a 112k-record store, often within the hour
// it was built (#4976). The text is hashed by its length and its first and
// last 256 bytes, which with the session is enough to tell records apart and
// keeps a lookup over every record cheap.
//
// The time stays out: a vector is made from the text alone, and a harness that
// writes no time per turn (Cursor without its <timestamp> block, Continue,
// Cline's fallback) dates its turns from the file's modification time, so
// every pass that grew the session gave each of its records a new identity
// and the next embed sent the whole session again.
func RecordIdent(r index.Record) uint64 {
	h := identHash()
	h.str(r.Key)
	h.str(r.Role)
	h.num(uint64(len(r.Text)))
	head, tail := r.Text, ""
	if len(head) > 256 {
		head = r.Text[:256]
		tail = r.Text[max(256, len(r.Text)-256):]
	}
	h.str(head)
	h.str(tail)
	return h.sum()
}

// recordIdentV2 is the identity a version 2 sidecar holds: the time in place
// of the tail. It is how those vectors find their records once, to be rekeyed.
func recordIdentV2(r index.Record) uint64 {
	h := identHash()
	text := r.Text
	if len(text) > 256 {
		text = text[:256]
	}
	h.str(r.Key)
	h.str(r.Role)
	h.num(uint64(r.Time.UnixNano()))
	h.num(uint64(len(r.Text)))
	h.str(text)
	return h.sum()
}

// fnv is FNV-1a by hand, without the allocations of hash/fnv and fmt.
type fnv uint64

func identHash() *fnv { h := fnv(14695981039346656037); return &h }

const fnvPrime = 1099511628211

func (h *fnv) str(s string) {
	for i := range len(s) {
		*h = (*h ^ fnv(s[i])) * fnvPrime
	}
	*h *= fnvPrime
}

func (h *fnv) num(n uint64) {
	for range 8 {
		*h = (*h ^ fnv(n&0xff)) * fnvPrime
		n >>= 8
	}
}

func (h *fnv) sum() uint64 {
	if *h != 0 {
		return uint64(*h)
	}
	return 1
}

// identOf is the identity function the vectors of a sidecar written as version
// were keyed with.
func identOf(version uint16) func(index.Record) uint64 {
	if version == 2 {
		return recordIdentV2
	}
	return RecordIdent
}

// keyed reports whether every vector carries its record's identity, so none
// depends on the offsets staying put.
func keyed(s Sidecar) bool {
	for _, v := range s.Vectors {
		if v.Ident == 0 {
			return false
		}
	}
	return true
}

// recordLookup finds the record a vector was made from: at its offset when
// the record there is still the one it names, and by identity once a rewrite
// has moved it. A version 1 vector names nothing and is trusted at its offset
// only while the index keeps the layout the sidecar was written for. Hashing
// every record costs about 30 ms over 100k, so the identity map is built only
// when a vector has moved, once per search.
type recordLookup struct {
	records  []index.OffsetRecord
	byOffset map[int64]index.OffsetRecord
	byIdent  map[uint64]index.OffsetRecord
	ident    func(index.Record) uint64
	layout   bool
}

func newRecordLookup(records []index.OffsetRecord, layout bool, ident func(index.Record) uint64) *recordLookup {
	l := &recordLookup{records: records, byOffset: make(map[int64]index.OffsetRecord, len(records)), layout: layout, ident: ident}
	for _, r := range records {
		l.byOffset[r.Offset] = r
	}
	return l
}

func (l *recordLookup) find(v Vector) (index.OffsetRecord, bool) {
	if r, ok := l.byOffset[v.Offset]; ok && r.Record.Key == v.Key {
		if (v.Ident == 0 && l.layout) || (v.Ident != 0 && l.ident(r.Record) == v.Ident) {
			return r, true
		}
	}
	if v.Ident == 0 {
		return index.OffsetRecord{}, false
	}
	if l.byIdent == nil {
		l.byIdent = make(map[uint64]index.OffsetRecord, len(l.records))
		for _, x := range l.records {
			id := l.ident(x.Record)
			if _, dup := l.byIdent[id]; !dup {
				l.byIdent[id] = x
			}
		}
	}
	r, ok := l.byIdent[v.Ident]
	return r, ok && r.Record.Key == v.Key
}

// Sidecar is the vectors file kept beside an index.
type Sidecar struct {
	Model, Generation string
	Dim               int
	Vectors           []Vector
	Covered           int
	// Version is the format the file was read in, which names the identity
	// its vectors hold. Zero means current.
	Version     uint16
	djv2        bool
	djv3        bool
	corpusSigma float32
	canaryIdent uint64
	canaryHash  [16]byte
	canaryVec   []float32
}

// CorpusSigma returns the empirical MAD of pairwise random cosine similarities
// recorded in a DJV2 sidecar header, or 0 for DJV1 / uncalibrated sidecars.
func (s Sidecar) CorpusSigma() float64 {
	if !s.djv2 || s.Version < 2 || s.corpusSigma <= 0 || math.IsNaN(float64(s.corpusSigma)) || math.IsInf(float64(s.corpusSigma), 0) {
		return 0
	}
	return float64(s.corpusSigma)
}

// Stale reports whether a sidecar was built for a different index than the one
// in dir. Vectors point at records by byte offset, and a rebuild moves them: a
// `deja forget` that dropped one session left every later offset shifted, so a
// vector still keyed to a session that survived resolved to a record belonging
// to another one and semantic search quoted text the named session never said
// (#1355). The generation was recorded for exactly this and only checked when
// re-embedding.
//
// A sidecar whose vectors all carry their record's identity is never stale:
// each vector finds its record by what it holds, wherever it now sits.
func Stale(dir string, s Sidecar) bool {
	if len(s.Vectors) == 0 || keyed(s) {
		return false
	}
	gen, err := index.Generation(dir)
	if err != nil {
		return true
	}
	return !sameLayout(s.Generation, gen)
}

// sameLayout reports whether two generations describe an index where the
// offsets a vector holds still point at the same records.
//
// A generation is the build's stamp and the size records.bin had then. The
// stamp alone cannot answer this — the incremental path carries it forward on
// purpose, and two rebuilds inside one tick of a coarse clock share one — but
// the size alone is too strict: appending a session grows the file without
// moving a single existing record, and treating that as a new index threw away
// every vector and re-embedded the whole store on each `deja index` (#1357).
// So: same stamp and a file that only grew is the same layout.
func sameLayout(was, now string) bool {
	if was == now {
		return true
	}
	wasStamp, wasSize, ok := splitGeneration(was)
	nowStamp, nowSize, ok2 := splitGeneration(now)
	if !ok || !ok2 || wasStamp != nowStamp {
		return false
	}
	return nowSize >= wasSize
}

func splitGeneration(gen string) (stamp string, size int64, ok bool) {
	i := strings.LastIndexByte(gen, '+')
	if i < 0 {
		return "", 0, false
	}
	n, err := strconv.ParseInt(gen[i+1:], 10, 64)
	if err != nil || i == 0 || n < 0 {
		return "", 0, false
	}
	return gen[:i], n, true
}

// Path is where the sidecar for the index in dir lives.
func Path(dir string) string {
	return strings.TrimSuffix(dir, string(os.PathSeparator)) + ".vectors.bin"
}

type embedRecMeta struct {
	Offset   int64
	Ident    uint64
	IdentOld uint64
	Key      string
	TextHash [16]byte
	NonEmpty bool
}

type embedRecRef struct {
	Offset int64
	Ident  uint64
	Key    string
}

type pendingTextGroup struct {
	hash         [16]byte
	sampleOffset int64
	sampleIdent  uint64
	records      []embedRecRef
}

func vecNormSq(v []float32) float64 {
	var sq float64
	for _, x := range v {
		fx := float64(x)
		sq += fx * fx
	}
	if math.IsNaN(sq) || math.IsInf(sq, 0) {
		return 0
	}
	return sq
}

func collectEmbedMetas(snap *index.RecordSnapshot, keep func(index.Record) bool, needV2Ident bool) ([]embedRecMeta, error) {
	var metas []embedRecMeta
	if walkErr := snap.WalkRecords(func(r index.OffsetRecord) error {
		if keep != nil && !keep(r.Record) {
			return nil
		}
		id := RecordIdent(r.Record)
		idOld := id
		if needV2Ident {
			idOld = recordIdentV2(r.Record)
		}
		prepared, nonEmpty := prepareEmbedText(r.Record.Text)
		var th [16]byte
		if nonEmpty {
			th = textHash128(prepared)
		}
		metas = append(metas, embedRecMeta{
			Offset:   r.Offset,
			Ident:    id,
			IdentOld: idOld,
			Key:      strings.Clone(r.Record.Key),
			TextHash: th,
			NonEmpty: nonEmpty,
		})
		return nil
	}); walkErr != nil {
		return nil, walkErr
	}
	internKey := make(map[string]string, 1024)
	for i := range metas {
		if k, ok := internKey[metas[i].Key]; ok {
			metas[i].Key = k
		} else {
			internKey[metas[i].Key] = metas[i].Key
		}
	}
	return metas, nil
}

func probeSnapshotRecordCanary(ctx context.Context, snap *index.RecordSnapshot, client *Client, offset int64, ident uint64, ref []float32, dim int) (tested, match bool, fresh []float32, err error) {
	if len(ref) != dim || vecNormSq(ref) == 0 {
		return false, false, nil, nil
	}
	loaded, cerr := snap.ReadRecordsAt([]int64{offset})
	if cerr != nil {
		return false, false, nil, fmt.Errorf("read canary record: %w", cerr)
	}
	if len(loaded) != 1 || RecordIdent(loaded[0].Record) != ident {
		return false, false, nil, nil
	}
	cTxt, ok := prepareEmbedText(loaded[0].Record.Text)
	if !ok {
		return false, false, nil, nil
	}
	cVecs, eerr := client.Embed(ctx, []string{client.PassagePrefix + cTxt})
	if eerr != nil {
		return false, false, nil, eerr
	}
	if len(cVecs) != 1 || len(cVecs[0]) != dim {
		return true, false, nil, nil
	}
	return true, Cosine(cVecs[0], ref) >= canaryMinCosine, cVecs[0], nil
}

func tryEmbedIncrementalDJV3(ctx context.Context, dir string, snap *index.RecordSnapshot, gen, storedModel string, client *Client, keep func(index.Record) bool, metasCache *[]embedRecMeta, wantSidecar bool) (Sidecar, bool, error) {
	const maxWALBytes = 16 << 20
	if client.VerifyCanary {
		return Sidecar{}, false, nil
	}
	if wst, werr := os.Stat(WALPath(dir)); werr == nil && wst.Size() >= maxWALBytes {
		return Sidecar{}, false, nil
	}
	mc, err := OpenMmap(dir)
	if err != nil {
		return Sidecar{}, false, nil
	}
	defer func() { _ = mc.Close() }()
	r := mc.region
	if r == nil || r.format != "DJV3" || r.version != sidecarVersion || r.model != storedModel || r.dim <= 0 || r.count <= 0 || !sameLayout(r.gen, gen) {
		return Sidecar{}, false, nil
	}
	if len(r.walVecs)*walCompactRatio >= r.count {
		return Sidecar{}, false, nil
	}

	metas, merr := collectEmbedMetas(snap, keep, false)
	if merr != nil {
		return Sidecar{}, false, fmt.Errorf("read index records: %w", merr)
	}
	*metasCache = metas

	byOffset := make(map[int64]int, len(metas))
	for i, m := range metas {
		byOffset[m.Offset] = i
	}
	covered := make(map[uint64]bool, r.count+len(r.walVecs))
	vidByHash := make(map[[16]byte]uint32, r.uniqueVecs)
	var zeroHash [16]byte
	for i := range r.count {
		if r.shadowed != nil && r.shadowed[i] {
			return Sidecar{}, false, nil
		}
		off := r.baseOffsetAt(i)
		ident := r.baseIdentAt(i)
		key := r.keys[r.baseKidAt(i)]
		idx, ok := byOffset[off]
		if !ok || ident == 0 || metas[idx].Key != key || metas[idx].Ident != ident {
			return Sidecar{}, false, nil
		}
		if covered[ident] {
			continue
		}
		covered[ident] = true
		th := r.baseHashAt(i)
		if th == zeroHash {
			th = metas[idx].TextHash
		}
		if th != zeroHash {
			if _, exists := vidByHash[th]; !exists {
				vidByHash[th] = r.baseVidAt(i)
			}
		}
	}
	walVecByHash := make(map[[16]byte][]float32, len(r.walVecs))
	for _, wv := range r.walVecs {
		idx, ok := byOffset[wv.Offset]
		if !ok || wv.Ident == 0 || metas[idx].Key != wv.Key || metas[idx].Ident != wv.Ident {
			return Sidecar{}, false, nil
		}
		if covered[wv.Ident] {
			continue
		}
		covered[wv.Ident] = true
		th := wv.textHash
		if th == zeroHash {
			th = metas[idx].TextHash
		}
		if th != zeroHash && len(wv.Values) == r.dim {
			if _, exists := walVecByHash[th]; !exists {
				walVecByHash[th] = wv.Values
			}
		}
	}
	byOffset = nil

	deqByHash := make(map[[16]byte][]float32)
	var dedupReused []Vector
	var uniqueGroups []pendingTextGroup
	groupIdx := make(map[[16]byte]int)
	newDeltaCount := 0
	for _, m := range metas {
		if !m.NonEmpty || covered[m.Ident] {
			continue
		}
		covered[m.Ident] = true
		if wv, ok := walVecByHash[m.TextHash]; ok {
			dedupReused = append(dedupReused, Vector{Offset: m.Offset, Ident: m.Ident, Key: m.Key, Values: wv, textHash: m.TextHash})
			newDeltaCount++
			continue
		}
		if vals, ok := deqByHash[m.TextHash]; ok {
			dedupReused = append(dedupReused, Vector{Offset: m.Offset, Ident: m.Ident, Key: m.Key, Values: vals, textHash: m.TextHash})
			newDeltaCount++
			continue
		}
		if vid, ok := vidByHash[m.TextHash]; ok && int(vid) < r.uniqueVecs {
			vals := make([]float32, r.dim)
			r.dequantizeUnique(int(vid), vals)
			deqByHash[m.TextHash] = vals
			dedupReused = append(dedupReused, Vector{Offset: m.Offset, Ident: m.Ident, Key: m.Key, Values: vals, textHash: m.TextHash})
			newDeltaCount++
			continue
		}
		ref := embedRecRef{Offset: m.Offset, Ident: m.Ident, Key: m.Key}
		newDeltaCount++
		if gidx, queued := groupIdx[m.TextHash]; queued {
			uniqueGroups[gidx].records = append(uniqueGroups[gidx].records, ref)
			continue
		}
		groupIdx[m.TextHash] = len(uniqueGroups)
		uniqueGroups = append(uniqueGroups, pendingTextGroup{
			hash:         m.TextHash,
			sampleOffset: m.Offset,
			sampleIdent:  m.Ident,
			records:      []embedRecRef{ref},
		})
	}
	groupIdx = nil
	vidByHash = nil
	covered = nil

	totalExisting := r.count + len(r.walVecs)
	if (len(r.walVecs)+newDeltaCount)*walCompactRatio >= r.count {
		return Sidecar{}, false, nil
	}

	buildVectors := func(extra []Vector) []Vector {
		if !wantSidecar {
			return nil
		}
		var floatArena []float32
		if r.dim > 0 && r.uniqueVecs > 0 {
			floatArena = make([]float32, r.uniqueVecs*r.dim)
			for vid := range r.uniqueVecs {
				base := vid * r.dim
				r.dequantizeUnique(vid, floatArena[base:base+r.dim])
			}
		}
		out := make([]Vector, 0, totalExisting+len(extra))
		for i := range r.count {
			var vals []float32
			if r.dim > 0 && r.uniqueVecs > 0 {
				vid := int(r.baseVidAt(i))
				if vid >= 0 && vid < r.uniqueVecs {
					base := vid * r.dim
					vals = floatArena[base : base+r.dim : base+r.dim]
				}
			}
			out = append(out, Vector{
				Offset:   r.baseOffsetAt(i),
				Ident:    r.baseIdentAt(i),
				Key:      r.keys[r.baseKidAt(i)],
				Values:   vals,
				textHash: r.baseHashAt(i),
			})
		}
		for _, wv := range r.walVecs {
			out = append(out, Vector{
				Offset:   wv.Offset,
				Ident:    wv.Ident,
				Key:      wv.Key,
				Values:   wv.Values,
				textHash: wv.textHash,
			})
		}
		for _, v := range extra {
			out = append(out, Vector{
				Offset:   v.Offset,
				Ident:    v.Ident,
				Key:      v.Key,
				Values:   v.Values,
				textHash: v.textHash,
			})
		}
		return out
	}

	totalKeptRecords := len(metas)
	if len(uniqueGroups) == 0 && len(dedupReused) == 0 {
		if r.gen != gen || r.covered != totalKeptRecords {
			if err := appendWALBatch(dir, storedModel, gen, r.dim, totalKeptRecords, nil); err != nil {
				return Sidecar{}, false, err
			}
			invalidateReadMemo()
		}
		return Sidecar{
			Model:       storedModel,
			Generation:  gen,
			Dim:         r.dim,
			Covered:     totalKeptRecords,
			Version:     sidecarVersion,
			djv2:        true,
			djv3:        true,
			corpusSigma: r.djv3.corpusSigma,
			canaryIdent: r.djv3.canaryIdent,
			canaryHash:  r.djv3.canaryHash,
			canaryVec:   r.djv3.canaryVec,
			Vectors:     buildVectors(nil),
		}, true, nil
	}

	if r.dim >= 128 && len(uniqueGroups) > 0 {
		var canaryOff int64
		var canaryIdent uint64
		var storedCanary []float32
		if r.djv3.hasCanary && r.djv3.canaryIdent != 0 && len(r.djv3.canaryVec) == r.dim && vecNormSq(r.djv3.canaryVec) > 0 {
			for i := r.count - 1; i >= 0; i-- {
				if r.baseIdentAt(i) == r.djv3.canaryIdent {
					canaryOff = r.baseOffsetAt(i)
					canaryIdent = r.djv3.canaryIdent
					storedCanary = r.djv3.canaryVec
					break
				}
			}
		}
		if storedCanary == nil && r.uniqueVecs > 0 {
			for i := r.count - 1; i >= 0; i-- {
				id := r.baseIdentAt(i)
				vid := int(r.baseVidAt(i))
				if id != 0 && vid >= 0 && vid < r.uniqueVecs {
					vec := make([]float32, r.dim)
					r.dequantizeUnique(vid, vec)
					if vecNormSq(vec) > 0 {
						canaryOff = r.baseOffsetAt(i)
						canaryIdent = id
						storedCanary = vec
						break
					}
				}
			}
		}
		if storedCanary != nil {
			tested, match, _, perr := probeSnapshotRecordCanary(ctx, snap, client, canaryOff, canaryIdent, storedCanary, r.dim)
			if perr != nil {
				return Sidecar{}, true, perr
			}
			if tested && !match {
				// Probe a second distant record before declaring a subspace schism.
				altIdx := (r.count * 3) / 4
				if altIdx < 0 || altIdx >= r.count {
					altIdx = 0
				}
				altID := r.baseIdentAt(altIdx)
				if altID != 0 && altID != canaryIdent && int(r.baseVidAt(altIdx)) < r.uniqueVecs {
					altVec := make([]float32, r.dim)
					r.dequantizeUnique(int(r.baseVidAt(altIdx)), altVec)
					aTested, aMatch, _, aerr := probeSnapshotRecordCanary(ctx, snap, client, r.baseOffsetAt(altIdx), altID, altVec, r.dim)
					if aerr != nil {
						return Sidecar{}, true, aerr
					}
					if aTested && !aMatch {
						return Sidecar{}, false, nil
					}
				} else {
					return Sidecar{}, false, nil
				}
			}
		}
	}

	addedVecs := make([]Vector, 0, newDeltaCount)
	deltaForWAL := make([]Vector, 0, len(dedupReused))
	deltaForWAL = append(deltaForWAL, dedupReused...)
	addedVecs = append(addedVecs, dedupReused...)

	flushWAL := func(cov int) error {
		if len(deltaForWAL) == 0 {
			return nil
		}
		if err := appendWALBatch(dir, storedModel, gen, r.dim, cov, deltaForWAL); err != nil {
			return err
		}
		invalidateReadMemo()
		deltaForWAL = deltaForWAL[:0]
		return nil
	}

	batches := 0
	for len(uniqueGroups) > 0 {
		n := min(len(uniqueGroups), batchSize())
		batchGroups := uniqueGroups[:n]
		sampleOffsets := make([]int64, n)
		for i, g := range batchGroups {
			sampleOffsets[i] = g.sampleOffset
		}
		if beforeEmbedBatchRead != nil {
			beforeEmbedBatchRead(batches, sampleOffsets)
		}
		loaded, rerr := snap.ReadRecordsAt(sampleOffsets)
		if rerr != nil {
			if len(deltaForWAL) > 0 {
				_ = flushWAL(totalExisting + len(addedVecs))
			}
			return Sidecar{}, true, fmt.Errorf("read batch records: %w", rerr)
		}
		recByOff := make(map[int64]index.Record, len(loaded))
		for _, rec := range loaded {
			recByOff[rec.Offset] = rec.Record
		}
		texts := make([]string, n)
		for i, g := range batchGroups {
			rec, ok := recByOff[g.sampleOffset]
			if !ok {
				if len(deltaForWAL) > 0 {
					_ = flushWAL(totalExisting + len(addedVecs))
				}
				return Sidecar{}, true, fmt.Errorf("%w: missing record at offset %d during embed", errSnapshotRecordShift, g.sampleOffset)
			}
			if RecordIdent(rec) != g.sampleIdent {
				if len(deltaForWAL) > 0 {
					_ = flushWAL(totalExisting + len(addedVecs))
				}
				return Sidecar{}, true, fmt.Errorf("%w: record identity mismatch at offset %d during embed", errSnapshotRecordShift, g.sampleOffset)
			}
			txt, tok := prepareEmbedText(rec.Text)
			if !tok {
				return Sidecar{}, true, fmt.Errorf("record at offset %d empty after hygiene filter", g.sampleOffset)
			}
			texts[i] = client.PassagePrefix + txt
		}
		vectors, eerr := client.Embed(ctx, texts)
		if eerr != nil {
			if len(deltaForWAL) > 0 {
				_ = flushWAL(totalExisting + len(addedVecs))
			}
			return Sidecar{}, true, eerr
		}
		for i, values := range vectors {
			if len(values) != r.dim {
				return Sidecar{}, true, fmt.Errorf("embedding dimension changed from %d to %d", r.dim, len(values))
			}
			grp := batchGroups[i]
			for _, rec := range grp.records {
				v := Vector{
					Offset:   rec.Offset,
					Ident:    rec.Ident,
					Key:      rec.Key,
					Values:   values,
					textHash: grp.hash,
				}
				addedVecs = append(addedVecs, v)
				deltaForWAL = append(deltaForWAL, v)
			}
		}
		uniqueGroups = uniqueGroups[n:]
		batches++
		if batches%checkpointEvery == 0 {
			if err := flushWAL(totalExisting + len(addedVecs)); err != nil {
				return Sidecar{}, true, err
			}
		}
	}
	if len(deltaForWAL) > 0 || r.gen != gen || r.covered != totalKeptRecords {
		if err := appendWALBatch(dir, storedModel, gen, r.dim, totalKeptRecords, deltaForWAL); err != nil {
			return Sidecar{}, true, err
		}
		invalidateReadMemo()
	}
	return Sidecar{
		Model:       storedModel,
		Generation:  gen,
		Dim:         r.dim,
		Covered:     totalKeptRecords,
		Version:     sidecarVersion,
		djv2:        true,
		djv3:        true,
		corpusSigma: r.djv3.corpusSigma,
		canaryIdent: r.djv3.canaryIdent,
		canaryHash:  r.djv3.canaryHash,
		canaryVec:   r.djv3.canaryVec,
		Vectors:     buildVectors(addedVecs),
	}, true, nil
}

// ErrIndexBusy is returned when another process is actively updating the vector sidecar.
var ErrIndexBusy = errors.New("embedding sidecar is already being updated by another process")

// errSnapshotRecordShift marks a mid-pass record mismatch/disappearance on a
// snapshot so embedIndex can reopen a fresh snapshot and retry once cleanly.
var errSnapshotRecordShift = errors.New("snapshot record shifted")

// beforeEmbedBatchRead, when non-nil, runs right before ReadRecordsAt on each
// batch in embedIndexOnce / tryEmbedIncrementalDJV3 (test hook for simulating
// mid-pass record shifts).
var beforeEmbedBatchRead func(batchIndex int, sampleOffsets []int64)

func acquireEmbedLock(dir string) (func(), error) {
	lockPath := Path(dir) + ".lock"
	if err := atomicfile.MkdirSharedAll(filepath.Dir(lockPath)); err != nil {
		return nil, err
	}
	release, ok, busy := atomicfile.TakeAdvisoryLock(lockPath, false)
	if !ok {
		if busy {
			return nil, ErrIndexBusy
		}
		return nil, fmt.Errorf("lock embed sidecar %s", lockPath)
	}
	return release, nil
}

// EmbedIndex embeds the index's records through client and writes the sidecar.
// keep decides which records are sent: it is how the caller keeps content the
// trust policy withholds off the wire to an external endpoint. A nil keep
// embeds every record.
//
// Records are streamed via index.RecordSnapshot (os.OpenRoot + pinned records.bin
// descriptor) so concurrent index swaps cannot shift batch offsets mid-run.
func EmbedIndex(dir string, client *Client, keep func(index.Record) bool) (Sidecar, error) { //nolint:revive // the name is used from cmd/deja
	return IndexContext(context.Background(), dir, client, keep)
}

// EmbedIndexOnly embeds the index's records and updates the sidecar on disk
// without materializing unpacked float32 vectors in memory on incremental runs.
func EmbedIndexOnly(dir string, client *Client, keep func(index.Record) bool) error { //nolint:revive // paired with EmbedIndex
	return EmbedIndexOnlyContext(context.Background(), dir, client, keep)
}

// EmbedIndexOnlyContext embeds the index's records and updates the sidecar on
// disk while honoring ctx, without materializing unpacked float32 vectors in
// memory on incremental runs.
func EmbedIndexOnlyContext(ctx context.Context, dir string, client *Client, keep func(index.Record) bool) error { //nolint:revive // paired with EmbedIndexOnly
	if client.AsyncBatch() {
		_, err := IndexContext(ctx, dir, client, keep)
		return err
	}
	_, err := embedIndex(ctx, dir, client, keep, false)
	return err
}

func embedIndexSync(ctx context.Context, dir string, client *Client, keep func(index.Record) bool) (Sidecar, error) {
	return embedIndex(ctx, dir, client, keep, true)
}

func embedIndex(ctx context.Context, dir string, client *Client, keep func(index.Record) bool, wantSidecar bool) (Sidecar, error) {
	if err := ctx.Err(); err != nil {
		return Sidecar{}, err
	}
	releaseLock, err := acquireEmbedLock(dir)
	if err != nil {
		return Sidecar{}, err
	}
	defer releaseLock()

	dek, err := vault.CheckUnlocked(dir)
	if err != nil {
		return Sidecar{}, err
	}
	vaultEncrypted := len(dek) > 0
	if vaultEncrypted {
		clear(dek)
	}

	for attempt := range 2 {
		out, runErr := embedIndexOnce(ctx, dir, client, keep, wantSidecar, vaultEncrypted)
		if runErr == nil {
			return out, nil
		}
		if attempt == 0 && errors.Is(runErr, errSnapshotRecordShift) && ctx.Err() == nil {
			continue
		}
		return Sidecar{}, runErr
	}
	return Sidecar{}, errSnapshotRecordShift
}

func embedIndexOnce(ctx context.Context, dir string, client *Client, keep func(index.Record) bool, wantSidecar, vaultEncrypted bool) (Sidecar, error) {
	snap, err := index.OpenRecordSnapshot(dir)
	if err != nil {
		return Sidecar{}, fmt.Errorf("read index records: %w", err)
	}
	defer func() { _ = snap.Close() }()

	gen := snap.Generation()
	storedModel := client.storedModel()
	var metas []embedRecMeta
	if !vaultEncrypted {
		if out, handled, ierr := tryEmbedIncrementalDJV3(ctx, dir, snap, gen, storedModel, client, keep, &metas, wantSidecar); handled {
			return out, ierr
		}
	}

	old, baseErr := readFile(Path(dir))
	if errors.Is(baseErr, vault.ErrLocked) || errors.Is(baseErr, vault.ErrKeyUnavailable) {
		return Sidecar{}, baseErr
	}
	baseCount := len(old.Vectors)
	baseGen := old.Generation
	baseCovered := old.Covered
	baseDJV3 := old.djv3
	baseVer := old.Version
	baseModel := old.Model
	baseDim := old.Dim
	if !vaultEncrypted && baseErr == nil {
		if walGen, walCov, walVecs, walCount := readWAL(WALPath(dir), old.Model, old.Dim); walCount > 0 || walGen != "" {
			if walGen != "" {
				old.Generation = walGen
			}
			if walCov > 0 {
				old.Covered = walCov
			}
			if len(walVecs) > 0 {
				old.Vectors = mergeBaseAndWALVectors(old.Vectors, walVecs)
			}
		}
	}
	if old.Model != storedModel || old.Dim == 0 {
		old = Sidecar{}
		baseErr = os.ErrNotExist
		baseCount, baseGen, baseCovered, baseDJV3, baseVer, baseModel, baseDim = 0, "", 0, false, 0, "", 0
	}
	needV2Ident := old.Version == 2

	if len(metas) == 0 || needV2Ident {
		var merr error
		metas, merr = collectEmbedMetas(snap, keep, needV2Ident)
		if merr != nil {
			return Sidecar{}, fmt.Errorf("read index records: %w", merr)
		}
	}

	// A vector is carried to the record it was made from, found by identity
	// and given that record's offset now. Only the records the caller allows
	// are looked in, so vectors the caller no longer allows go rather than
	// being carried forward (#1311).
	layoutSame := sameLayout(old.Generation, gen)
	byOffset := make(map[int64]int, len(metas))
	for i, m := range metas {
		byOffset[m.Offset] = i
	}
	var byIdent map[uint64]int
	findMeta := func(v Vector) (embedRecMeta, bool) {
		if idx, ok := byOffset[v.Offset]; ok && metas[idx].Key == v.Key {
			if (v.Ident == 0 && layoutSame) || (v.Ident != 0 && metas[idx].IdentOld == v.Ident) {
				return metas[idx], true
			}
		}
		if v.Ident == 0 {
			return embedRecMeta{}, false
		}
		if byIdent == nil {
			byIdent = make(map[uint64]int, len(metas))
			for i, m := range metas {
				if _, dup := byIdent[m.IdentOld]; !dup {
					byIdent[m.IdentOld] = i
				}
			}
		}
		idx, ok := byIdent[v.Ident]
		if !ok || metas[idx].Key != v.Key {
			return embedRecMeta{}, false
		}
		return metas[idx], true
	}

	upgradingLegacy := baseErr == nil && !baseDJV3 && old.Dim >= 128
	verifyLegacy := os.Getenv("DEJA_EMBED_VERIFY_LEGACY") == "1" || client.VerifyCanary
	covered := make(map[uint64]bool, len(old.Vectors))
	vecByTextHash := make(map[[16]byte][]float32, len(old.Vectors))
	kept := make([]Vector, 0, len(old.Vectors))
	var zeroHash [16]byte
	offsetsUnchanged := true
	for _, v := range old.Vectors {
		m, ok := findMeta(v)
		if !ok {
			offsetsUnchanged = false
			continue
		}
		if upgradingLegacy {
			if !m.NonEmpty || (verifyLegacy && v.textHash != zeroHash && v.textHash != m.TextHash) {
				offsetsUnchanged = false
				continue
			}
		}
		if m.Offset != v.Offset {
			offsetsUnchanged = false
		}
		id := m.Ident
		if covered[id] {
			continue
		}
		covered[id] = true
		th := v.textHash
		if th == zeroHash {
			th = m.TextHash
		}
		if _, exists := vecByTextHash[th]; !exists && len(v.Values) > 0 {
			vecByTextHash[th] = v.Values
		}
		kept = append(kept, Vector{Offset: m.Offset, Ident: id, Key: m.Key, Values: v.Values, textHash: th})
	}
	byOffset = nil
	byIdent = nil

	canAppendWAL := !vaultEncrypted &&
		baseErr == nil &&
		baseDJV3 &&
		baseVer == sidecarVersion &&
		baseModel == storedModel &&
		baseDim > 0 &&
		layoutSame &&
		offsetsUnchanged &&
		len(kept) == len(old.Vectors) &&
		keyed(old)

	old.Version = sidecarVersion
	old.djv2 = true
	old.djv3 = true
	old.Vectors = kept

	totalKeptRecords := len(metas)
	dedupReused, uniqueGroups := planPendingMetaByTextHash(metas, covered, vecByTextHash)

	// Canary subspace verification: detect silent model/quant/pooling changes
	// under the same model string without extra HTTP calls on toy unit tests
	// (dim < 128 unless client.VerifyCanary is true). Legacy DJV2 files carry no
	// authoritative header canary, so upgrading DJV2 -> DJV3 converts existing
	// vectors in-memory immediately unless DEJA_EMBED_VERIFY_LEGACY=1 or VerifyCanary.
	if len(kept) > 0 && (client.VerifyCanary || (old.Dim >= 128 && ((baseDJV3 && len(uniqueGroups) > 0) || (upgradingLegacy && verifyLegacy)))) {
		probeKeptAt := func(kv Vector, ref []float32) (tested bool, match bool, fresh []float32, perr error) {
			return probeSnapshotRecordCanary(ctx, snap, client, kv.Offset, kv.Ident, ref, old.Dim)
		}

		var canaryRec Vector
		var storedCanary []float32
		foundCanary := false
		if old.canaryIdent != 0 {
			for i := len(kept) - 1; i >= 0; i-- {
				kv := kept[i]
				if kv.Ident == old.canaryIdent && len(kv.Values) == old.Dim {
					canaryRec = kv
					if len(old.canaryVec) == old.Dim && vecNormSq(old.canaryVec) > 0 {
						storedCanary = old.canaryVec
					} else {
						storedCanary = kv.Values
					}
					foundCanary = true
					break
				}
			}
		}
		if !foundCanary {
			if upgradingLegacy {
				for _, kv := range kept {
					if len(kv.Values) == old.Dim && vecNormSq(kv.Values) > 0 {
						canaryRec = kv
						storedCanary = kv.Values
						foundCanary = true
						break
					}
				}
			} else {
				for i := len(kept) - 1; i >= 0; i-- {
					kv := kept[i]
					if len(kv.Values) == old.Dim && vecNormSq(kv.Values) > 0 {
						canaryRec = kv
						storedCanary = kv.Values
						foundCanary = true
						break
					}
				}
			}
		}
		if foundCanary && vecNormSq(storedCanary) > 0 {
			tested, match, freshHead, perr := probeKeptAt(canaryRec, storedCanary)
			if perr != nil {
				return Sidecar{}, perr
			}
			if tested && !match {
				// Before discarding the entire store, check whether only a prefix came
				// from an older subspace while a valid suffix matches live embeddings.
				recoveredSuffix := false
				freshCache := make(map[[16]byte][]float32)
				if len(freshHead) == old.Dim {
					freshCache[canaryRec.textHash] = freshHead
				}
				if !upgradingLegacy && len(kept) >= 8 {
					altIdx := (len(kept) * 3) / 4
					if altIdx >= 0 && altIdx < len(kept) && kept[altIdx].Ident != canaryRec.Ident {
						aTested, aMatch, aFresh, aerr := probeKeptAt(kept[altIdx], kept[altIdx].Values)
						if aerr != nil {
							return Sidecar{}, aerr
						}
						if len(aFresh) == old.Dim {
							freshCache[kept[altIdx].textHash] = aFresh
						}
						if aTested && aMatch {
							filtered := make([]Vector, 0, len(kept)-1)
							for _, kv := range kept {
								if kv.Ident != canaryRec.Ident {
									filtered = append(filtered, kv)
								}
							}
							kept = filtered
							canAppendWAL = false
							covered = make(map[uint64]bool, len(metas))
							vecByTextHash = make(map[[16]byte][]float32, len(kept)+len(freshCache))
							for k, fv := range freshCache {
								vecByTextHash[k] = fv
							}
							for _, kv := range kept {
								covered[kv.Ident] = true
								if kv.textHash != zeroHash && len(kv.Values) == old.Dim {
									if _, exists := vecByTextHash[kv.textHash]; !exists {
										vecByTextHash[kv.textHash] = kv.Values
									}
								}
							}
							old.Vectors = kept
							dedupReused, uniqueGroups = planPendingMetaByTextHash(metas, covered, vecByTextHash)
							recoveredSuffix = true
						}
					}
				}
				if !recoveredSuffix && len(kept) >= 64 {
					tailIdx := -1
					for idx := len(kept) - 1; idx >= 0; idx-- {
						if len(kept[idx].Values) == old.Dim && vecNormSq(kept[idx].Values) > 0 {
							tailIdx = idx
							break
						}
					}
					if tailIdx >= 32 {
						tTested, tMatch, tFresh, terr := probeKeptAt(kept[tailIdx], kept[tailIdx].Values)
						if terr != nil {
							return Sidecar{}, terr
						}
						if len(tFresh) == old.Dim {
							freshCache[kept[tailIdx].textHash] = tFresh
						}
						if tTested && tMatch {
							lo, hi := 0, tailIdx
							aborted := false
							for lo < hi {
								mid := lo + (hi-lo)/2
								mTested, mMatch, mFresh, merr := probeKeptAt(kept[mid], kept[mid].Values)
								if merr != nil {
									return Sidecar{}, merr
								}
								if len(mFresh) == old.Dim {
									freshCache[kept[mid].textHash] = mFresh
								}
								if !mTested {
									aborted = true
									break
								}
								if mMatch {
									hi = mid
								} else {
									lo = mid + 1
								}
							}
							margin := min(256, (tailIdx-hi)/8)
							cut := min(tailIdx, hi+margin)
							if !aborted && cut < tailIdx {
								allValid := true
								span := tailIdx - cut
								for _, num := range []int{1, 2, 3} {
									chk := cut + (span*num)/4
									cTested, cMatch, cFresh, cerr := probeKeptAt(kept[chk], kept[chk].Values)
									if cerr != nil {
										return Sidecar{}, cerr
									}
									if len(cFresh) == old.Dim {
										freshCache[kept[chk].textHash] = cFresh
									}
									if !cTested || !cMatch {
										allValid = false
										break
									}
								}
								if allValid {
									kept = append([]Vector(nil), kept[cut:]...)
									canAppendWAL = false
									baseErr = os.ErrNotExist
									covered = make(map[uint64]bool, len(metas))
									vecByTextHash = make(map[[16]byte][]float32, len(kept)+len(freshCache))
									for k, fv := range freshCache {
										vecByTextHash[k] = fv
									}
									for _, kv := range kept {
										covered[kv.Ident] = true
										if kv.textHash != zeroHash && len(kv.Values) == old.Dim {
											if _, exists := vecByTextHash[kv.textHash]; !exists {
												vecByTextHash[kv.textHash] = kv.Values
											}
										}
									}
									old.Vectors = kept
									dedupReused, uniqueGroups = planPendingMetaByTextHash(metas, covered, vecByTextHash)
									recoveredSuffix = true
								}
							}
						}
					}
				}
				if !recoveredSuffix {
					// Full subspace schism detected: discard stale vectors and re-embed cleanly.
					kept = nil
					canAppendWAL = false
					baseErr = os.ErrNotExist
					newDim := 0
					vecByTextHash = make(map[[16]byte][]float32, len(metas))
					if len(freshHead) > 0 {
						newDim = len(freshHead)
						vecByTextHash[canaryRec.textHash] = freshHead
					}
					old = Sidecar{Version: sidecarVersion, djv2: true, djv3: true, Dim: newDim}
					covered = make(map[uint64]bool, len(metas))
					dedupReused, uniqueGroups = planPendingMetaByTextHash(metas, covered, vecByTextHash)
				}
			}
		}
	}

	metas = nil
	covered = nil

	var deltaForWAL []Vector
	if len(dedupReused) > 0 {
		old.Vectors = append(old.Vectors, dedupReused...)
		deltaForWAL = append(deltaForWAL, dedupReused...)
	}

	wroteBaseStub := false
	ensureBaseStub := func() error {
		if canAppendWAL || wroteBaseStub {
			return nil
		}
		if baseErr == nil && baseDJV3 && baseCount == 0 && baseModel == storedModel && baseDim == old.Dim && len(kept) == 0 {
			wroteBaseStub = true
			return nil
		}
		stub := Sidecar{
			Model:      storedModel,
			Generation: gen,
			Dim:        old.Dim,
			Version:    sidecarVersion,
			djv2:       true,
			djv3:       true,
			Vectors:    kept,
			Covered:    len(kept),
		}
		if err := write(dir, stub); err != nil {
			return err
		}
		wroteBaseStub = true
		return nil
	}

	const maxWALBytes = 16 << 20
	flushWALDelta := func(cov int) error {
		if len(deltaForWAL) == 0 {
			return nil
		}
		if vaultEncrypted {
			old.Model, old.Generation, old.Covered = storedModel, gen, cov
			if err := write(dir, old); err != nil {
				return err
			}
			deltaForWAL = deltaForWAL[:0]
			return nil
		}
		if wst, werr := os.Stat(WALPath(dir)); werr == nil && wst.Size() >= maxWALBytes {
			old.Model, old.Generation, old.Covered = storedModel, gen, cov
			if err := write(dir, old); err != nil {
				return err
			}
			wroteBaseStub = true
			canAppendWAL = true
			deltaForWAL = deltaForWAL[:0]
			return nil
		}
		if err := ensureBaseStub(); err != nil {
			return err
		}
		if err := appendWALBatch(dir, storedModel, gen, old.Dim, cov, deltaForWAL); err != nil {
			return err
		}
		invalidateReadMemo()
		deltaForWAL = deltaForWAL[:0]
		return nil
	}

	if !vaultEncrypted {
		if wst, werr := os.Stat(WALPath(dir)); werr == nil && wst.Size() >= maxWALBytes && old.Dim > 0 {
			_ = ensureBaseStub()
		}
	}

	batches := 0
	for len(uniqueGroups) > 0 {
		n := min(len(uniqueGroups), batchSize())
		batchGroups := uniqueGroups[:n]
		sampleOffsets := make([]int64, n)
		for i, g := range batchGroups {
			sampleOffsets[i] = g.sampleOffset
		}
		if beforeEmbedBatchRead != nil {
			beforeEmbedBatchRead(batches, sampleOffsets)
		}
		loaded, rerr := snap.ReadRecordsAt(sampleOffsets)
		if rerr != nil {
			if len(old.Vectors) > 0 {
				old.Model, old.Generation, old.Covered = storedModel, gen, len(old.Vectors)
				if werr := flushWALDelta(len(old.Vectors)); werr != nil {
					_ = write(dir, old)
				}
			}
			return Sidecar{}, fmt.Errorf("read batch records: %w", rerr)
		}
		recByOff := make(map[int64]index.Record, len(loaded))
		for _, r := range loaded {
			recByOff[r.Offset] = r.Record
		}
		texts := make([]string, n)
		for i, g := range batchGroups {
			r, ok := recByOff[g.sampleOffset]
			if !ok {
				if len(old.Vectors) > 0 {
					old.Model, old.Generation, old.Covered = storedModel, gen, len(old.Vectors)
					if werr := flushWALDelta(len(old.Vectors)); werr != nil {
						_ = write(dir, old)
					}
				}
				return Sidecar{}, fmt.Errorf("%w: missing record at offset %d during embed", errSnapshotRecordShift, g.sampleOffset)
			}
			if RecordIdent(r) != g.sampleIdent {
				if len(old.Vectors) > 0 {
					old.Model, old.Generation, old.Covered = storedModel, gen, len(old.Vectors)
					if werr := flushWALDelta(len(old.Vectors)); werr != nil {
						_ = write(dir, old)
					}
				}
				return Sidecar{}, fmt.Errorf("%w: record identity mismatch at offset %d during embed", errSnapshotRecordShift, g.sampleOffset)
			}
			txt, tok := prepareEmbedText(r.Text)
			if !tok {
				return Sidecar{}, fmt.Errorf("record at offset %d empty after hygiene filter", g.sampleOffset)
			}
			texts[i] = client.PassagePrefix + txt
		}
		vectors, err := client.Embed(ctx, texts)
		if err != nil {
			// Keep what this run embedded since the last checkpoint (#4975).
			if len(old.Vectors) > 0 {
				old.Model, old.Generation, old.Covered = storedModel, gen, len(old.Vectors)
				if werr := flushWALDelta(len(old.Vectors)); werr != nil {
					_ = write(dir, old)
				}
			}
			return Sidecar{}, err
		}
		for i, values := range vectors {
			if old.Dim == 0 {
				old.Dim = len(values)
			}
			if len(values) != old.Dim {
				return Sidecar{}, fmt.Errorf("embedding dimension changed from %d to %d", old.Dim, len(values))
			}
			grp := batchGroups[i]
			vecByTextHash[grp.hash] = values
			for _, rec := range grp.records {
				v := Vector{
					Offset:   rec.Offset,
					Ident:    rec.Ident,
					Key:      rec.Key,
					Values:   values,
					textHash: grp.hash,
				}
				old.Vectors = append(old.Vectors, v)
				deltaForWAL = append(deltaForWAL, v)
			}
		}
		uniqueGroups = uniqueGroups[n:]
		batches++
		if batches%checkpointEvery == 0 {
			old.Model, old.Generation, old.Covered = storedModel, gen, len(old.Vectors)
			if err := flushWALDelta(len(old.Vectors)); err != nil {
				return Sidecar{}, err
			}
		}
	}

	old.Model, old.Generation, old.Covered = storedModel, gen, totalKeptRecords

	if canAppendWAL {
		existingWALCount := len(old.Vectors) - baseCount
		if existingWALCount == 0 && old.Generation == baseGen && old.Covered == baseCovered {
			return old, nil
		}
		if baseCount > 0 && existingWALCount*walCompactRatio < baseCount {
			// Append O(delta) batch to .vectors.wal without rewriting .vectors.bin!
			if len(deltaForWAL) > 0 || old.Generation != baseGen || old.Covered != baseCovered {
				if err := appendWALBatch(dir, storedModel, gen, old.Dim, totalKeptRecords, deltaForWAL); err != nil {
					return Sidecar{}, err
				}
				invalidateReadMemo()
			}
			return old, nil
		}
	}

	if err := write(dir, old); err != nil {
		return Sidecar{}, err
	}
	return old, nil
}

// planPendingMetaByTextHash partitions unembedded non-empty record metadata into:
//  1. reused: records whose truncated passage text SHA256_128 already exists in vecByTextHash
//  2. groups: unique text hashes (with one sample byte offset) to embed once and fan out.
func planPendingMetaByTextHash(
	metas []embedRecMeta,
	covered map[uint64]bool,
	vecByTextHash map[[16]byte][]float32,
) (reused []Vector, groups []pendingTextGroup) {
	groupIdx := make(map[[16]byte]int)
	for _, m := range metas {
		if !m.NonEmpty {
			continue
		}
		if covered[m.Ident] {
			continue
		}
		covered[m.Ident] = true
		if vals, ok := vecByTextHash[m.TextHash]; ok {
			reused = append(reused, Vector{
				Offset:   m.Offset,
				Ident:    m.Ident,
				Key:      m.Key,
				Values:   vals,
				textHash: m.TextHash,
			})
			continue
		}
		ref := embedRecRef{Offset: m.Offset, Ident: m.Ident, Key: m.Key}
		if idx, queued := groupIdx[m.TextHash]; queued {
			groups[idx].records = append(groups[idx].records, ref)
			continue
		}
		groupIdx[m.TextHash] = len(groups)
		groups = append(groups, pendingTextGroup{
			hash:         m.TextHash,
			sampleOffset: m.Offset,
			sampleIdent:  m.Ident,
			records:      []embedRecRef{ref},
		})
	}
	return reused, groups
}

func prepareSidecar(dir string, client *Client, keep func(index.Record) bool) ([]index.OffsetRecord, string, Sidecar, map[uint64]bool, error) {
	recs, err := index.ReadRecords(dir)
	if err != nil {
		return nil, "", Sidecar{}, nil, fmt.Errorf("read index records: %w", err)
	}
	if keep != nil {
		kept := recs[:0:0]
		for _, r := range recs {
			if keep(r.Record) {
				kept = append(kept, r)
			}
		}
		recs = kept
	}
	gen, err := index.Generation(dir)
	if err != nil {
		return nil, "", Sidecar{}, nil, err
	}
	old, err := readFileWithWAL(dir)
	if errors.Is(err, vault.ErrLocked) || errors.Is(err, vault.ErrKeyUnavailable) {
		return nil, "", Sidecar{}, nil, err
	}
	if err != nil || old.Model != client.storedModel() || old.Dim == 0 {
		old = Sidecar{}
	}
	// A vector is carried to the record it was made from, found by identity
	// and given that record's offset now. Only the records the caller allows
	// are looked in, so vectors the caller no longer allows go rather than
	// being carried forward: a policy that tightens has to reach the sidecar
	// too, since SemanticSearch reads this file directly and kept vectors bring
	// the withheld sessions back as answers (#1311). A version 1 vector has no
	// identity and is carried only while the layout it was made for holds; a
	// version 2 one is found by the identity it was written with.
	lookup := newRecordLookup(recs, sameLayout(old.Generation, gen), identOf(old.Version))
	covered := make(map[uint64]bool, len(old.Vectors))
	kept := old.Vectors[:0:0]
	var zeroHash [16]byte
	for _, v := range old.Vectors {
		r, ok := lookup.find(v)
		if !ok {
			continue
		}
		id := RecordIdent(r.Record)
		if covered[id] {
			continue
		}
		covered[id] = true
		th := v.textHash
		if th == zeroHash {
			if prepared, nonEmpty := prepareEmbedText(r.Record.Text); nonEmpty {
				th = textHash128(prepared)
			}
		}
		kept = append(kept, Vector{Offset: r.Offset, Ident: id, Key: v.Key, Values: v.Values, textHash: th})
	}
	old.Version = sidecarVersion
	old.djv2 = true
	old.djv3 = true
	old.Vectors = kept
	return recs, gen, old, covered, nil
}

// toEmbed is the records still to embed: not embedded yet, and with text to
// send (#4975).
func toEmbed(recs []index.OffsetRecord, covered map[uint64]bool) []index.OffsetRecord {
	var pending []index.OffsetRecord
	for _, r := range recs {
		if _, ok := prepareEmbedText(r.Record.Text); !ok {
			continue
		}
		id := RecordIdent(r.Record)
		if covered[id] {
			continue
		}
		covered[id] = true
		pending = append(pending, r)
	}
	return pending
}

// embedBatch is how many texts go in one request; checkpointEvery is how many
// requests pass between writes of the sidecar, so a run killed partway keeps
// what it embedded. DEJA_EMBED_BATCH overrides embedBatch for endpoints with
// stricter per-request concurrency limits (#5957).
var embedBatch, checkpointEvery = 32, 50

func batchSize() int {
	if s := strings.TrimSpace(os.Getenv("DEJA_EMBED_BATCH")); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			return n
		}
	}
	return embedBatch
}

func truncate(s string) string {
	const limit = 2000
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit-12]) + "\n[truncated]"
}

func prepareEmbedText(raw string) (string, bool) {
	cleaned := stripThinkingForEmbed(raw)
	if !isEmbeddableText(cleaned) {
		return "", false
	}
	return truncate(cleaned), true
}

// stripThinkingForEmbed removes leading chain-of-thought blocks ([Thinking],
// <think>/<thinking>, ::: thoughts) before the 2000-rune truncate cutoff so
// transcripts embed their actual answers instead of truncated preambles.
func stripThinkingForEmbed(s string) string {
	cur := strings.TrimSpace(s)
	for range 4 {
		low := strings.ToLower(cur)
		switch {
		case strings.HasPrefix(low, "[thinking]"):
			rest := strings.TrimLeft(cur[len("[thinking]"):], " \t\r\n")
			if rest == "" {
				return ""
			}
			if idx := strings.Index(strings.ToLower(rest), "\n[answer]"); idx >= 0 {
				after := strings.TrimLeft(rest[idx+len("\n[answer]"):], " \t\r\n")
				if after != "" {
					cur = after
					continue
				}
			}
			if idx := strings.Index(rest, "\n---\n"); idx >= 0 {
				after := strings.TrimSpace(rest[idx+len("\n---\n"):])
				if after != "" {
					cur = after
					continue
				}
			}
			if idx := strings.Index(rest, "\n\n"); idx >= 0 {
				after := strings.TrimSpace(rest[idx+2:])
				if after != "" {
					cur = after
					continue
				}
			}
			return rest
		case strings.HasPrefix(low, "<think>"), strings.HasPrefix(low, "<thinking>"):
			openLen := len("<think>")
			closeTag := "</think>"
			if strings.HasPrefix(low, "<thinking>") {
				openLen = len("<thinking>")
				closeTag = "</thinking>"
			}
			rest := cur[openLen:]
			if end := strings.Index(strings.ToLower(rest), closeTag); end >= 0 {
				after := strings.TrimSpace(rest[end+len(closeTag):])
				if after != "" {
					cur = after
					continue
				}
				return strings.TrimSpace(rest[:end])
			}
			return strings.TrimSpace(rest)
		case strings.HasPrefix(low, "::: thoughts"):
			nl := strings.IndexByte(cur, '\n')
			if nl < 0 {
				return ""
			}
			rest := cur[nl+1:]
			// Find closing ":::" line.
			lines := strings.Split(rest, "\n")
			closeIdx := -1
			for i, ln := range lines {
				if strings.TrimSpace(ln) == ":::" {
					closeIdx = i
					break
				}
			}
			if closeIdx >= 0 {
				after := strings.TrimSpace(strings.Join(lines[closeIdx+1:], "\n"))
				if after != "" {
					cur = after
					continue
				}
				return strings.TrimSpace(strings.Join(lines[:closeIdx], "\n"))
			}
			return strings.TrimSpace(rest)
		default:
			return cur
		}
	}
	return cur
}

func isEmbeddableText(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return false
	}
	if !strings.ContainsFunc(trimmed, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
		return false
	}
	rc := utf8.RuneCountInString(trimmed)
	if rc < 6 {
		return false
	}
	if rc < 12 &&
		!strings.ContainsFunc(trimmed, unicode.IsSpace) &&
		!strings.ContainsFunc(trimmed, unicode.IsDigit) &&
		!strings.ContainsAny(trimmed, "_/.:-=") &&
		!hasInnerCamelCase(trimmed) {
		return false
	}
	return true
}

type sidecarLoadKey struct {
	path       string
	size       int64
	modSec     int64
	modNSec    int32
	walExists  bool
	walSize    int64
	walModSec  int64
	walModNSec int32
	enc        bool
	writeGen   uint64
}

type sidecarLoad struct {
	done chan struct{}
	car  Sidecar
	err  error
}

var readFileHook = readFile

// readMemo keeps the last sidecar parsed by this process. One search reads the
// file for the rerank and again for the semantic tier, and parsing a few hundred
// megabytes twice is seconds the second time buys nothing for. It is valid for
// the same base + WAL files only: path, size and modification time must all still match.
var readMemo struct {
	sync.Mutex
	path      string
	size      int64
	mod       time.Time
	walExists bool
	walSize   int64
	walMod    time.Time
	enc       bool
	car       Sidecar
	timer     *time.Timer
	gen       uint64
	writeGen  uint64
	loading   map[sidecarLoadKey]*sidecarLoad
}

var memoIdle = 30 * time.Minute

func invalidateReadMemo() {
	readMemo.Lock()
	readMemo.writeGen++
	clearMemoLocked()
	readMemo.Unlock()
	invalidateMmapMemo()
}

// clearMemoLocked invalidates any cached sidecar and neutralizes pending idle
// timers; readMemo must be locked.
func clearMemoLocked() {
	readMemo.gen++
	if readMemo.timer != nil {
		readMemo.timer.Stop()
		readMemo.timer = nil
	}
	readMemo.path, readMemo.car, readMemo.enc = "", Sidecar{}, false
	readMemo.walExists, readMemo.walSize, readMemo.walMod = false, 0, time.Time{}
}

// touchMemo restarts the idle clock; readMemo must be locked.
func touchMemo() {
	readMemo.gen++
	gen := readMemo.gen
	if readMemo.timer != nil {
		readMemo.timer.Stop()
	}
	readMemo.timer = time.AfterFunc(memoIdle, func() {
		readMemo.Lock()
		if readMemo.gen == gen {
			readMemo.path, readMemo.car, readMemo.enc, readMemo.timer = "", Sidecar{}, false, nil
			readMemo.walExists, readMemo.walSize, readMemo.walMod = false, 0, time.Time{}
		}
		readMemo.Unlock()
	})
}

// Read parses the sidecar of dir (including any incremental .vectors.wal delta).
// The result is shared between callers of one process and must not be modified.
func Read(dir string) (Sidecar, error) {
	dek, err := vault.CheckUnlocked(dir)
	if err != nil {
		readMemo.Lock()
		clearMemoLocked()
		readMemo.Unlock()
		invalidateMmapMemo()
		return Sidecar{}, err
	}
	wantEnc := len(dek) > 0
	if wantEnc {
		clear(dek)
	}
	path := Path(dir)
	st, err := os.Stat(path)
	if err != nil {
		return Sidecar{}, err
	}
	var walExists bool
	var walSize int64
	var walMod time.Time
	if !wantEnc {
		if wst, werr := os.Stat(WALPath(dir)); werr == nil {
			walExists, walSize, walMod = true, wst.Size(), wst.ModTime()
		}
	}

	readMemo.Lock()
	if readMemo.path == path &&
		readMemo.enc == wantEnc &&
		readMemo.size == st.Size() &&
		readMemo.mod.Equal(st.ModTime()) &&
		readMemo.walExists == walExists &&
		readMemo.walSize == walSize &&
		readMemo.walMod.Equal(walMod) &&
		readMemo.car.Vectors != nil {
		car := readMemo.car
		touchMemo()
		readMemo.Unlock()
		return car, nil
	}
	var walModSec int64
	var walModNSec int32
	if walExists {
		walModSec = walMod.Unix()
		walModNSec = int32(walMod.Nanosecond()) //nolint:gosec // Nanosecond is always in [0, 999999999]
	}
	key := sidecarLoadKey{
		path:       path,
		size:       st.Size(),
		modSec:     st.ModTime().Unix(),
		modNSec:    int32(st.ModTime().Nanosecond()), //nolint:gosec // Nanosecond is always in [0, 999999999]
		walExists:  walExists,
		walSize:    walSize,
		walModSec:  walModSec,
		walModNSec: walModNSec,
		enc:        wantEnc,
		writeGen:   readMemo.writeGen,
	}
	if load, ok := readMemo.loading[key]; ok {
		readMemo.Unlock()
		<-load.done
		return load.car, load.err
	}
	load := &sidecarLoad{done: make(chan struct{})}
	if readMemo.loading == nil {
		readMemo.loading = make(map[sidecarLoadKey]*sidecarLoad)
	}
	readMemo.loading[key] = load
	startWriteGen := readMemo.writeGen
	readMemo.Unlock()

	defer func() {
		readMemo.Lock()
		if readMemo.loading[key] == load {
			delete(readMemo.loading, key)
		}
		readMemo.Unlock()
		close(load.done)
	}()

	car, err := readFileHook(path)
	if err == nil && !wantEnc && walExists {
		car = applyWALToSidecar(dir, car)
	}
	load.car, load.err = car, err
	if err != nil {
		return car, err
	}
	readMemo.Lock()
	if readMemo.writeGen == startWriteGen {
		readMemo.path, readMemo.size, readMemo.mod, readMemo.enc = path, st.Size(), st.ModTime(), wantEnc
		readMemo.walExists, readMemo.walSize, readMemo.walMod = walExists, walSize, walMod
		readMemo.car = car
		touchMemo()
	}
	readMemo.Unlock()
	return car, nil
}

func applyWALToSidecar(dir string, car Sidecar) Sidecar {
	walGen, walCov, walVecs, walCount := readWAL(WALPath(dir), car.Model, car.Dim)
	if walCount == 0 && walGen == "" {
		return car
	}
	if walGen != "" {
		car.Generation = walGen
	}
	if walCov > 0 {
		car.Covered = walCov
	}
	if len(walVecs) == 0 {
		return car
	}
	if len(car.Vectors) == 0 {
		car.Vectors = walVecs
	} else {
		car.Vectors = mergeBaseAndWALVectors(car.Vectors, walVecs)
	}
	if car.djv2 && car.corpusSigma <= 0 && len(car.Vectors) >= 2 && car.Dim >= 2 {
		uniq := make([][]float32, 0, min(len(car.Vectors), 128))
		for _, v := range car.Vectors {
			uniq = append(uniq, v.Values)
			if len(uniq) >= 128 {
				break
			}
		}
		car.corpusSigma = computeCorpusSigma(uniq)
	}
	return car
}

func readPlainFileWithWAL(dir string, plain []byte) (Sidecar, error) {
	car, err := decodeSidecarBytes(plain, false)
	if err != nil {
		return Sidecar{}, err
	}
	return applyWALToSidecar(dir, car), nil
}

func djv3ExpectedBytes(p djv3Parsed) int {
	if p.uniqueVecs > 0 && p.dim > 0 {
		return p.lvqCodesOffset + len(p.lvqCodesB)
	}
	n := 26 + (4 + len(p.model)) + (4 + len(p.gen)) + 32
	if p.dim > 0 {
		n += p.dim * 4
		if p.abttPCs > 0 {
			n += p.abttPCs * p.dim * 4
		}
		if p.hasCanary {
			n += 24 + p.dim*4
		}
	}
	keyArenaLen := 0
	for _, k := range p.keys {
		keyArenaLen += len(k)
	}
	n += len(p.keys)*2 + keyArenaLen + len(p.keys)*4 + p.count*40
	return n
}

func djv2ExpectedBytes(p djv2Parsed) int {
	keyArenaLen := 0
	for _, k := range p.keys {
		keyArenaLen += len(k)
	}
	pos := 14 + (4 + len(p.model)) + (4 + len(p.gen)) + 32 + len(p.keys)*2 + keyArenaLen + p.count*40
	if rem := pos % djv2Align; rem != 0 {
		pos += djv2Align - rem
	}
	if p.uniqueVecs > 0 && p.dim > 0 {
		pos += p.uniqueVecs*8 + p.uniqueVecs*p.dim
	}
	return pos
}

func decodeSidecarBytes(plain []byte, strictEOF bool) (Sidecar, error) {
	if len(plain) < 4 {
		return Sidecar{}, errors.New("invalid vector sidecar")
	}
	switch [4]byte(plain[:4]) {
	case magicDJV3:
		p, err := parseDJV3Bytes(plain)
		if err != nil {
			return Sidecar{}, err
		}
		if strictEOF && djv3ExpectedBytes(p) != len(plain) {
			return Sidecar{}, errors.New("unexpected trailing data in encrypted vector sidecar")
		}
		out := Sidecar{
			Model:       p.model,
			Generation:  p.gen,
			Dim:         p.dim,
			Covered:     p.covered,
			Version:     p.version,
			Vectors:     make([]Vector, p.count),
			djv2:        true,
			djv3:        true,
			corpusSigma: p.corpusSigma,
			canaryIdent: p.canaryIdent,
			canaryHash:  p.canaryHash,
			canaryVec:   p.canaryVec,
		}
		if p.count == 0 {
			return out, nil
		}
		var floatArena []float32
		if p.uniqueVecs > 0 && p.dim > 0 {
			floatArena = make([]float32, p.uniqueVecs*p.dim)
			for u := range p.uniqueVecs {
				pOff := u * 12
				mn := math.Float32frombits(binary.LittleEndian.Uint32(p.lvqParamsB[pOff : pOff+4]))
				mx := math.Float32frombits(binary.LittleEndian.Uint32(p.lvqParamsB[pOff+4 : pOff+8]))
				dequantizeCenteredLVQ8(
					p.muGlobal,
					p.lvqCodesB[u*p.dim:(u+1)*p.dim],
					mn, mx,
					floatArena[u*p.dim:(u+1)*p.dim],
				)
			}
		}
		for i := range p.count {
			kid := binary.LittleEndian.Uint32(p.keyIDsB[i*4 : i*4+4])
			vid := binary.LittleEndian.Uint32(p.vecIDsB[i*4 : i*4+4])
			var vals []float32
			if p.dim > 0 && p.uniqueVecs > 0 {
				base := int(vid) * p.dim
				vals = floatArena[base : base+p.dim : base+p.dim]
			}
			var th [16]byte
			copy(th[:], p.hashesB[i*16:(i+1)*16])
			id := binary.LittleEndian.Uint64(p.identsB[i*8 : i*8+8])
			if p.version < 2 {
				id = 0
			}
			out.Vectors[i] = Vector{
				Offset:   int64(binary.LittleEndian.Uint64(p.offsetsB[i*8 : i*8+8])), //nolint:gosec // stored int64
				Ident:    id,
				Key:      p.keys[kid],
				Values:   vals,
				textHash: th,
			}
		}
		return out, nil
	case magicDJV2:
		p, err := parseDJV2Bytes(plain)
		if err != nil {
			return Sidecar{}, err
		}
		if strictEOF && djv2ExpectedBytes(p) != len(plain) {
			return Sidecar{}, errors.New("unexpected trailing data in encrypted vector sidecar")
		}
		out := Sidecar{
			Model:       p.model,
			Generation:  p.gen,
			Dim:         p.dim,
			Covered:     p.covered,
			Version:     p.version,
			Vectors:     make([]Vector, p.count),
			djv2:        true,
			corpusSigma: p.corpusSigma,
		}
		if p.count == 0 {
			return out, nil
		}
		var floatArena []float32
		if p.uniqueVecs > 0 && p.dim > 0 {
			floatArena = make([]float32, p.uniqueVecs*p.dim)
			for u := range p.uniqueVecs {
				mn := math.Float32frombits(binary.LittleEndian.Uint32(p.minMaxB[u*8 : u*8+4]))
				mx := math.Float32frombits(binary.LittleEndian.Uint32(p.minMaxB[u*8+4 : u*8+8]))
				dequantizeAsymUINT8(
					p.codesB[u*p.dim:(u+1)*p.dim],
					mn, mx,
					floatArena[u*p.dim:(u+1)*p.dim],
				)
			}
		}
		for i := range p.count {
			kid := binary.LittleEndian.Uint32(p.keyIDsB[i*4 : i*4+4])
			vid := binary.LittleEndian.Uint32(p.vecIDsB[i*4 : i*4+4])
			var vals []float32
			if p.dim > 0 && p.uniqueVecs > 0 {
				base := int(vid) * p.dim
				vals = floatArena[base : base+p.dim : base+p.dim]
			}
			var th [16]byte
			copy(th[:], p.hashesB[i*16:(i+1)*16])
			id := binary.LittleEndian.Uint64(p.identsB[i*8 : i*8+8])
			if p.version < 2 {
				id = 0
			}
			out.Vectors[i] = Vector{
				Offset:   int64(binary.LittleEndian.Uint64(p.offsetsB[i*8 : i*8+8])), //nolint:gosec // stored int64
				Ident:    id,
				Key:      p.keys[kid],
				Values:   vals,
				textHash: th,
			}
		}
		return out, nil
	case magic:
		br := bytes.NewReader(plain[4:])
		out, err := readDJV1Body(br)
		if err != nil {
			return Sidecar{}, err
		}
		if strictEOF && br.Len() > 0 {
			return Sidecar{}, errors.New("unexpected trailing data in encrypted vector sidecar")
		}
		return out, nil
	default:
		return Sidecar{}, errors.New("invalid vector sidecar")
	}
}

func readFile(path string) (Sidecar, error) {
	indexDir := strings.TrimSuffix(path, ".vectors.bin")
	dek, err := vault.CheckUnlocked(indexDir)
	if err != nil {
		return Sidecar{}, err
	}
	if len(dek) > 0 {
		defer clear(dek)
	}
	f, err := os.Open(path)
	if err != nil {
		return Sidecar{}, err
	}
	if len(dek) > 0 {
		defer func() { _ = f.Close() }()
		sr, sErr := vault.NewStreamReader(f, dek, vault.DomainEmbed)
		if sErr != nil {
			return Sidecar{}, sErr
		}
		plain, pErr := io.ReadAll(sr)
		if pErr != nil {
			clear(plain)
			return Sidecar{}, pErr
		}
		defer clear(plain)
		return decodeSidecarBytes(plain, true)
	}
	var got [4]byte
	_, rerr := io.ReadFull(f, got[:])
	if rerr != nil {
		_ = f.Close()
		return Sidecar{}, errors.New("invalid vector sidecar")
	}
	if got == magicDJV3 {
		_ = f.Close()
		return readDJV3File(path)
	}
	if got == magicDJV2 {
		_ = f.Close()
		return readDJV2File(path)
	}
	defer func() { _ = f.Close() }()
	if got != magic {
		return Sidecar{}, errors.New("invalid vector sidecar")
	}
	return readDJV1Body(bufio.NewReaderSize(f, 1<<16))
}

//nolint:gocritic // one err carries through the fixed field sequence
func readDJV1Body(r io.Reader) (Sidecar, error) {
	var err error
	var version, dim uint16
	var count, covered uint64
	var model, gen string
	if err = binary.Read(r, binary.LittleEndian, &version); err != nil || version < 1 || version > sidecarVersion {
		return Sidecar{}, errors.New("unsupported vector sidecar")
	}
	if err = binary.Read(r, binary.LittleEndian, &dim); err != nil {
		return Sidecar{}, err
	}
	if model, err = readString(r); err != nil {
		return Sidecar{}, err
	}
	if gen, err = readString(r); err != nil {
		return Sidecar{}, err
	}
	if err = binary.Read(r, binary.LittleEndian, &count); err != nil {
		return Sidecar{}, err
	}
	if count > 10_000_000 || dim > 16_384 {
		return Sidecar{}, errors.New("invalid vector sidecar dimensions")
	}
	if err = binary.Read(r, binary.LittleEndian, &covered); err != nil {
		return Sidecar{}, err
	}
	out := Sidecar{Model: model, Generation: gen, Dim: int(dim), Covered: int(covered), Vectors: make([]Vector, count), Version: version}
	var floatArena []float32
	if count > 0 && out.Dim > 0 {
		floatArena = make([]float32, int(count)*out.Dim)
	}
	for i := range out.Vectors {
		if err = binary.Read(r, binary.LittleEndian, &out.Vectors[i].Offset); err != nil {
			return Sidecar{}, err
		}
		if version >= 2 {
			if err = binary.Read(r, binary.LittleEndian, &out.Vectors[i].Ident); err != nil {
				return Sidecar{}, err
			}
		}
		if out.Vectors[i].Key, err = readString(r); err != nil {
			return Sidecar{}, err
		}
		if out.Dim > 0 {
			out.Vectors[i].Values = floatArena[i*out.Dim : (i+1)*out.Dim : (i+1)*out.Dim]
			if err = binary.Read(r, binary.LittleEndian, out.Vectors[i].Values); err != nil {
				return Sidecar{}, err
			}
		} else {
			out.Vectors[i].Values = make([]float32, 0)
		}
	}
	return out, nil
}

// write publishes the compacted DJV3 sidecar in one atomic step and retires any
// superseded .vectors.wal once the new base file is durable.
func write(dir string, s Sidecar) error {
	dek, err := vault.CheckUnlocked(dir)
	if err != nil {
		return err
	}
	if len(dek) > 0 {
		defer clear(dek)
	}
	invalidateReadMemo()
	s.djv2 = true
	s.djv3 = true
	if err := atomicfile.WriteStream(Path(dir), 0o600, func(w io.Writer) error {
		dst := w
		var sw io.WriteCloser
		if len(dek) > 0 {
			var sErr error
			sw, sErr = vault.NewStreamWriter(w, dek, vault.DomainEmbed)
			if sErr != nil {
				return sErr
			}
			dst = sw
		}
		if wErr := writeDJV3Stream(dst, s); wErr != nil {
			return wErr
		}
		if sw != nil {
			return sw.Close()
		}
		return nil
	}); err != nil {
		return err
	}
	_ = os.Remove(WALPath(dir))
	return nil
}

// writeDJV2 publishes a legacy DJV2 AsymUINT8 sidecar, retained for explicit
// backward-compatibility and size-parity tests.
func writeDJV2(dir string, s Sidecar) error {
	invalidateReadMemo()
	s.djv2 = true
	if err := atomicfile.WriteStream(Path(dir), 0o600, func(w io.Writer) error {
		return writeDJV2Stream(w, s)
	}); err != nil {
		return err
	}
	_ = os.Remove(WALPath(dir))
	return nil
}

// writeDJV1 writes a legacy DJV1 float32 sidecar, kept for backward-compatibility
// and sizing parity tests.
func writeDJV1(dir string, s Sidecar) error {
	invalidateReadMemo()
	if err := atomicfile.WriteStream(Path(dir), 0o600, func(w io.Writer) error {
		ew := &errWriter{w: w}
		ew.write(magic[:])
		ew.num(sidecarVersion)
		ew.num(uint16(s.Dim)) //nolint:gosec // model dimensions are far below 65536, and readFile refuses above 16384
		ew.str(s.Model)
		ew.str(s.Generation)
		ew.num(uint64(len(s.Vectors)))
		ew.num(uint64(s.Covered)) //nolint:gosec // a count, never negative
		for _, v := range s.Vectors {
			ew.num(v.Offset)
			ew.num(v.Ident)
			ew.str(v.Key)
			ew.num(v.Values)
		}
		return ew.err
	}); err != nil {
		return err
	}
	_ = os.Remove(WALPath(dir))
	return nil
}

// errWriter keeps the first error and ignores everything after it.
type errWriter struct {
	w   io.Writer
	err error
}

func (e *errWriter) write(b []byte) {
	if e.err == nil {
		_, e.err = e.w.Write(b)
	}
}

func (e *errWriter) num(v any) {
	if e.err == nil {
		e.err = binary.Write(e.w, binary.LittleEndian, v)
	}
}

func (e *errWriter) str(v string) {
	if e.err == nil {
		e.err = writeString(e.w, v)
	}
}

func writeString(w interface{ Write([]byte) (int, error) }, s string) error {
	if err := binary.Write(w, binary.LittleEndian, uint32(len(s))); err != nil { //nolint:gosec // model names and session keys are far below 4 GiB
		return err
	}
	_, err := w.Write([]byte(s))
	return err
}

func readString(r io.Reader) (string, error) {
	var n uint32
	if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
		return "", err
	}
	if n > 1<<20 {
		return "", errors.New("sidecar string exceeds limit")
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return "", err
	}
	return string(b), nil
}

// Cosine is the cosine similarity of a and b, zero when they differ in length
// or either is empty or all zeros. Unrolled in float32 and skips math.Sqrt when
// both vectors are already unit-normalized.
func Cosine(a, b []float32) float64 {
	n := len(a)
	if n != len(b) || n == 0 {
		return 0
	}
	var dot0, dot1, dot2, dot3 float32
	var aa0, aa1, aa2, aa3 float32
	var bb0, bb1, bb2, bb3 float32
	i := 0
	for ; i+3 < n; i += 4 {
		x0, x1, x2, x3 := a[i], a[i+1], a[i+2], a[i+3]
		y0, y1, y2, y3 := b[i], b[i+1], b[i+2], b[i+3]
		dot0 += x0 * y0
		dot1 += x1 * y1
		dot2 += x2 * y2
		dot3 += x3 * y3
		aa0 += x0 * x0
		aa1 += x1 * x1
		aa2 += x2 * x2
		aa3 += x3 * x3
		bb0 += y0 * y0
		bb1 += y1 * y1
		bb2 += y2 * y2
		bb3 += y3 * y3
	}
	for ; i < n; i++ {
		x, y := a[i], b[i]
		dot0 += x * y
		aa0 += x * x
		bb0 += y * y
	}
	dot := float64((dot0 + dot1) + (dot2 + dot3))
	aa := float64((aa0 + aa1) + (aa2 + aa3))
	bb := float64((bb0 + bb1) + (bb2 + bb3))
	if aa == 0 || bb == 0 {
		return 0
	}
	prod := aa * bb
	if math.Abs(prod-1.0) <= 1e-5 {
		return dot
	}
	return dot / math.Sqrt(prod)
}
