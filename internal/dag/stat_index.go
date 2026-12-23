package dag

import (
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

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
	tickMargin time.Duration
	now        func() time.Time
	statMeta   func(path string) (fileMeta, error)
	entries    map[string]statEntry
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
	}
}

// Invalidate drops the cached stat entry for path.
func (s *StatIndex) Invalidate(path string) {
	if s == nil {
		return
	}
	clean := filepath.Clean(path)
	s.mu.Lock()
	delete(s.entries, clean)
	s.mu.Unlock()
}

// Digest returns the SHA-256 content digest of path and reports whether file
// bytes were re-hashed (`rehashed == false` indicates a verified stat hit).
func (s *StatIndex) Digest(path string) (digest [32]byte, rehashed bool, err error) {
	clean := filepath.Clean(path)
	meta, err := s.statMeta(clean)
	if err != nil {
		return [32]byte{}, false, err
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

	s.mu.Lock()
	prev, ok := s.entries[clean]
	s.mu.Unlock()

	if ok && !prev.smudged && prev.meta == meta && !isRacy(meta, nowNS) {
		return prev.digest, false, nil
	}

	sum, err := hashFileSHA256(clean)
	if err != nil {
		return [32]byte{}, true, err
	}
	// Re-stat after hashing so concurrent in-flight edits are captured.
	postMeta, err := s.statMeta(clean)
	if err != nil {
		return [32]byte{}, true, err
	}
	recordNS := s.now().UnixNano()

	coarseCtime := postMeta.hasCtime && postMeta.ctimeNS%int64(time.Second) == 0
	settledSameContent := ok && prev.digest == sum && postMeta == meta && !isRacy(postMeta, recordNS)
	smudged := postMeta != meta || isRacy(postMeta, recordNS) || (coarseCtime && !settledSameContent)

	s.mu.Lock()
	s.entries[clean] = statEntry{
		meta:    postMeta,
		digest:  sum,
		smudged: smudged,
	}
	s.mu.Unlock()
	return sum, true, nil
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
