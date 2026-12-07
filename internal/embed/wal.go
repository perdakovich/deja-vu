package embed

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"math"
	"os"
	"strings"

	"github.com/vshulcz/deja-vu/internal/vault"
)

var (
	walFileMagic  = [4]byte{'D', 'J', 'W', '2'}
	walFrameMagic = [4]byte{'D', 'W', 'A', 'L'}
)

const (
	walVersion uint16 = 1
	// walCompactRatio: compact .vectors.wal into base DJV2 .vectors.bin once
	// WAL record count reaches >= 1/walCompactRatio (10%) of base count.
	walCompactRatio = 10
)

// WALPath is where the append-only incremental vector write-ahead log lives
// beside Path(dir), outside index.db so atomic index swaps preserve it.
func WALPath(dir string) string {
	return strings.TrimSuffix(dir, string(os.PathSeparator)) + ".vectors.wal"
}

// CompactWAL folds any pending .vectors.wal entries into a compacted DJV2
// .vectors.bin file and removes .vectors.wal.
func CompactWAL(dir string) error {
	if _, err := os.Stat(WALPath(dir)); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	car, err := readFileWithWAL(dir)
	if err != nil {
		return err
	}
	return write(dir, car)
}

func writeWALHeader(w io.Writer, model string, dim int) error {
	var hdr [8]byte
	copy(hdr[:4], walFileMagic[:])
	binary.LittleEndian.PutUint16(hdr[4:6], walVersion)
	binary.LittleEndian.PutUint16(hdr[6:8], uint16(dim)) //nolint:gosec // dim <= 16384
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	return writeString(w, model)
}

// appendWALBatch appends one CRC32-protected batch of new vectors to .vectors.wal
// in O(len(batch)) I/O without rewriting .vectors.bin.
func appendWALBatch(dir, model, gen string, dim, covered int, batch []Vector) error {
	walPath := WALPath(dir)
	f, err := os.OpenFile(walPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if fi.Size() == 0 {
		if err := writeWALHeader(f, model, dim); err != nil {
			return err
		}
	} else {
		okHeader := false
		var hdr [8]byte
		if _, err := f.ReadAt(hdr[:], 0); err == nil && [4]byte(hdr[:4]) == walFileMagic {
			ver := binary.LittleEndian.Uint16(hdr[4:6])
			wdim := int(binary.LittleEndian.Uint16(hdr[6:8]))
			if ver == walVersion && wdim == dim {
				if _, err := f.Seek(8, io.SeekStart); err == nil {
					if wmodel, merr := readString(f); merr == nil && wmodel == model {
						okHeader = true
					}
				}
			}
		}
		if !okHeader {
			if err := f.Truncate(0); err != nil {
				return err
			}
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return err
			}
			if err := writeWALHeader(f, model, dim); err != nil {
				return err
			}
		} else if _, err := f.Seek(0, io.SeekEnd); err != nil {
			return err
		}
	}

	var payload bytes.Buffer
	_ = writeString(&payload, gen)
	var b8 [8]byte
	binary.LittleEndian.PutUint64(b8[:], uint64(covered)) //nolint:gosec // non-negative
	payload.Write(b8[:])
	var b4 [4]byte
	binary.LittleEndian.PutUint32(b4[:], uint32(len(batch))) //nolint:gosec // bounded batch
	payload.Write(b4[:])

	codes := make([]uint8, dim)
	for _, v := range batch {
		if dim > 0 && len(v.Values) != dim {
			return errors.New("WAL batch vector dimension mismatch")
		}
		binary.LittleEndian.PutUint64(b8[:], uint64(v.Offset)) //nolint:gosec // int64 bit pattern
		payload.Write(b8[:])
		binary.LittleEndian.PutUint64(b8[:], v.Ident)
		payload.Write(b8[:])
		payload.Write(v.textHash[:])
		_ = writeString(&payload, v.Key)
		if dim > 0 {
			mn, mx := quantizeAsymUINT8(v.Values, codes)
			binary.LittleEndian.PutUint32(b4[:], math.Float32bits(mn))
			payload.Write(b4[:])
			binary.LittleEndian.PutUint32(b4[:], math.Float32bits(mx))
			payload.Write(b4[:])
			payload.Write(codes)
		}
	}

	body := payload.Bytes()
	var frameHdr [12]byte
	copy(frameHdr[:4], walFrameMagic[:])
	binary.LittleEndian.PutUint32(frameHdr[4:8], uint32(len(body))) //nolint:gosec // bounded batch payload
	binary.LittleEndian.PutUint32(frameHdr[8:12], crc32.ChecksumIEEE(body))

	if _, err := f.Write(frameHdr[:]); err != nil {
		return err
	}
	if _, err := f.Write(body); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	invalidateReadMemo()
	return nil
}

// readWAL replays valid CRC32-verified frames from walPath matching wantModel and wantDim.
// A torn trailing frame (crash mid-append) stops replay cleanly at the last valid frame.
func readWAL(walPath, wantModel string, wantDim int) (lastGen string, lastCovered int, out []Vector, walRecords int) {
	data, err := os.ReadFile(walPath)
	if err != nil || len(data) < 12 {
		return "", 0, nil, 0
	}
	if [4]byte(data[:4]) != walFileMagic {
		return "", 0, nil, 0
	}
	ver := binary.LittleEndian.Uint16(data[4:6])
	dim := int(binary.LittleEndian.Uint16(data[6:8]))
	if ver != walVersion || (wantDim > 0 && dim != wantDim) {
		return "", 0, nil, 0
	}
	r := bytes.NewReader(data[8:])
	model, err := readString(r)
	if err != nil || (wantModel != "" && model != wantModel) {
		return "", 0, nil, 0
	}

	sharedByHash := make(map[[16]byte][]float32)
	var zeroHash [16]byte
	for r.Len() >= 12 {
		var frameHdr [12]byte
		if _, err := io.ReadFull(r, frameHdr[:]); err != nil {
			break
		}
		if [4]byte(frameHdr[:4]) != walFrameMagic {
			break
		}
		frameLen := int(binary.LittleEndian.Uint32(frameHdr[4:8]))
		wantCRC := binary.LittleEndian.Uint32(frameHdr[8:12])
		if frameLen < 0 || frameLen > r.Len() {
			break
		}
		body := make([]byte, frameLen)
		if _, err := io.ReadFull(r, body); err != nil {
			break
		}
		if crc32.ChecksumIEEE(body) != wantCRC {
			break
		}
		gen, cov, batch, ok := decodeWALFrameBody(body, dim, sharedByHash, zeroHash)
		if !ok {
			break
		}
		lastGen = gen
		lastCovered = cov
		out = append(out, batch...)
		walRecords += len(batch)
	}
	return lastGen, lastCovered, out, walRecords
}

func decodeWALFrameBody(body []byte, dim int, sharedByHash map[[16]byte][]float32, zeroHash [16]byte) (gen string, covered int, vecs []Vector, ok bool) {
	br := bytes.NewReader(body)
	var err error
	gen, err = readString(br)
	if err != nil || br.Len() < 12 {
		return "", 0, nil, false
	}
	var b8 [8]byte
	_, _ = io.ReadFull(br, b8[:])
	covered = int(binary.LittleEndian.Uint64(b8[:])) //nolint:gosec // non-negative
	var b4 [4]byte
	_, _ = io.ReadFull(br, b4[:])
	n := int(binary.LittleEndian.Uint32(b4[:]))
	if n < 0 || n > 1_000_000 {
		return "", 0, nil, false
	}
	vecs = make([]Vector, 0, n)
	codes := make([]uint8, dim)
	for range n {
		if br.Len() < 8+8+16+4 {
			return "", 0, nil, false
		}
		_, _ = io.ReadFull(br, b8[:])
		off := int64(binary.LittleEndian.Uint64(b8[:])) //nolint:gosec // stored int64
		_, _ = io.ReadFull(br, b8[:])
		ident := binary.LittleEndian.Uint64(b8[:])
		var th [16]byte
		_, _ = io.ReadFull(br, th[:])
		key, kerr := readString(br)
		if kerr != nil {
			return "", 0, nil, false
		}
		var vals []float32
		if dim > 0 {
			if br.Len() < 8+dim {
				return "", 0, nil, false
			}
			_, _ = io.ReadFull(br, b4[:])
			mn := math.Float32frombits(binary.LittleEndian.Uint32(b4[:]))
			_, _ = io.ReadFull(br, b4[:])
			mx := math.Float32frombits(binary.LittleEndian.Uint32(b4[:]))
			_, _ = io.ReadFull(br, codes)
			if th != zeroHash {
				if existing, found := sharedByHash[th]; found {
					vals = existing
				}
			}
			if vals == nil {
				vals = make([]float32, dim)
				dequantizeAsymUINT8(codes, mn, mx, vals)
				if th != zeroHash {
					sharedByHash[th] = vals
				}
			}
		}
		vecs = append(vecs, Vector{
			Offset:   off,
			Ident:    ident,
			Key:      key,
			Values:   vals,
			textHash: th,
		})
	}
	return gen, covered, vecs, true
}

func mergeBaseAndWALVectors(base, walVecs []Vector) []Vector {
	seenIdent := make(map[uint64]int, len(base)+len(walVecs))
	merged := make([]Vector, 0, len(base)+len(walVecs))
	for _, v := range base {
		if v.Ident != 0 {
			seenIdent[v.Ident] = len(merged)
		}
		merged = append(merged, v)
	}
	for _, v := range walVecs {
		if v.Ident != 0 {
			if idx, dup := seenIdent[v.Ident]; dup {
				merged[idx] = v
				continue
			}
			seenIdent[v.Ident] = len(merged)
		}
		merged = append(merged, v)
	}
	return merged
}

func readFileWithWAL(dir string) (Sidecar, error) {
	dek, err := vault.CheckUnlocked(dir)
	if err != nil {
		return Sidecar{}, err
	}
	enc := len(dek) > 0
	if enc {
		clear(dek)
	}
	car, err := readFile(Path(dir))
	if err != nil || enc {
		return car, err
	}
	walGen, walCov, walVecs, walCount := readWAL(WALPath(dir), car.Model, car.Dim)
	if walCount == 0 && walGen == "" {
		return car, nil
	}
	if walGen != "" {
		car.Generation = walGen
	}
	if walCov > 0 {
		car.Covered = walCov
	}
	if len(walVecs) == 0 {
		return car, nil
	}
	// Deduplicate by Ident (keep newest from WAL if same Ident was updated).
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
	return car, nil
}
