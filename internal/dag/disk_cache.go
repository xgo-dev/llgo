package dag

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Default disk cache maintenance intervals (aligned with cmd/go/internal/cache).
const (
	DefaultMtimeInterval = 1 * time.Hour
	DefaultTrimInterval  = 24 * time.Hour
	DefaultTrimLimit     = 5 * 24 * time.Hour

	actionEntryVersion = "v1"
	cacheFilePerm      = 0o644

	// DiskCacheMarkerFile and DiskCacheMarkerPrefix identify an LLGo on-disk
	// cache directory so `llgo clean -cache` refuses to delete arbitrary trees.
	DiskCacheMarkerFile   = "README"
	DiskCacheMarkerPrefix = "LLGo NewGen content-addressed build cache."
)

// ErrCacheVerifyMismatch is returned by DiskCache.Put when Verify mode detects
// that rebuilding an action produced a different output digest or size than the
// previously cached entry (indicating non-determinism or a missing cache-key input).
var ErrCacheVerifyMismatch = errors.New("dag: cache verify mismatch")

// DiskCacheOptions configures a two-tier content-addressed on-disk artifact cache.
type DiskCacheOptions struct {
	// Verify mirrors GODEBUG=gocacheverify=1 / LLGODEBUG=cacheverify=1:
	// forces Get to miss and verifies on Put that recomputed (Digest, Size)
	// match any existing action entry.
	Verify bool

	// MtimeInterval throttles markUsed os.Chtimes updates to avoid inode write storms.
	// Defaults to DefaultMtimeInterval (1h).
	MtimeInterval time.Duration

	// TrimInterval is the minimum interval between Trim scans across processes.
	// Defaults to DefaultTrimInterval (24h).
	TrimInterval time.Duration

	// TrimLimit is the inactivity age threshold before Trim deletes entries
	// (actual cutoff is now - TrimLimit - MtimeInterval).
	// Defaults to DefaultTrimLimit (5 days).
	TrimLimit time.Duration

	// Now optionally overrides time.Now for deterministic tests.
	Now func() time.Time
}

// TrimStats summarizes the result of a DiskCache.Trim invocation.
type TrimStats struct {
	Skipped       bool
	RemovedFiles  int
	RemovedBytes  int64
	RetainedFiles int
}

// DiskCache implements a Go-style two-tier content-addressed on-disk cache
// sharded across 256 directories (`00`..`ff`), separating mutable action index
// files (`<ActionID>-a`) from immutable content-addressed payload blobs
// (`<OutputID>-d`). Payloads are always published atomically with 0644 mode
// before index entries, so concurrent builds never observe partial writes.
type DiskCache struct {
	dir           string
	verify        bool
	mtimeInterval time.Duration
	trimInterval  time.Duration
	trimLimit     time.Duration
	now           func() time.Time
	customNow     bool
	tmpCreated    atomic.Bool
	shardCreated  [256]atomic.Bool
}

// OpenDiskCache opens or initializes an on-disk artifact cache rooted at dir.
// New cache directories are created with mode 0700. Existing symlinks,
// non-directories, and (on Unix) directories not owned by the current effective
// UID or writable by group/other are rejected.
func OpenDiskCache(dir string, opts DiskCacheOptions) (*DiskCache, error) {
	if dir == "" {
		return nil, errors.New("dag: empty disk cache directory")
	}
	clean := filepath.Clean(dir)
	info, err := os.Lstat(clean)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("dag: stat cache dir %q: %w", clean, err)
		}
		if mkErr := os.MkdirAll(clean, 0o700); mkErr != nil {
			return nil, fmt.Errorf("dag: create cache dir %q: %w", clean, mkErr)
		}
		info, err = os.Lstat(clean)
		if err != nil {
			return nil, fmt.Errorf("dag: stat cache dir %q: %w", clean, err)
		}
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("dag: cache dir %q must not be a symlink", clean)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("dag: cache dir %q is not a directory", clean)
	}
	if err := verifyCacheDirSecurity(clean, info); err != nil {
		return nil, err
	}
	readmePath := filepath.Join(clean, DiskCacheMarkerFile)
	if _, err := os.Stat(readmePath); errors.Is(err, os.ErrNotExist) {
		_ = PublishFile(readmePath, []byte(DiskCacheMarkerPrefix+"\nSafe to delete with `llgo clean -cache`.\n"), cacheFilePerm)
	}

	mtimeInt := opts.MtimeInterval
	if mtimeInt <= 0 {
		mtimeInt = DefaultMtimeInterval
	}
	trimInt := opts.TrimInterval
	if trimInt <= 0 {
		trimInt = DefaultTrimInterval
	}
	trimLim := opts.TrimLimit
	if trimLim <= 0 {
		trimLim = DefaultTrimLimit
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &DiskCache{
		dir:           clean,
		verify:        opts.Verify,
		mtimeInterval: mtimeInt,
		trimInterval:  trimInt,
		trimLimit:     trimLim,
		now:           nowFn,
		customNow:     opts.Now != nil,
	}, nil
}

// Dir returns the cache root directory path.
func (c *DiskCache) Dir() string { return c.dir }

// IsDiskCacheDir reports whether dir contains an LLGo DiskCache marker file.
func IsDiskCacheDir(dir string) bool {
	markerPath := filepath.Join(dir, DiskCacheMarkerFile)
	info, err := os.Lstat(markerPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		return false
	}
	raw, err := os.ReadFile(markerPath)
	if err != nil {
		return false
	}
	return strings.HasPrefix(string(raw), DiskCacheMarkerPrefix)
}

// Has reports whether actionID already has a valid action+payload entry on disk.
// In Verify mode it returns false so callers still recompute and verify outputs.
func (c *DiskCache) Has(actionID [32]byte) bool {
	if c == nil || c.verify {
		return false
	}
	_, hit, err := c.getUnchecked(actionID)
	return err == nil && hit
}

func (c *DiskCache) actionPath(id [32]byte) string {
	return filepath.Join(c.dir, fmt.Sprintf("%02x", id[0]), hex.EncodeToString(id[:])+"-a")
}

func (c *DiskCache) dataPath(outputID [32]byte) string {
	return filepath.Join(c.dir, fmt.Sprintf("%02x", outputID[0]), hex.EncodeToString(outputID[:])+"-d")
}

func (c *DiskCache) lockPath(id [32]byte) string {
	return filepath.Join(c.dir, "locks", fmt.Sprintf("%02x", id[0]), hex.EncodeToString(id[:])+".lock")
}

type actionRecord struct {
	outputID [32]byte
	size     int64
}

func formatActionRecord(outputID [32]byte, size int64, nowNS int64) []byte {
	return fmt.Appendf(nil, "%s %x %20d %20d\n", actionEntryVersion, outputID, size, nowNS)
}

func parseActionRecord(raw []byte) (actionRecord, bool) {
	line := strings.TrimRight(string(raw), "\r\n")
	fields := strings.Fields(line)
	if len(fields) != 4 || fields[0] != actionEntryVersion || len(fields[1]) != 64 {
		return actionRecord{}, false
	}
	outBytes, err := hex.DecodeString(fields[1])
	if err != nil || len(outBytes) != 32 {
		return actionRecord{}, false
	}
	sz, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || sz < 0 {
		return actionRecord{}, false
	}
	if _, err := strconv.ParseInt(fields[3], 10, 64); err != nil {
		return actionRecord{}, false
	}
	var rec actionRecord
	copy(rec.outputID[:], outBytes)
	rec.size = sz
	return rec, true
}

func (c *DiskCache) readAction(actionID [32]byte) (actionRecord, bool) {
	aPath := c.actionPath(actionID)
	info, err := os.Lstat(aPath)
	if err != nil || !info.Mode().IsRegular() {
		return actionRecord{}, false
	}
	raw, err := os.ReadFile(aPath)
	if err != nil {
		return actionRecord{}, false
	}
	return parseActionRecord(raw)
}

func (c *DiskCache) markUsed(path string, info os.FileInfo) {
	now := c.now()
	if info == nil {
		var err error
		info, err = os.Lstat(path)
		if err != nil {
			return
		}
	}
	if now.Sub(info.ModTime()) >= c.mtimeInterval {
		_ = os.Chtimes(path, now, now)
	}
}

// Get looks up actionID and returns an immutable ArtifactRef pointing to the
// size-checked regular payload file on disk (rejecting symlinks and non-regular
// files, matching cmd/go/internal/cache; full content re-hashing is performed
// on Put when Verify mode is enabled).
// In Verify mode, Get always reports a miss so the caller rebuilds and Put can
// cross-check determinism against the prior cached output.
func (c *DiskCache) Get(actionID [32]byte) (ArtifactRef, bool, error) {
	if c == nil || c.verify {
		return ArtifactRef{}, false, nil
	}
	return c.getUnchecked(actionID)
}

func (c *DiskCache) getUnchecked(actionID [32]byte) (ArtifactRef, bool, error) {
	aPath := c.actionPath(actionID)
	aInfo, err := os.Lstat(aPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ArtifactRef{}, false, nil
		}
		return ArtifactRef{}, false, err
	}
	if !aInfo.Mode().IsRegular() {
		return ArtifactRef{}, false, nil
	}
	raw, err := os.ReadFile(aPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ArtifactRef{}, false, nil
		}
		return ArtifactRef{}, false, err
	}
	rec, ok := parseActionRecord(raw)
	if !ok {
		return ArtifactRef{}, false, nil
	}
	dPath := c.dataPath(rec.outputID)
	dInfo, err := os.Lstat(dPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ArtifactRef{}, false, nil
		}
		return ArtifactRef{}, false, err
	}
	if !dInfo.Mode().IsRegular() || dInfo.Size() != rec.size {
		return ArtifactRef{}, false, nil
	}
	c.markUsed(aPath, aInfo)
	c.markUsed(dPath, dInfo)
	return ArtifactRef{
		Path:   dPath,
		Digest: rec.outputID,
		Size:   rec.size,
	}, true, nil
}

// PutBytes stores data under actionID atomically and returns its ArtifactRef.
func (c *DiskCache) PutBytes(actionID [32]byte, data []byte) (ArtifactRef, error) {
	return c.Put(actionID, bytes.NewReader(data))
}

// Alias records dstActionID pointing to an already-published payload blob in c
// without re-reading, re-hashing, or rewriting the payload file. It verifies
// that the referenced `<OutputID>-d` regular file exists with matching size and
// enforces Verify-mode determinism checks before publishing `<dstActionID>-a`.
func (c *DiskCache) Alias(dstActionID [32]byte, ref ArtifactRef) (ArtifactRef, error) {
	if c == nil {
		return ArtifactRef{}, errors.New("dag: nil DiskCache")
	}
	if ref.Size < 0 {
		return ArtifactRef{}, fmt.Errorf("dag: invalid alias artifact size %d", ref.Size)
	}
	dPath := c.dataPath(ref.Digest)
	dInfo, err := os.Lstat(dPath)
	if err != nil {
		return ArtifactRef{}, fmt.Errorf("dag: stat alias payload %q: %w", dPath, err)
	}
	if !dInfo.Mode().IsRegular() || dInfo.Size() != ref.Size {
		return ArtifactRef{}, fmt.Errorf("dag: alias payload %q missing or size mismatch (got %d, want %d)",
			dPath, dInfo.Size(), ref.Size)
	}
	if c.verify {
		if prev, ok := c.readAction(dstActionID); ok {
			if prev.outputID != ref.Digest || prev.size != ref.Size {
				return ArtifactRef{}, fmt.Errorf("%w: action %x previously produced (%x, %d B), now aliased (%x, %d B)",
					ErrCacheVerifyMismatch, dstActionID[:8], prev.outputID[:8], prev.size, ref.Digest[:8], ref.Size)
			}
		}
	}
	now := c.now()
	if c.customNow {
		_ = os.Chtimes(dPath, now, now)
	} else {
		c.markUsed(dPath, dInfo)
	}
	aPath := c.actionPath(dstActionID)
	entry := formatActionRecord(ref.Digest, ref.Size, now.UnixNano())
	if err := PublishFile(aPath, entry, cacheFilePerm); err != nil {
		return ArtifactRef{}, fmt.Errorf("dag: publish alias action entry %q: %w", aPath, err)
	}
	if c.customNow {
		_ = os.Chtimes(aPath, now, now)
	}
	return ArtifactRef{
		Path:   dPath,
		Digest: ref.Digest,
		Size:   ref.Size,
	}, nil
}

// Put streams r into a content-addressed payload file (`<OutputID>-d`) via
// atomic temp-file + rename, then publishes `<ActionID>-a` atomically.
func (c *DiskCache) Put(actionID [32]byte, r io.Reader) (ArtifactRef, error) {
	return c.putStream(actionID, func(w io.Writer) error {
		_, err := io.Copy(w, r)
		return err
	})
}

type countWriter struct {
	w io.Writer
	n int64
}

func (cw *countWriter) Write(p []byte) (int, error) {
	n, err := cw.w.Write(p)
	cw.n += int64(n)
	return n, err
}

func (c *DiskCache) putStream(actionID [32]byte, writeFn func(w io.Writer) error) (ArtifactRef, error) {
	if c == nil {
		return ArtifactRef{}, errors.New("dag: nil DiskCache")
	}
	tmpDir := filepath.Join(c.dir, "tmp")
	if !c.tmpCreated.Load() {
		if err := os.MkdirAll(tmpDir, 0o700); err != nil {
			return ArtifactRef{}, fmt.Errorf("dag: create cache tmp dir: %w", err)
		}
		c.tmpCreated.Store(true)
	}
	tmp, err := os.CreateTemp(tmpDir, "put-*")
	if err != nil && errors.Is(err, os.ErrNotExist) {
		c.tmpCreated.Store(false)
		if mkErr := os.MkdirAll(tmpDir, 0o700); mkErr != nil {
			return ArtifactRef{}, fmt.Errorf("dag: create cache tmp dir: %w", mkErr)
		}
		c.tmpCreated.Store(true)
		tmp, err = os.CreateTemp(tmpDir, "put-*")
	}
	if err != nil {
		return ArtifactRef{}, fmt.Errorf("dag: create cache temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	h := sha256.New()
	cw := &countWriter{w: io.MultiWriter(tmp, h)}
	writeErr := writeFn(cw)
	chmodErr := tmp.Chmod(cacheFilePerm)
	closeErr := tmp.Close()
	if writeErr != nil {
		return ArtifactRef{}, writeErr
	}
	if chmodErr != nil {
		return ArtifactRef{}, fmt.Errorf("dag: chmod cache payload: %w", chmodErr)
	}
	if closeErr != nil {
		return ArtifactRef{}, fmt.Errorf("dag: close cache payload: %w", closeErr)
	}

	size := cw.n
	var outputID [32]byte
	copy(outputID[:], h.Sum(nil))

	if c.verify {
		if prev, ok := c.readAction(actionID); ok {
			if prev.outputID != outputID || prev.size != size {
				return ArtifactRef{}, fmt.Errorf("%w: action %x previously produced (%x, %d B), now produced (%x, %d B)",
					ErrCacheVerifyMismatch, actionID[:8], prev.outputID[:8], prev.size, outputID[:8], size)
			}
		}
	}

	// Step 1: Atomically publish immutable payload `<OutputID>-d`.
	dPath := c.dataPath(outputID)
	dShard := filepath.Dir(dPath)
	if !c.shardCreated[outputID[0]].Load() {
		if err := os.MkdirAll(dShard, 0o700); err != nil {
			return ArtifactRef{}, fmt.Errorf("dag: create data shard dir: %w", err)
		}
		c.shardCreated[outputID[0]].Store(true)
	}
	err = os.Rename(tmpPath, dPath)
	if err != nil && errors.Is(err, os.ErrNotExist) {
		c.shardCreated[outputID[0]].Store(false)
		if mkErr := os.MkdirAll(dShard, 0o700); mkErr != nil {
			return ArtifactRef{}, fmt.Errorf("dag: create data shard dir: %w", mkErr)
		}
		c.shardCreated[outputID[0]].Store(true)
		err = os.Rename(tmpPath, dPath)
	}
	if err != nil {
		if isTextFileBusy(err) {
			if info, serr := os.Lstat(dPath); serr == nil && info.Mode().IsRegular() && info.Size() == size {
				// Already-present identical executable payload; clean hit.
			} else {
				return ArtifactRef{}, fmt.Errorf("dag: publish payload %q: %w", dPath, err)
			}
		} else if info, serr := os.Lstat(dPath); serr == nil && info.Mode().IsRegular() && info.Size() == size {
			// Concurrent publisher already placed the immutable identical payload.
		} else {
			return ArtifactRef{}, fmt.Errorf("dag: publish payload %q: %w", dPath, err)
		}
	} else {
		cleanupTmp = false
	}
	now := c.now()
	if c.customNow {
		_ = os.Chtimes(dPath, now, now)
	}

	// Step 2: Atomically publish mutable action index `<ActionID>-a`.
	aPath := c.actionPath(actionID)
	entry := formatActionRecord(outputID, size, now.UnixNano())
	if err := PublishFile(aPath, entry, cacheFilePerm); err != nil {
		return ArtifactRef{}, fmt.Errorf("dag: publish action entry %q: %w", aPath, err)
	}
	if c.customNow {
		_ = os.Chtimes(aPath, now, now)
	}

	return ArtifactRef{
		Path:   dPath,
		Digest: outputID,
		Size:   size,
	}, nil
}

// GetOrBuildShared coordinates heavy shared artifacts (such as precompiled
// runtime archives, shared stdlib objects, or downloaded SDKs) across
// concurrent processes using a per-key OS file lock:
//
//	fast Get -> lock(key) -> re-check Get -> build(workDir, out) streaming to disk -> atomic publish -> unlock
//
// Because build streams directly into out (hashed on the fly into the staged
// cache payload file), large archives never materialize as a full in-memory
// byte slice. Returns (ref, hit, err).
func (c *DiskCache) GetOrBuildShared(actionID [32]byte, build func(workDir string, out io.Writer) error) (ArtifactRef, bool, error) {
	if c == nil {
		return ArtifactRef{}, false, errors.New("dag: nil DiskCache")
	}
	if ref, ok, err := c.Get(actionID); err != nil || ok {
		return ref, ok, err
	}

	unlock, err := lockFile(c.lockPath(actionID))
	if err != nil {
		return ArtifactRef{}, false, fmt.Errorf("dag: lock shared key %x: %w", actionID[:8], err)
	}
	defer func() { _ = unlock() }()

	// Re-check after acquiring the cross-process lock in case a peer just finished.
	if ref, ok, err := c.Get(actionID); err != nil || ok {
		return ref, ok, err
	}

	workRoot := filepath.Join(c.dir, "work")
	if err := os.MkdirAll(workRoot, 0o700); err != nil {
		return ArtifactRef{}, false, fmt.Errorf("dag: create shared work root: %w", err)
	}
	workDir, err := os.MkdirTemp(workRoot, "build-*")
	if err != nil {
		return ArtifactRef{}, false, fmt.Errorf("dag: create private work dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	ref, err := c.putStream(actionID, func(out io.Writer) error {
		return build(workDir, out)
	})
	if err != nil {
		return ArtifactRef{}, false, err
	}
	return ref, false, nil
}

// Trim expires stale cache entries safely in the presence of concurrent builds.
// Following cmd/go/internal/cache:
//  1. Coordinates via `trim.lock` and checks `trim.txt` against TrimInterval
//     (treating timestamps more than MtimeInterval in the future as corrupt so
//     clock skew cannot disable trimming indefinitely).
//  2. Publishes the updated `trim.txt` timestamp BEFORE scanning shards so
//     sibling processes skip redundant directory walks.
//  3. Deletes only entries older than `now - TrimLimit - MtimeInterval`,
//     including stale `.llgo-pub-*` files, `tmp/put-*` files, and crashed
//     `work/build-*` directories, preserving all actively used files.
func (c *DiskCache) Trim() (TrimStats, error) {
	if c == nil {
		return TrimStats{Skipped: true}, nil
	}
	now := c.now()
	trimFile := filepath.Join(c.dir, "trim.txt")
	trimLock := filepath.Join(c.dir, "locks", "trim.lock")

	unlock, err := lockFile(trimLock)
	if err != nil {
		return TrimStats{}, fmt.Errorf("dag: lock trim state: %w", err)
	}
	shouldTrim := true
	if raw, rerr := os.ReadFile(trimFile); rerr == nil {
		if sec, perr := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64); perr == nil {
			d := now.Sub(time.Unix(sec, 0))
			if d < c.trimInterval && d > -c.mtimeInterval {
				shouldTrim = false
			}
		}
	}
	if shouldTrim {
		ts := fmt.Appendf(nil, "%d\n", now.Unix())
		if werr := PublishFile(trimFile, ts, cacheFilePerm); werr != nil {
			_ = unlock()
			return TrimStats{}, fmt.Errorf("dag: update trim.txt: %w", werr)
		}
	}
	if uerr := unlock(); uerr != nil {
		return TrimStats{}, uerr
	}
	if !shouldTrim {
		return TrimStats{Skipped: true}, nil
	}

	cutoff := now.Add(-(c.trimLimit + c.mtimeInterval))
	var stats TrimStats
	for i := range 256 {
		shardDir := filepath.Join(c.dir, fmt.Sprintf("%02x", i))
		entries, err := os.ReadDir(shardDir)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			if ent.IsDir() {
				continue
			}
			info, err := ent.Info()
			if err != nil {
				continue
			}
			name := ent.Name()
			isCacheEntry := strings.HasSuffix(name, "-a") || strings.HasSuffix(name, "-d")
			isPublishTmp := strings.HasPrefix(name, ".llgo-pub-")
			if !isCacheEntry && !isPublishTmp {
				continue
			}
			if info.ModTime().Before(cutoff) {
				if os.Remove(filepath.Join(shardDir, name)) == nil {
					stats.RemovedFiles++
					stats.RemovedBytes += info.Size()
				}
			} else if isCacheEntry {
				stats.RetainedFiles++
			}
		}
	}

	// Clean up orphaned `.llgo-pub-*` files in the cache root, stale `tmp/put-*`
	// staging files, and crashed `work/build-*` directories using the same
	// conservative cutoff so slow active builds are never unlinked.
	if entries, err := os.ReadDir(c.dir); err == nil {
		for _, ent := range entries {
			if ent.IsDir() || !strings.HasPrefix(ent.Name(), ".llgo-pub-") {
				continue
			}
			if info, err := ent.Info(); err == nil && info.ModTime().Before(cutoff) {
				if os.Remove(filepath.Join(c.dir, ent.Name())) == nil {
					stats.RemovedFiles++
					stats.RemovedBytes += info.Size()
				}
			}
		}
	}
	if entries, err := os.ReadDir(filepath.Join(c.dir, "tmp")); err == nil {
		for _, ent := range entries {
			if ent.IsDir() || !strings.HasPrefix(ent.Name(), "put-") {
				continue
			}
			if info, err := ent.Info(); err == nil && info.ModTime().Before(cutoff) {
				if os.Remove(filepath.Join(c.dir, "tmp", ent.Name())) == nil {
					stats.RemovedFiles++
					stats.RemovedBytes += info.Size()
				}
			}
		}
	}
	if entries, err := os.ReadDir(filepath.Join(c.dir, "work")); err == nil {
		for _, ent := range entries {
			if !ent.IsDir() || !strings.HasPrefix(ent.Name(), "build-") {
				continue
			}
			if info, err := ent.Info(); err == nil && info.ModTime().Before(cutoff) {
				if os.RemoveAll(filepath.Join(c.dir, "work", ent.Name())) == nil {
					stats.RemovedFiles++
				}
			}
		}
	}
	return stats, nil
}

func publishReader(dstPath string, r io.Reader, perm os.FileMode) error {
	dir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".llgo-pub-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := io.Copy(tmp, r); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// PublishFile writes data to a sibling temporary file in dstPath's directory
// and commits it via atomic os.Rename so concurrent readers never see partial
// files or hit ETXTBSY when executing a previously published binary.
func PublishFile(dstPath string, data []byte, perm os.FileMode) error {
	return publishReader(dstPath, bytes.NewReader(data), perm)
}

// PublishFromFile streams srcPath into a sibling temporary file in dstPath's
// directory and commits it via atomic os.Rename.
func PublishFromFile(dstPath, srcPath string, perm os.FileMode) error {
	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()
	return publishReader(dstPath, in, perm)
}
