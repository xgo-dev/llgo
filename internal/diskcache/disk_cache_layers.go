package diskcache

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
)

// CacheStats captures cumulative hit, upload, and error counters for a DiskCache.
type CacheStats struct {
	LocalHits    int64
	SysrootHits  int64
	RemoteHits   int64
	RemotePuts   int64
	RemoteErrors int64
}

type cacheStatsCounters struct {
	localHits    atomic.Int64
	sysrootHits  atomic.Int64
	remoteHits   atomic.Int64
	remotePuts   atomic.Int64
	remoteErrors atomic.Int64
}

// Stats returns a snapshot of the cache hit and remote activity counters.
func (c *DiskCache) Stats() CacheStats {
	if c == nil {
		return CacheStats{}
	}
	return CacheStats{
		LocalHits:    c.stats.localHits.Load(),
		SysrootHits:  c.stats.sysrootHits.Load(),
		RemoteHits:   c.stats.remoteHits.Load(),
		RemotePuts:   c.stats.remotePuts.Load(),
		RemoteErrors: c.stats.remoteErrors.Load(),
	}
}

// ReadOnlyLayers returns a copy of the configured read-only layer directories.
func (c *DiskCache) ReadOnlyLayers() []string {
	if c == nil || len(c.readOnlyLayers) == 0 {
		return nil
	}
	return slices.Clone(c.readOnlyLayers)
}

// Remote returns the configured remote CAS backend, or nil if unconfigured.
func (c *DiskCache) Remote() RemoteBackend {
	if c == nil {
		return nil
	}
	return c.remote
}

// RemoteReadOnly reports whether remote writes are disabled on this cache.
func (c *DiskCache) RemoteReadOnly() bool {
	return c != nil && c.remoteReadOnly
}

func actionPathIn(dir string, id [32]byte) string {
	return filepath.Join(dir, fmt.Sprintf("%02x", id[0]), hex.EncodeToString(id[:])+"-a")
}

func dataPathIn(dir string, outputID [32]byte) string {
	return filepath.Join(dir, fmt.Sprintf("%02x", outputID[0]), hex.EncodeToString(outputID[:])+"-d")
}

func normalizeReadOnlyLayers(localDir string, layers []string) []string {
	if len(layers) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(layers)+1)
	if localDir != "" {
		seen[filepath.Clean(localDir)] = struct{}{}
	}
	out := make([]string, 0, len(layers))
	for _, raw := range layers {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		clean := filepath.Clean(trimmed)
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// DetectSysrootCacheDir locates a sibling precompiled sysroot cache at
// `<exe-dir>/../share/llgo/sysroot-cache` if it exists and carries a valid
// DiskCache marker file. If exePath is empty, os.Executable() is used.
func DetectSysrootCacheDir(exePath string) string {
	if strings.TrimSpace(exePath) == "" {
		exe, err := os.Executable()
		if err != nil || strings.TrimSpace(exe) == "" {
			return ""
		}
		exePath = exe
	}
	candidates := []string{exePath}
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil && resolved != "" && resolved != exePath {
		candidates = append(candidates, resolved)
	}
	for _, p := range candidates {
		exeDir := filepath.Dir(p)
		cand := filepath.Clean(filepath.Join(exeDir, "..", "share", "llgo", "sysroot-cache"))
		if IsDiskCacheDir(cand) {
			return cand
		}
	}
	return ""
}

// ResolveReadOnlyLayers builds the ordered list of read-only sysroot cache
// directories from LLGO_SYSROOT_CACHE (path-list separated) plus an optional
// auto-detected sibling sysroot cache next to exePath. Setting envVal to "off"
// or "none" disables read-only layers including auto-detection.
func ResolveReadOnlyLayers(envVal, exePath string) []string {
	trimmed := strings.TrimSpace(envVal)
	if strings.EqualFold(trimmed, "off") || strings.EqualFold(trimmed, "none") {
		return nil
	}
	var raw []string
	if trimmed != "" {
		raw = append(raw, filepath.SplitList(trimmed)...)
	}
	if auto := DetectSysrootCacheDir(exePath); auto != "" {
		raw = append(raw, auto)
	}
	return normalizeReadOnlyLayers("", raw)
}

func readActionInDir(dir string, actionID [32]byte) (actionRecord, bool) {
	aPath := actionPathIn(dir, actionID)
	info, err := lstatResilient(aPath)
	if err != nil || !info.Mode().IsRegular() {
		return actionRecord{}, false
	}
	raw, err := readFileResilient(aPath)
	if err != nil {
		return actionRecord{}, false
	}
	return parseActionRecord(raw)
}

type verifiedBlobKey struct {
	dir    string
	digest [32]byte
}

type verifiedBlobMeta struct {
	size      int64
	modTimeNS int64
}

func verifyDataFileHash(path string, wantDigest [32]byte, wantSize int64) (os.FileInfo, bool) {
	info, err := lstatResilient(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	if wantSize >= 0 && info.Size() != wantSize {
		return nil, false
	}
	sum, err := hashFileResilient(path)
	if err != nil || sum != wantDigest {
		return nil, false
	}
	return info, true
}

func (c *DiskCache) verifyLayerBlob(layer string, outputID [32]byte, wantSize int64) (string, os.FileInfo, bool) {
	dPath := dataPathIn(layer, outputID)
	info, err := lstatResilient(dPath)
	if err != nil || !info.Mode().IsRegular() {
		return "", nil, false
	}
	if wantSize >= 0 && info.Size() != wantSize {
		return "", nil, false
	}
	key := verifiedBlobKey{dir: layer, digest: outputID}
	modNS := info.ModTime().UnixNano()
	if cached, ok := c.verifiedBlobs.Load(key); ok {
		if meta, ok := cached.(verifiedBlobMeta); ok && meta.size == info.Size() && meta.modTimeNS == modNS {
			return dPath, info, true
		}
	}
	sum, err := hashFileResilient(dPath)
	if err != nil || sum != outputID {
		return "", nil, false
	}
	c.verifiedBlobs.Store(key, verifiedBlobMeta{size: info.Size(), modTimeNS: modNS})
	return dPath, info, true
}

func (c *DiskCache) lookupReadOnlyLayers(actionID [32]byte) (ArtifactRef, bool) {
	for _, layer := range c.readOnlyLayers {
		rec, ok := readActionInDir(layer, actionID)
		if !ok {
			continue
		}
		dPath, _, ok := c.verifyLayerBlob(layer, rec.outputID, rec.size)
		if !ok {
			continue
		}
		return ArtifactRef{
			Path:   dPath,
			Digest: rec.outputID,
			Size:   rec.size,
		}, true
	}
	return ArtifactRef{}, false
}

func (c *DiskCache) getFromReadOnlyLayers(actionID [32]byte) (ArtifactRef, bool) {
	ref, ok := c.lookupReadOnlyLayers(actionID)
	if !ok {
		return ArtifactRef{}, false
	}
	c.stats.sysrootHits.Add(1)
	return ref, true
}

func (c *DiskCache) hasInReadOnlyLayers(actionID [32]byte) bool {
	_, ok := c.lookupReadOnlyLayers(actionID)
	return ok
}

func (c *DiskCache) findVerifiedBlobInLayers(outputID [32]byte, wantSize int64) (string, int64, bool) {
	for _, layer := range c.readOnlyLayers {
		dPath, info, ok := c.verifyLayerBlob(layer, outputID, wantSize)
		if ok {
			return dPath, info.Size(), true
		}
	}
	return "", 0, false
}

func (c *DiskCache) getBytesFromReadOnlyLayers(actionID [32]byte) ([]byte, bool) {
	for _, layer := range c.readOnlyLayers {
		rec, ok := readActionInDir(layer, actionID)
		if !ok {
			continue
		}
		dPath := dataPathIn(layer, rec.outputID)
		info, err := lstatResilient(dPath)
		if err != nil || !info.Mode().IsRegular() || info.Size() != rec.size {
			continue
		}
		data, err := readFileResilient(dPath)
		if err != nil || int64(len(data)) != rec.size {
			continue
		}
		key := verifiedBlobKey{dir: layer, digest: rec.outputID}
		modNS := info.ModTime().UnixNano()
		verified := false
		if cached, ok := c.verifiedBlobs.Load(key); ok {
			if meta, ok := cached.(verifiedBlobMeta); ok && meta.size == info.Size() && meta.modTimeNS == modNS {
				verified = true
			}
		}
		if !verified {
			if sha256.Sum256(data) != rec.outputID {
				continue
			}
			c.verifiedBlobs.Store(key, verifiedBlobMeta{size: info.Size(), modTimeNS: modNS})
		}
		c.stats.sysrootHits.Add(1)
		return data, true
	}
	return nil, false
}

// GetBytes returns the raw payload bytes cached under actionID.
// On a local cache miss (unless Verify or BypassReads is set), it consults
// configured read-only layers and the remote CAS backend in order.
func (c *DiskCache) GetBytes(actionID [32]byte) ([]byte, bool, error) {
	if c == nil || c.verify || c.bypassReads {
		return nil, false, nil
	}
	ref, hit, err := c.getLocal(actionID, true)
	if err != nil {
		return nil, false, err
	}
	if hit {
		data, rerr := readFileResilient(ref.Path)
		if rerr != nil {
			if errors.Is(rerr, os.ErrNotExist) || isTransientAccessErr(rerr) {
				return nil, false, nil
			}
			return nil, false, rerr
		}
		return data, true, nil
	}
	if len(c.readOnlyLayers) == 0 && c.remote == nil {
		return nil, false, nil
	}
	if len(c.readOnlyLayers) > 0 {
		if data, ok := c.getBytesFromReadOnlyLayers(actionID); ok {
			return data, true, nil
		}
	}
	if c.remote != nil {
		if rref, ok := c.getFromRemote(actionID); ok {
			data, rerr := readFileResilient(rref.Path)
			if rerr == nil {
				return data, true, nil
			}
		}
	}
	return nil, false, nil
}

// OutputFile locates the verified content-addressed payload file for outputID.
// On a local miss (unless Verify or BypassReads is set), it consults
// configured read-only layers (verifying SHA-256 without mutating them) and
// the remote CAS backend.
func (c *DiskCache) OutputFile(outputID [32]byte) (string, bool, error) {
	if c == nil || c.verify || c.bypassReads {
		return "", false, nil
	}
	dPath := c.dataPath(outputID)
	dInfo, err := lstatResilient(dPath)
	if err == nil && dInfo.Mode().IsRegular() {
		c.markUsed(dPath, dInfo)
		c.stats.localHits.Add(1)
		return dPath, true, nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) && !isTransientAccessErr(err) {
		return "", false, err
	}
	if len(c.readOnlyLayers) == 0 && c.remote == nil {
		return "", false, nil
	}
	if len(c.readOnlyLayers) > 0 {
		if lp, _, ok := c.findVerifiedBlobInLayers(outputID, -1); ok {
			c.stats.sysrootHits.Add(1)
			return lp, true, nil
		}
	}
	if c.remote != nil {
		if rp, ok := c.outputFileFromRemote(outputID); ok {
			return rp, true, nil
		}
	}
	return "", false, nil
}

// publishVerifiedBlob streams r into a temp file under c.dir/tmp, verifies that
// its SHA-256 matches outputID (and exact byte length matches expectedSize when
// expectedSize >= 0), and atomically publishes it at `<OutputID>-d`.
func (c *DiskCache) publishVerifiedBlob(outputID [32]byte, r io.Reader, expectedSize int64) (string, int64, error) {
	tmpDir := filepath.Join(c.dir, "tmp")
	if !c.tmpCreated.Load() {
		if err := os.MkdirAll(tmpDir, 0o700); err != nil {
			return "", 0, fmt.Errorf("diskcache: create cache tmp dir: %w", err)
		}
		c.tmpCreated.Store(true)
	}
	tmp, err := os.CreateTemp(tmpDir, "put-*")
	if err != nil && errors.Is(err, os.ErrNotExist) {
		c.tmpCreated.Store(false)
		if mkErr := os.MkdirAll(tmpDir, 0o700); mkErr != nil {
			return "", 0, fmt.Errorf("diskcache: create cache tmp dir: %w", mkErr)
		}
		c.tmpCreated.Store(true)
		tmp, err = os.CreateTemp(tmpDir, "put-*")
	}
	if err != nil {
		return "", 0, fmt.Errorf("diskcache: create cache temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	src := r
	if expectedSize >= 0 {
		src = io.LimitReader(r, expectedSize+1)
	}
	h := sha256.New()
	cw := &countWriter{w: io.MultiWriter(tmp, h)}
	_, copyErr := io.Copy(cw, src)
	chmodErr := tmp.Chmod(cacheFilePerm)
	closeErr := tmp.Close()
	if copyErr != nil {
		return "", 0, copyErr
	}
	if chmodErr != nil {
		return "", 0, fmt.Errorf("diskcache: chmod cache payload: %w", chmodErr)
	}
	if closeErr != nil {
		return "", 0, fmt.Errorf("diskcache: close cache payload: %w", closeErr)
	}
	if expectedSize >= 0 && cw.n != expectedSize {
		return "", 0, fmt.Errorf("diskcache: blob size mismatch (got %d, want %d)", cw.n, expectedSize)
	}
	var gotDigest [32]byte
	h.Sum(gotDigest[:0])
	if gotDigest != outputID {
		return "", 0, fmt.Errorf("diskcache: blob sha256 mismatch (got %x, want %x)", gotDigest[:8], outputID[:8])
	}

	dPath := c.dataPath(outputID)
	dShard := filepath.Dir(dPath)
	now := c.now()
	if existingInfo, serr := lstatResilient(dPath); serr == nil && existingInfo.Mode().IsRegular() && existingInfo.Size() == cw.n {
		if c.customNow {
			_ = touchFileTime(dPath, now)
		} else {
			c.markUsed(dPath, existingInfo)
		}
		return dPath, cw.n, nil
	}
	if !c.shardCreated[outputID[0]].Load() {
		if err := os.MkdirAll(dShard, 0o700); err != nil {
			return "", 0, fmt.Errorf("diskcache: create data shard dir: %w", err)
		}
		c.shardCreated[outputID[0]].Store(true)
	}
	err = renameIfAbsent(tmpPath, dPath)
	if err != nil && errors.Is(err, os.ErrNotExist) {
		c.shardCreated[outputID[0]].Store(false)
		if mkErr := os.MkdirAll(dShard, 0o700); mkErr != nil {
			return "", 0, fmt.Errorf("diskcache: create data shard dir: %w", mkErr)
		}
		c.shardCreated[outputID[0]].Store(true)
		err = renameIfAbsent(tmpPath, dPath)
	}
	if err != nil {
		if info, lerr := lstatResilient(dPath); lerr == nil && info.Mode().IsRegular() && info.Size() == cw.n {
			// Concurrent publisher placed the identical content-addressed blob.
		} else if repErr := renameAtomic(tmpPath, dPath); repErr != nil {
			if info, lerr := lstatResilient(dPath); lerr != nil || !info.Mode().IsRegular() || info.Size() != cw.n {
				return "", 0, fmt.Errorf("diskcache: publish payload %q: %w", dPath, repErr)
			}
		} else {
			cleanupTmp = false
		}
	} else {
		cleanupTmp = false
	}
	if c.customNow {
		_ = touchFileTime(dPath, now)
	}
	return dPath, cw.n, nil
}

func (c *DiskCache) promoteBlobFile(srcPath string, outputID [32]byte, expectedSize int64) (string, error) {
	info, err := lstatResilient(srcPath)
	if err != nil || !info.Mode().IsRegular() || (expectedSize >= 0 && info.Size() != expectedSize) {
		return "", fmt.Errorf("diskcache: source blob %q unavailable or size mismatch", srcPath)
	}
	f, err := os.Open(srcPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	dPath, _, err := c.publishVerifiedBlob(outputID, f, expectedSize)
	return dPath, err
}

func (c *DiskCache) promoteBlobFromLayers(outputID [32]byte, wantSize int64) (string, bool) {
	for _, layer := range c.readOnlyLayers {
		dPath := dataPathIn(layer, outputID)
		info, err := lstatResilient(dPath)
		if err != nil || !info.Mode().IsRegular() || (wantSize >= 0 && info.Size() != wantSize) {
			continue
		}
		promoted, err := c.promoteBlobFile(dPath, outputID, wantSize)
		if err != nil {
			continue
		}
		c.verifiedBlobs.Store(verifiedBlobKey{dir: layer, digest: outputID}, verifiedBlobMeta{
			size:      info.Size(),
			modTimeNS: info.ModTime().UnixNano(),
		})
		return promoted, true
	}
	return "", false
}

func (c *DiskCache) promoteBlobForAlias(ref ArtifactRef) (string, error) {
	if ref.Path != "" {
		if dPath, err := c.promoteBlobFile(ref.Path, ref.Digest, ref.Size); err == nil {
			return dPath, nil
		}
	}
	if len(c.readOnlyLayers) > 0 {
		if promoted, ok := c.promoteBlobFromLayers(ref.Digest, ref.Size); ok {
			return promoted, nil
		}
	}
	return "", os.ErrNotExist
}

// ExportSysrootOptions configures exporting a portable read-only sysroot cache.
type ExportSysrootOptions struct {
	// Filter optionally selects which verified cache entries to export.
	// Returning false skips the entry. When nil, all valid entries are exported.
	Filter func(actionID, outputID [32]byte, size int64) bool

	// ReadOnly sets exported files to 0444 and directories to 0555 on Unix.
	ReadOnly bool
}

// ExportSysrootStats summarizes an ExportSysroot operation.
type ExportSysrootStats struct {
	ActionsExported int   `json:"actions_exported"`
	BlobsExported   int   `json:"blobs_exported"`
	BytesExported   int64 `json:"bytes_exported"`
	SkippedCorrupt  int   `json:"skipped_corrupt"`
}

// ExportSysroot writes a clean, verified, portable read-only DiskCache copy of
// c to dstDir containing only the marker file and verified sharded action/blob
// pairs (omitting locks, tmp, work, trim.txt, and statindex.bin).
func (c *DiskCache) ExportSysroot(dstDir string, opts ExportSysrootOptions) (ExportSysrootStats, error) {
	if c == nil {
		return ExportSysrootStats{}, errors.New("diskcache: nil DiskCache")
	}
	return ExportSysrootDir(c.dir, dstDir, opts)
}

// ExportSysrootDir exports verified entries from an existing DiskCache root
// srcDir into a portable read-only sysroot cache directory dstDir.
func ExportSysrootDir(srcDir, dstDir string, opts ExportSysrootOptions) (ExportSysrootStats, error) {
	if strings.TrimSpace(srcDir) == "" {
		return ExportSysrootStats{}, errors.New("diskcache: empty source cache directory")
	}
	if strings.TrimSpace(dstDir) == "" {
		return ExportSysrootStats{}, errors.New("diskcache: empty destination sysroot directory")
	}
	srcClean := filepath.Clean(srcDir)
	dstClean := filepath.Clean(dstDir)
	if srcClean == dstClean {
		return ExportSysrootStats{}, errors.New("diskcache: destination sysroot directory must differ from source cache")
	}
	if info, err := os.Lstat(dstClean); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return ExportSysrootStats{}, fmt.Errorf("diskcache: destination sysroot %q must not be a symlink", dstClean)
		}
		if !info.IsDir() {
			return ExportSysrootStats{}, fmt.Errorf("diskcache: destination sysroot %q is not a directory", dstClean)
		}
		if err := prepareExportDstDir(dstClean); err != nil {
			return ExportSysrootStats{}, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return ExportSysrootStats{}, fmt.Errorf("diskcache: stat destination sysroot %q: %w", dstClean, err)
	}
	if err := os.MkdirAll(dstClean, 0o755); err != nil {
		return ExportSysrootStats{}, fmt.Errorf("diskcache: create destination sysroot %q: %w", dstClean, err)
	}
	readmePath := filepath.Join(dstClean, DiskCacheMarkerFile)
	marker := DiskCacheMarkerPrefix + "\nRead-only precompiled sysroot cache.\n"
	if err := PublishFile(readmePath, []byte(marker), cacheFilePerm); err != nil {
		return ExportSysrootStats{}, fmt.Errorf("diskcache: write sysroot marker: %w", err)
	}

	var stats ExportSysrootStats
	copiedBlobs := make(map[[32]byte]bool)
	for i := range 256 {
		shard := fmt.Sprintf("%02x", i)
		shardDir := filepath.Join(srcClean, shard)
		entries, err := os.ReadDir(shardDir)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			if ent.IsDir() {
				continue
			}
			name := ent.Name()
			if !strings.HasSuffix(name, "-a") || len(name) != 66 {
				continue
			}
			idBytes, err := hex.DecodeString(name[:64])
			if err != nil || len(idBytes) != 32 {
				stats.SkippedCorrupt++
				continue
			}
			var actionID [32]byte
			copy(actionID[:], idBytes)
			raw, err := readFileResilient(filepath.Join(shardDir, name))
			if err != nil {
				stats.SkippedCorrupt++
				continue
			}
			rec, ok := parseActionRecord(raw)
			if !ok {
				stats.SkippedCorrupt++
				continue
			}
			if opts.Filter != nil && !opts.Filter(actionID, rec.outputID, rec.size) {
				continue
			}
			if !copiedBlobs[rec.outputID] {
				srcBlob := dataPathIn(srcClean, rec.outputID)
				if _, ok := verifyDataFileHash(srcBlob, rec.outputID, rec.size); !ok {
					stats.SkippedCorrupt++
					continue
				}
				dstBlob := dataPathIn(dstClean, rec.outputID)
				if err := PublishFromFile(dstBlob, srcBlob, cacheFilePerm); err != nil {
					return stats, fmt.Errorf("diskcache: export blob %x: %w", rec.outputID[:8], err)
				}
				copiedBlobs[rec.outputID] = true
				stats.BlobsExported++
				stats.BytesExported += rec.size
			}
			dstAction := actionPathIn(dstClean, actionID)
			if err := PublishFile(dstAction, raw, cacheFilePerm); err != nil {
				return stats, fmt.Errorf("diskcache: export action %x: %w", actionID[:8], err)
			}
			stats.ActionsExported++
		}
	}

	if opts.ReadOnly && runtime.GOOS != "windows" {
		if err := setTreeReadOnly(dstClean); err != nil {
			return stats, fmt.Errorf("diskcache: mark sysroot read-only: %w", err)
		}
	}
	return stats, nil
}

func prepareExportDstDir(dstClean string) error {
	entries, err := os.ReadDir(dstClean)
	if err != nil {
		return fmt.Errorf("diskcache: read destination sysroot %q: %w", dstClean, err)
	}
	if len(entries) == 0 {
		return nil
	}
	if !IsDiskCacheDir(dstClean) {
		return fmt.Errorf("diskcache: destination sysroot %q is non-empty and not an LLGo cache directory", dstClean)
	}
	for _, ent := range entries {
		if err := os.RemoveAll(filepath.Join(dstClean, ent.Name())); err != nil {
			return fmt.Errorf("diskcache: clean existing sysroot entry %q: %w", ent.Name(), err)
		}
	}
	return nil
}

func setTreeReadOnly(root string) error {
	var dirs []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, p)
			return nil
		}
		return os.Chmod(p, 0o444)
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Chmod(dirs[i], 0o555); err != nil {
			return err
		}
	}
	return nil
}

// CacheDirStats summarizes the on-disk contents of a DiskCache directory.
type CacheDirStats struct {
	Dir         string `json:"dir"`
	Exists      bool   `json:"exists"`
	ValidMarker bool   `json:"valid_marker"`
	ActionCount int    `json:"action_count"`
	BlobCount   int    `json:"blob_count"`
	ActionBytes int64  `json:"action_bytes"`
	BlobBytes   int64  `json:"blob_bytes"`
	TotalBytes  int64  `json:"total_bytes"`
}

// InspectCacheDir scans dir (read-only, without mutating it) and reports entry
// and byte counts across all 256 cache shards.
func InspectCacheDir(dir string) (CacheDirStats, error) {
	clean := filepath.Clean(strings.TrimSpace(dir))
	out := CacheDirStats{Dir: clean}
	if clean == "" || clean == "." {
		return out, nil
	}
	info, err := os.Stat(clean)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, nil
		}
		return out, err
	}
	if !info.IsDir() {
		return out, fmt.Errorf("diskcache: %q is not a directory", clean)
	}
	out.Exists = true
	out.ValidMarker = IsDiskCacheDir(clean)
	for i := range 256 {
		shardDir := filepath.Join(clean, fmt.Sprintf("%02x", i))
		entries, err := os.ReadDir(shardDir)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			if ent.IsDir() {
				continue
			}
			fi, err := ent.Info()
			if err != nil || !fi.Mode().IsRegular() {
				continue
			}
			name := ent.Name()
			switch {
			case strings.HasSuffix(name, "-a"):
				out.ActionCount++
				out.ActionBytes += fi.Size()
			case strings.HasSuffix(name, "-d"):
				out.BlobCount++
				out.BlobBytes += fi.Size()
			}
		}
	}
	out.TotalBytes = out.ActionBytes + out.BlobBytes
	return out, nil
}
