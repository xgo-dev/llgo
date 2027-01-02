package target

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

//go:generate go run gen_embedded_targets.go

//go:embed embedded_targets.bin.gz
var embeddedTargetsArchive []byte

const (
	embeddedArchiveMagic = "LLGOTAR1"
	embeddedReadyMarker  = ".ready"
)

type embeddedManifestEntry struct {
	rel  string
	size int64
}

type embeddedCacheCandidate struct {
	dir     string
	private bool
}

var (
	embeddedMetaOnce     sync.Once
	embeddedDigestVal    string
	embeddedManifestList []embeddedManifestEntry
	embeddedMetaErr      error

	embeddedProcLocksMu sync.Mutex
	embeddedProcLocks   = make(map[string]*sync.Mutex)

	// embeddedTargetsFallback lets tests disable or override embedded fallback.
	embeddedTargetsFallback = materializeEmbeddedTargetsInCache
)

func acquireEmbeddedProcLock(cleanPath string) func() {
	embeddedProcLocksMu.Lock()
	mu, ok := embeddedProcLocks[cleanPath]
	if !ok {
		mu = &sync.Mutex{}
		embeddedProcLocks[cleanPath] = mu
	}
	embeddedProcLocksMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func cleanArchiveRelPath(name string) (string, error) {
	clean := path.Clean(strings.TrimSpace(name))
	if clean == "" || clean == "." || strings.HasPrefix(clean, "/") || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("target: invalid embedded archive path %q", name)
	}
	return clean, nil
}

func walkEmbeddedArchive(fn func(rel string, data []byte) error) error {
	if len(embeddedTargetsArchive) == 0 {
		return errors.New("target: embedded targets archive is empty")
	}
	gz, err := gzip.NewReader(bytes.NewReader(embeddedTargetsArchive))
	if err != nil {
		return fmt.Errorf("target: open embedded targets gzip: %w", err)
	}
	defer gz.Close()

	var magic [len(embeddedArchiveMagic)]byte
	if _, err := io.ReadFull(gz, magic[:]); err != nil {
		return fmt.Errorf("target: read embedded archive magic: %w", err)
	}
	if string(magic[:]) != embeddedArchiveMagic {
		return fmt.Errorf("target: unexpected embedded archive magic %q", string(magic[:]))
	}
	var hdr [4]byte
	if _, err := io.ReadFull(gz, hdr[:]); err != nil {
		return fmt.Errorf("target: read embedded archive count: %w", err)
	}
	count := binary.BigEndian.Uint32(hdr[:])
	if count == 0 {
		return errors.New("target: embedded targets archive contains no files")
	}

	for i := uint32(0); i < count; i++ {
		if _, err := io.ReadFull(gz, hdr[:]); err != nil {
			return fmt.Errorf("target: read embedded entry name length: %w", err)
		}
		nameLen := binary.BigEndian.Uint32(hdr[:])
		if nameLen == 0 || nameLen > 4096 {
			return fmt.Errorf("target: invalid embedded entry name length %d", nameLen)
		}
		nameBuf := make([]byte, nameLen)
		if _, err := io.ReadFull(gz, nameBuf); err != nil {
			return fmt.Errorf("target: read embedded entry name: %w", err)
		}
		rel, err := cleanArchiveRelPath(string(nameBuf))
		if err != nil {
			return err
		}
		if _, err := io.ReadFull(gz, hdr[:]); err != nil {
			return fmt.Errorf("target: read embedded entry data length (%s): %w", rel, err)
		}
		dataLen := binary.BigEndian.Uint32(hdr[:])
		data := make([]byte, dataLen)
		if _, err := io.ReadFull(gz, data); err != nil {
			return fmt.Errorf("target: read embedded entry data (%s): %w", rel, err)
		}
		if err := fn(rel, data); err != nil {
			return err
		}
	}
	return nil
}

func embeddedTargetsMeta() (string, []embeddedManifestEntry, error) {
	embeddedMetaOnce.Do(func() {
		if len(embeddedTargetsArchive) == 0 {
			embeddedMetaErr = errors.New("target: embedded targets archive is empty")
			return
		}
		sum := sha256.Sum256(embeddedTargetsArchive)
		var manifest []embeddedManifestEntry
		err := walkEmbeddedArchive(func(rel string, data []byte) error {
			manifest = append(manifest, embeddedManifestEntry{rel: rel, size: int64(len(data))})
			return nil
		})
		if err != nil {
			embeddedMetaErr = err
			return
		}
		embeddedDigestVal = hex.EncodeToString(sum[:12])
		embeddedManifestList = manifest
	})
	return embeddedDigestVal, embeddedManifestList, embeddedMetaErr
}

func embeddedTargetsCacheCandidates(explicitCacheDir string) []embeddedCacheCandidate {
	var cands []embeddedCacheCandidate
	add := func(dir string, private bool) {
		dir = strings.TrimSpace(dir)
		if dir == "" || strings.EqualFold(dir, "off") {
			return
		}
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
		dir = filepath.Clean(dir)
		for _, prev := range cands {
			if prev.dir == dir {
				return
			}
		}
		cands = append(cands, embeddedCacheCandidate{dir: dir, private: private})
	}

	if explicit := strings.TrimSpace(explicitCacheDir); explicit != "" && !strings.EqualFold(explicit, "off") {
		add(explicit, false)
	} else if env := strings.TrimSpace(os.Getenv("LLGO_CACHE")); env != "" && !strings.EqualFold(env, "off") {
		add(env, false)
	}
	if dir, err := os.UserCacheDir(); err == nil && strings.TrimSpace(dir) != "" {
		add(filepath.Join(dir, "llgo-cache"), false)
	}
	if priv := embeddedPrivateTempBase(); priv != "" {
		add(priv, true)
	}
	return cands
}

func embeddedDirMode(private bool) os.FileMode {
	if private && runtime.GOOS != "windows" {
		return 0o700
	}
	return 0o755
}

func embeddedFileMode(private bool) os.FileMode {
	if runtime.GOOS == "windows" {
		return 0o644
	}
	if private {
		return 0o400
	}
	return 0o444
}

func isMaterializedRootComplete(root, digest string, manifest []embeddedManifestEntry, requirePrivate bool) bool {
	if !isTrustedDir(root, requirePrivate) || !isTrustedDir(filepath.Join(root, "targets"), requirePrivate) {
		return false
	}
	readyPath := filepath.Join(root, embeddedReadyMarker)
	wantReady := digest + "\n"
	if !isTrustedFile(readyPath, int64(len(wantReady)), requirePrivate) {
		return false
	}
	rawReady, err := os.ReadFile(readyPath)
	if err != nil || string(rawReady) != wantReady {
		return false
	}
	for _, entry := range manifest {
		full := filepath.Join(root, filepath.FromSlash(entry.rel))
		if !isTrustedFile(full, entry.size, requirePrivate) {
			return false
		}
	}
	return IsValidLLGORoot(root)
}

func writeEmbeddedTargetsTree(stageRoot, digest string, private bool) error {
	dirMode := embeddedDirMode(private)
	fileMode := embeddedFileMode(private)
	if runtime.GOOS != "windows" {
		if err := os.Chmod(stageRoot, dirMode); err != nil {
			return err
		}
	}
	if err := walkEmbeddedArchive(func(rel string, data []byte) error {
		dst := filepath.Join(stageRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), dirMode); err != nil {
			return err
		}
		return os.WriteFile(dst, data, fileMode)
	}); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(stageRoot, embeddedReadyMarker), []byte(digest+"\n"), fileMode)
}

func removeUntrustedOrStaleDest(destRoot string) (string, error) {
	st, err := os.Lstat(destRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return "", os.Remove(destRoot)
	}
	staleDir, err := os.MkdirTemp(filepath.Dir(destRoot), ".stale-targets-*")
	if err != nil {
		return "", err
	}
	_ = os.Remove(staleDir)
	if err := os.Rename(destRoot, staleDir); err != nil {
		if rerr := os.RemoveAll(destRoot); rerr != nil {
			return "", err
		}
		return "", nil
	}
	return staleDir, nil
}

func ensureMaterializedTargets(destRoot, digest string, manifest []embeddedManifestEntry, private bool) error {
	dirMode := embeddedDirMode(private)
	parent := filepath.Dir(destRoot)
	if err := os.MkdirAll(parent, dirMode); err != nil {
		return err
	}
	if private && !isTrustedDir(parent, true) {
		return fmt.Errorf("target: untrusted private targets cache directory %s", parent)
	}

	unlock, err := lockTargetsCacheFile(destRoot+".lock", dirMode)
	if err != nil {
		return err
	}
	defer func() { _ = unlock() }()

	if isMaterializedRootComplete(destRoot, digest, manifest, private) {
		return nil
	}

	stageDir, err := os.MkdirTemp(parent, ".tmp-targets-*")
	if err != nil {
		return err
	}
	renamed := false
	defer func() {
		if !renamed {
			_ = os.RemoveAll(stageDir)
		}
	}()
	if err := writeEmbeddedTargetsTree(stageDir, digest, private); err != nil {
		return err
	}

	staleDir, err := removeUntrustedOrStaleDest(destRoot)
	if err != nil {
		return err
	}
	if err := os.Rename(stageDir, destRoot); err != nil {
		if staleDir != "" {
			_ = os.RemoveAll(staleDir)
		}
		return err
	}
	renamed = true
	if staleDir != "" {
		_ = os.RemoveAll(staleDir)
	}
	return nil
}

func materializeEmbeddedTargetsInCache(explicitCacheDir string) (string, error) {
	digest, manifest, err := embeddedTargetsMeta()
	if err != nil {
		return "", err
	}
	cands := embeddedTargetsCacheCandidates(explicitCacheDir)
	if len(cands) == 0 {
		return "", errors.New("target: no cache directory available for embedded targets")
	}

	var lastErr error
	for _, cand := range cands {
		if cand.private && !isTrustedDir(cand.dir, true) {
			lastErr = fmt.Errorf("target: untrusted private fallback cache %s", cand.dir)
			continue
		}
		destRoot := filepath.Join(cand.dir, "targets", digest)
		if isMaterializedRootComplete(destRoot, digest, manifest, cand.private) {
			return destRoot, nil
		}
		if err := ensureMaterializedTargets(destRoot, digest, manifest, cand.private); err == nil {
			if isMaterializedRootComplete(destRoot, digest, manifest, cand.private) {
				return destRoot, nil
			}
			lastErr = fmt.Errorf("target: materialized root %s failed verification", destRoot)
		} else {
			lastErr = err
		}
	}
	if lastErr == nil {
		lastErr = errors.New("target: could not materialize embedded targets")
	}
	return "", lastErr
}

// ResolveEmbeddedLLGORoot materializes the embedded fallback targets/ tree
// into a content-hashed cache directory under $LLGO_CACHE/targets/<hash> (or
// os.UserCacheDir()/llgo-cache/targets/<hash>) and returns the root directory
// containing targets/. Returns "" if materialization is unavailable.
func ResolveEmbeddedLLGORoot() string {
	return ResolveEmbeddedLLGORootInCache("")
}

// ResolveEmbeddedLLGORootInCache behaves like ResolveEmbeddedLLGORoot while
// preferring explicitCacheDir (for example from CLI -cache-dir or LLGOENV)
// ahead of process LLGO_CACHE, os.UserCacheDir(), and the private fallback dir.
func ResolveEmbeddedLLGORootInCache(explicitCacheDir string) string {
	if embeddedTargetsFallback == nil {
		return ""
	}
	root, err := embeddedTargetsFallback(explicitCacheDir)
	if err != nil || !IsValidLLGORoot(root) {
		return ""
	}
	return root
}
