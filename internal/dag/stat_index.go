package dag

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

var statIndexMagic = [8]byte{'L', 'L', 'G', 'S', 'I', '0', '0', 2}

const maxPersistedStatEntries = 32768

// DefaultStatTickMargin is the racy-window guard around file ctime/mtime used
// by StatIndex to prevent missed updates on coarse-granularity filesystems.
const DefaultStatTickMargin = 2 * time.Second

type fileMeta struct {
	dev      uint64
	ino      uint64
	ctimeNS  int64
	mtimeNS  int64
	size     int64
	hasCtime bool
}

type statEntry struct {
	meta    fileMeta
	digest  [32]byte
	smudged bool
}

// StatIndex provides a stat-first SHA-256 content cache keyed by
// (dev, ino, ctime_ns, mtime_ns, size) with write-time racy-tick `smudged`
// protection (mirroring racy-git semantics).
//
// Invariants:
//   - Any metadata difference (dev, ino, ctime_ns, mtime_ns, size) forces a full
//     SHA-256 re-hash (closing same-length overwrites with restored mtime).
//   - An entry recorded while `|now - ctime| < tickMargin` or `|now - mtime| < tickMargin`
//     or on a coarse/ctime-less filesystem is marked `smudged = true`.
//   - Timestamps further than tickMargin into the future (archive extraction /
//     clock skew) are outside the current write tick window and do not stay
//     permanently racy.
//   - A `smudged` entry ALWAYS forces re-hashing on subsequent lookups and clears
//     `smudged` only after a later re-hash observes unchanged content outside
//     the racy tick margin.
type StatIndex struct {
	mu         sync.Mutex
	saveMu     sync.Mutex
	tickMargin time.Duration
	now        func() time.Time
	statMeta   func(path string) (fileMeta, error)
	entries    map[string]statEntry
	gen        map[string]uint64
	dirty      atomic.Bool
}

// NewStatIndex creates a StatIndex with the given racy-tick margin and clock
// (defaulting to DefaultStatTickMargin and time.Now).
func NewStatIndex(tickMargin time.Duration, now func() time.Time) *StatIndex {
	if tickMargin <= 0 {
		tickMargin = DefaultStatTickMargin
	}
	if now == nil {
		now = time.Now
	}
	return &StatIndex{
		tickMargin: tickMargin,
		now:        now,
		statMeta: func(path string) (fileMeta, error) {
			info, err := os.Stat(path)
			if err != nil {
				return fileMeta{}, err
			}
			return readFileMeta(info), nil
		},
		entries: make(map[string]statEntry),
		gen:     make(map[string]uint64),
	}
}

// Invalidate drops the cached stat entry for path and advances its generation
// so any concurrent in-flight Digest cannot resurrect stale state.
func (s *StatIndex) Invalidate(path string) {
	if s == nil {
		return
	}
	clean := filepath.Clean(path)
	s.mu.Lock()
	prev, existed := s.entries[clean]
	delete(s.entries, clean)
	s.gen[clean]++
	s.mu.Unlock()
	if existed && !prev.smudged && prev.meta.hasCtime {
		s.dirty.Store(true)
	}
}

// CachedSize returns the last recorded byte size of path from in-memory stat
// metadata without performing a filesystem stat syscall. Used for scheduling
// priority estimates only (never for cache soundness).
func (s *StatIndex) CachedSize(path string) (int64, bool) {
	if s == nil || path == "" {
		return 0, false
	}
	clean := filepath.Clean(path)
	s.mu.Lock()
	ent, ok := s.entries[clean]
	s.mu.Unlock()
	if !ok {
		return 0, false
	}
	return ent.meta.size, true
}

// Digest returns the SHA-256 content digest of path and reports whether file
// bytes were re-hashed (`rehashed == false` indicates a verified stat hit).
func (s *StatIndex) Digest(path string) (digest [32]byte, rehashed bool, err error) {
	digest, _, rehashed, err = s.DigestAndSize(path)
	return digest, rehashed, err
}

// DigestAndSize returns the SHA-256 content digest and verified byte size of
// path, reporting whether file bytes were re-hashed (`rehashed == false`
// indicates a verified stat hit).
func (s *StatIndex) DigestAndSize(path string) (digest [32]byte, size int64, rehashed bool, err error) {
	clean := filepath.Clean(path)

	// Capture generation and prior entry before statMeta so any concurrent
	// Invalidate or newer Digest commit blocks stale fast-path hits and stale
	// write-back resurrection.
	s.mu.Lock()
	startGen := s.gen[clean]
	prev, ok := s.entries[clean]
	s.mu.Unlock()

	meta, err := s.statMeta(clean)
	if err != nil {
		return [32]byte{}, 0, false, err
	}
	nowNS := s.now().UnixNano()
	marginNS := s.tickMargin.Nanoseconds()

	isRacyTS := func(ts int64, tNS int64) bool {
		d := tNS - ts
		return d < marginNS && d > -marginNS
	}
	isRacy := func(m fileMeta, tNS int64) bool {
		if !m.hasCtime {
			return true
		}
		return isRacyTS(m.ctimeNS, tNS) || isRacyTS(m.mtimeNS, tNS)
	}

	if ok && !prev.smudged && prev.meta == meta && !isRacy(meta, nowNS) {
		s.mu.Lock()
		stillValid := s.gen[clean] == startGen
		if !stillValid {
			startGen = s.gen[clean]
			prev, ok = s.entries[clean]
		}
		s.mu.Unlock()
		if stillValid {
			return prev.digest, meta.size, false, nil
		}
		meta, err = s.statMeta(clean)
		if err != nil {
			return [32]byte{}, 0, false, err
		}
		nowNS = s.now().UnixNano()
	}

	sum, err := hashFileSHA256(clean)
	if err != nil {
		return [32]byte{}, 0, true, err
	}
	// Re-stat after hashing so concurrent in-flight edits are captured.
	postMeta, err := s.statMeta(clean)
	if err != nil {
		return [32]byte{}, 0, true, err
	}
	recordNS := s.now().UnixNano()

	coarseCtime := postMeta.hasCtime && postMeta.ctimeNS%int64(time.Second) == 0
	racyObs := isRacy(meta, nowNS) || isRacy(postMeta, recordNS)
	settledSameContent := ok && prev.meta == postMeta && prev.digest == sum && postMeta == meta && !racyObs
	smudged := postMeta != meta || racyObs || (coarseCtime && !settledSameContent)

	markDirty := false
	s.mu.Lock()
	if s.gen[clean] == startGen {
		curPrev, curOK := s.entries[clean]
		wasSettled := curOK && !curPrev.smudged && curPrev.meta.hasCtime
		s.entries[clean] = statEntry{
			meta:    postMeta,
			digest:  sum,
			smudged: smudged,
		}
		s.gen[clean]++
		if (!smudged && postMeta.hasCtime) || wasSettled {
			markDirty = true
		}
	} else if curPrev, curOK := s.entries[clean]; curOK && !curPrev.smudged && curPrev.meta == postMeta && curPrev.digest != sum {
		// Another concurrent Digest settled a conflicting digest for the exact
		// same fileMeta (e.g. a same-tick rewrite spanned overlapping reads).
		// Force the entry back to smudged so it cannot serve hits or persist.
		curPrev.smudged = true
		s.entries[clean] = curPrev
		s.gen[clean]++
		if curPrev.meta.hasCtime {
			markDirty = true
		}
	}
	s.mu.Unlock()
	if markDirty {
		s.dirty.Store(true)
	}
	return sum, postMeta.size, true, nil
}

// LoadFile merges settled stat entries from a persisted binary index file into
// s. Missing or corrupt files are ignored cleanly so callers fall back to full
// SHA-256 hashing without error.
func (s *StatIndex) LoadFile(path string) error {
	if s == nil || path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if len(raw) < len(statIndexMagic)+4 || !slices.Equal(raw[:len(statIndexMagic)], statIndexMagic[:]) {
		return nil
	}
	off := len(statIndexMagic)
	count := int(binary.LittleEndian.Uint32(raw[off : off+4]))
	off += 4
	if count < 0 || count > maxPersistedStatEntries {
		return nil
	}

	loaded := make(map[string]statEntry, count)
	for range count {
		if off+2 > len(raw) {
			return nil
		}
		pLen := int(binary.LittleEndian.Uint16(raw[off : off+2]))
		off += 2
		const recFixed = 8 + 8 + 8 + 8 + 8 + 32 // dev, ino, ctimeNS, mtimeNS, size, digest
		if pLen <= 0 || off+pLen+recFixed > len(raw) {
			return nil
		}
		p := string(raw[off : off+pLen])
		off += pLen
		meta := fileMeta{
			dev:      binary.LittleEndian.Uint64(raw[off : off+8]),
			ino:      binary.LittleEndian.Uint64(raw[off+8 : off+16]),
			ctimeNS:  int64(binary.LittleEndian.Uint64(raw[off+16 : off+24])),
			mtimeNS:  int64(binary.LittleEndian.Uint64(raw[off+24 : off+32])),
			size:     int64(binary.LittleEndian.Uint64(raw[off+32 : off+40])),
			hasCtime: true,
		}
		var digest [32]byte
		copy(digest[:], raw[off+40:off+72])
		off += recFixed
		loaded[p] = statEntry{
			meta:    meta,
			digest:  digest,
			smudged: false,
		}
	}

	rejected := false
	s.mu.Lock()
	for k, v := range loaded {
		cur, exists := s.entries[k]
		if !exists {
			if s.gen[k] == 0 {
				s.entries[k] = v
			} else {
				rejected = true
			}
		} else if cur.smudged || cur.meta != v.meta || cur.digest != v.digest {
			rejected = true
		}
	}
	s.mu.Unlock()
	if rejected {
		s.dirty.Store(true)
	}
	return nil
}

// SaveFile atomically persists settled stat entries to path when settled
// entries have changed since the last SaveFile call. Smudged or ctime-less
// entries are never persisted.
func (s *StatIndex) SaveFile(path string) error {
	if s == nil || path == "" {
		return nil
	}
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	if !s.dirty.Swap(false) {
		return nil
	}
	type item struct {
		path string
		ent  statEntry
	}
	s.mu.Lock()
	items := make([]item, 0, len(s.entries))
	for k, v := range s.entries {
		if v.smudged || !v.meta.hasCtime || len(k) == 0 || len(k) > 0xffff {
			continue
		}
		items = append(items, item{path: k, ent: v})
	}
	s.mu.Unlock()
	slices.SortFunc(items, func(a, b item) int {
		if a.path < b.path {
			return -1
		}
		if a.path > b.path {
			return 1
		}
		return 0
	})
	if len(items) > maxPersistedStatEntries {
		items = items[:maxPersistedStatEntries]
	}

	const recFixed = 2 + 8 + 8 + 8 + 8 + 8 + 32
	total := len(statIndexMagic) + 4
	for _, it := range items {
		total += recFixed + len(it.path)
	}
	buf := make([]byte, 0, total)
	buf = append(buf, statIndexMagic[:]...)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(items)))
	for _, it := range items {
		buf = binary.LittleEndian.AppendUint16(buf, uint16(len(it.path)))
		buf = append(buf, it.path...)
		buf = binary.LittleEndian.AppendUint64(buf, it.ent.meta.dev)
		buf = binary.LittleEndian.AppendUint64(buf, it.ent.meta.ino)
		buf = binary.LittleEndian.AppendUint64(buf, uint64(it.ent.meta.ctimeNS))
		buf = binary.LittleEndian.AppendUint64(buf, uint64(it.ent.meta.mtimeNS))
		buf = binary.LittleEndian.AppendUint64(buf, uint64(it.ent.meta.size))
		buf = append(buf, it.ent.digest[:]...)
	}
	if err := PublishFile(path, buf, cacheFilePerm); err != nil {
		s.dirty.Store(true)
		return err
	}
	return nil
}

func hashFileSHA256(path string) ([32]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return [32]byte{}, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return [32]byte{}, err
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out, nil
}
