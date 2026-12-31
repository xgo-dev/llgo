package dag

import (
	"crypto/sha256"
	"path/filepath"
	"slices"
	"sync"

	"github.com/xgo-dev/llgo/packages"
)

// overlayIndex indexes an immutable source overlay map once per cached overlay
// configuration. Per-file SHA-256 digests and the whole-overlay digest are
// computed lazily on demand so fresh CLI builds pay zero hashing cost for
// overlaid files they never touch.
type overlayIndex struct {
	files      map[string][]byte
	cleanFiles map[string][]byte
	dirNative  map[string][]string

	digestMu   sync.RWMutex
	digests    map[string][32]byte
	digestOnce sync.Once
	digest     [32]byte
}

func newOverlayIndex(files map[string][]byte) *overlayIndex {
	if len(files) == 0 {
		return &overlayIndex{}
	}
	idx := &overlayIndex{
		files:      files,
		cleanFiles: make(map[string][]byte, len(files)),
		dirNative:  make(map[string][]string),
	}
	for k, v := range files {
		ck := filepath.Clean(k)
		idx.cleanFiles[ck] = v
		if v != nil && isSiblingNativeExt(ck) {
			dir := filepath.Dir(ck)
			idx.dirNative[dir] = append(idx.dirNative[dir], ck)
		}
	}
	for dir, list := range idx.dirNative {
		slices.Sort(list)
		idx.dirNative[dir] = slices.Compact(list)
	}
	return idx
}

func mergeOverlayIndex(base *overlayIndex, user map[string][]byte) *overlayIndex {
	if len(user) == 0 {
		if base == nil {
			return &overlayIndex{}
		}
		return base
	}
	if base == nil || len(base.files) == 0 {
		return newOverlayIndex(user)
	}
	merged := make(map[string][]byte, len(base.files)+len(user))
	cleanFiles := make(map[string][]byte, len(base.cleanFiles)+len(user))
	for k, v := range base.files {
		merged[k] = v
	}
	for ck, v := range base.cleanFiles {
		cleanFiles[ck] = v
	}
	var digests map[string][32]byte
	base.digestMu.RLock()
	if len(base.digests) > 0 {
		digests = make(map[string][32]byte, len(base.digests))
		for ck, sum := range base.digests {
			digests[ck] = sum
		}
	}
	base.digestMu.RUnlock()

	dirNative := make(map[string][]string, len(base.dirNative)+4)
	for dir, list := range base.dirNative {
		dirNative[dir] = slices.Clone(list)
	}
	dirtyDirs := make(map[string]bool)
	for k, v := range user {
		merged[k] = v
		ck := filepath.Clean(k)
		cleanFiles[ck] = v
		if digests != nil {
			delete(digests, ck)
		}
		if isSiblingNativeExt(ck) {
			dirtyDirs[filepath.Dir(ck)] = true
		}
	}
	if len(dirtyDirs) > 0 {
		for dir := range dirtyDirs {
			delete(dirNative, dir)
		}
		for ck, v := range cleanFiles {
			if v == nil || !isSiblingNativeExt(ck) {
				continue
			}
			dir := filepath.Dir(ck)
			if dirtyDirs[dir] {
				dirNative[dir] = append(dirNative[dir], ck)
			}
		}
		for dir := range dirtyDirs {
			if list := dirNative[dir]; len(list) > 1 {
				slices.Sort(list)
				dirNative[dir] = slices.Compact(list)
			}
		}
	}
	return &overlayIndex{
		files:      merged,
		cleanFiles: cleanFiles,
		dirNative:  dirNative,
		digests:    digests,
	}
}

func (idx *overlayIndex) fileDigest(cleanKey string, data []byte) [32]byte {
	idx.digestMu.RLock()
	sum, ok := idx.digests[cleanKey]
	idx.digestMu.RUnlock()
	if ok {
		return sum
	}
	sum = sha256.Sum256(data)
	idx.digestMu.Lock()
	if idx.digests == nil {
		idx.digests = make(map[string][32]byte, 32)
	}
	idx.digests[cleanKey] = sum
	idx.digestMu.Unlock()
	return sum
}

// Digest returns the canonical SHA-256 digest of the entire overlay map,
// computing and caching it lazily on first call.
func (idx *overlayIndex) Digest() [32]byte {
	if idx == nil || len(idx.files) == 0 {
		return [32]byte{}
	}
	idx.digestOnce.Do(func() {
		keys := make([]string, 0, len(idx.files))
		for k := range idx.files {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		h := sha256.New()
		writeLenStr(h, "llgo-overlay-v1")
		writeU64(h, uint64(len(keys)))
		for _, k := range keys {
			writeLenStr(h, k)
			v := idx.files[k]
			if v == nil {
				h.Write([]byte{0})
				continue
			}
			h.Write([]byte{1})
			sum := idx.fileDigest(filepath.Clean(k), v)
			h.Write(sum[:])
		}
		h.Sum(idx.digest[:0])
	})
	return idx.digest
}

func (idx *overlayIndex) lookup(path string, node *packages.GraphNode) ([]byte, bool) {
	clean := filepath.Clean(path)
	if node != nil && node.SourceOverlay != nil {
		if data, ok := node.SourceOverlay[path]; ok {
			return data, true
		}
		if data, ok := node.SourceOverlay[clean]; ok {
			return data, true
		}
		if !filepath.IsAbs(clean) {
			if abs, err := filepath.Abs(clean); err == nil {
				if data, ok := node.SourceOverlay[abs]; ok {
					return data, true
				}
			}
		}
	}
	if idx != nil && len(idx.files) > 0 {
		if data, ok := idx.files[path]; ok {
			return data, true
		}
		if data, ok := idx.cleanFiles[clean]; ok {
			return data, true
		}
		if !filepath.IsAbs(clean) {
			if abs, err := filepath.Abs(clean); err == nil {
				if data, ok := idx.cleanFiles[abs]; ok {
					return data, true
				}
			}
		}
	}
	return nil, false
}

func (idx *overlayIndex) lookupDigestAndSize(path string, node *packages.GraphNode) (sum [32]byte, size int64, deleted bool, ok bool) {
	clean := filepath.Clean(path)
	if node != nil && node.SourceOverlay != nil {
		var data []byte
		if d, hit := node.SourceOverlay[path]; hit {
			data, ok = d, true
		} else if d, hit := node.SourceOverlay[clean]; hit {
			data, ok = d, true
		} else if !filepath.IsAbs(clean) {
			if abs, err := filepath.Abs(clean); err == nil {
				if d, hit := node.SourceOverlay[abs]; hit {
					data, ok = d, true
				}
			}
		}
		if ok {
			if data == nil {
				return [32]byte{}, 0, true, true
			}
			return sha256.Sum256(data), int64(len(data)), false, true
		}
	}
	if idx != nil && len(idx.files) > 0 {
		key := clean
		data, hit := idx.cleanFiles[key]
		if !hit && !filepath.IsAbs(clean) {
			if abs, err := filepath.Abs(clean); err == nil {
				if d, ahit := idx.cleanFiles[abs]; ahit {
					key, data, hit = abs, d, true
				}
			}
		}
		if hit {
			if data == nil {
				return [32]byte{}, 0, true, true
			}
			return idx.fileDigest(key, data), int64(len(data)), false, true
		}
	}
	return [32]byte{}, 0, false, false
}

func (idx *overlayIndex) siblingNativeInDir(cleanDir string) []string {
	if idx == nil || len(idx.dirNative) == 0 {
		return nil
	}
	return idx.dirNative[cleanDir]
}
