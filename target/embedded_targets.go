package target

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	_ "embed"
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

//go:embed embedded_targets.tar.gz
var embeddedTargetsArchive []byte

const embeddedReadyMarker = ".ready"

var (
	embeddedDigestOnce sync.Once
	embeddedDigestVal  string
	embeddedDigestErr  error

	embeddedTargetsMu sync.Mutex

	// embeddedTargetsFallback lets tests disable or override embedded fallback.
	embeddedTargetsFallback = materializeEmbeddedTargets
)

func embeddedTargetsDigest() (string, error) {
	embeddedDigestOnce.Do(func() {
		if len(embeddedTargetsArchive) == 0 {
			embeddedDigestErr = errors.New("target: embedded targets archive is empty")
			return
		}
		sum := sha256.Sum256(embeddedTargetsArchive)
		embeddedDigestVal = hex.EncodeToString(sum[:12])
	})
	return embeddedDigestVal, embeddedDigestErr
}

func embeddedTargetsCacheBases() []string {
	var bases []string
	add := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
		dir = filepath.Clean(dir)
		for _, prev := range bases {
			if prev == dir {
				return
			}
		}
		bases = append(bases, dir)
	}

	if env := strings.TrimSpace(os.Getenv("LLGO_CACHE")); env != "" && !strings.EqualFold(env, "off") {
		add(env)
	} else if dir, err := os.UserCacheDir(); err == nil && strings.TrimSpace(dir) != "" {
		add(filepath.Join(dir, "llgo-cache"))
	}
	if tmp := strings.TrimSpace(os.TempDir()); tmp != "" {
		add(filepath.Join(tmp, "llgo-cache"))
	}
	return bases
}

func isMaterializedRootReady(root string) bool {
	if !IsValidLLGORoot(root) {
		return false
	}
	st, err := os.Stat(filepath.Join(root, embeddedReadyMarker))
	return err == nil && !st.IsDir()
}

func embeddedFileMode() os.FileMode {
	if runtime.GOOS == "windows" {
		return 0o644
	}
	return 0o444
}

func cleanArchiveRelPath(name string) (string, error) {
	clean := path.Clean(strings.TrimSpace(name))
	if clean == "" || clean == "." || strings.HasPrefix(clean, "/") || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("target: invalid embedded archive path %q", name)
	}
	return clean, nil
}

func writeEmbeddedTargetsTree(stageRoot, digest string) error {
	fileMode := embeddedFileMode()
	targetsRoot := filepath.Join(stageRoot, "targets")
	if err := os.MkdirAll(targetsRoot, 0o755); err != nil {
		return err
	}
	gz, err := gzip.NewReader(bytes.NewReader(embeddedTargetsArchive))
	if err != nil {
		return fmt.Errorf("target: open embedded targets gzip: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	fileCount := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("target: read embedded targets tar: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			continue
		}
		rel, err := cleanArchiveRelPath(hdr.Name)
		if err != nil {
			return err
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return fmt.Errorf("target: extract embedded target %s: %w", rel, err)
		}
		dst := filepath.Join(targetsRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, data, fileMode); err != nil {
			return err
		}
		fileCount++
	}
	if fileCount == 0 {
		return errors.New("target: embedded targets archive contains no files")
	}
	return os.WriteFile(filepath.Join(stageRoot, embeddedReadyMarker), []byte(digest+"\n"), fileMode)
}

func materializeEmbeddedTargetsTo(destRoot, digest string) error {
	if isMaterializedRootReady(destRoot) {
		return nil
	}
	parent := filepath.Dir(destRoot)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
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
	if err := writeEmbeddedTargetsTree(stageDir, digest); err != nil {
		return err
	}
	if err := os.Rename(stageDir, destRoot); err == nil {
		renamed = true
		return nil
	} else {
		if isMaterializedRootReady(destRoot) {
			return nil
		}
		// Clean up an incomplete prior directory without a ready sentinel and retry once.
		_ = os.RemoveAll(destRoot)
		if rerr := os.Rename(stageDir, destRoot); rerr == nil {
			renamed = true
			return nil
		}
		if isMaterializedRootReady(destRoot) {
			return nil
		}
		return err
	}
}

func materializeEmbeddedTargets() (string, error) {
	digest, err := embeddedTargetsDigest()
	if err != nil {
		return "", err
	}
	bases := embeddedTargetsCacheBases()
	if len(bases) == 0 {
		return "", errors.New("target: no cache directory available for embedded targets")
	}

	// Fast path without taking the extraction mutex when already materialized.
	for _, base := range bases {
		destRoot := filepath.Join(base, "targets", digest)
		if isMaterializedRootReady(destRoot) {
			return destRoot, nil
		}
	}

	embeddedTargetsMu.Lock()
	defer embeddedTargetsMu.Unlock()

	var lastErr error
	for _, base := range bases {
		destRoot := filepath.Join(base, "targets", digest)
		if err := materializeEmbeddedTargetsTo(destRoot, digest); err == nil {
			return destRoot, nil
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
	if embeddedTargetsFallback == nil {
		return ""
	}
	root, err := embeddedTargetsFallback()
	if err != nil || !IsValidLLGORoot(root) {
		return ""
	}
	return root
}
