package diskcache

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ArtifactRef is an immutable handle to a verified, content-addressed on-disk
// artifact (matching cmd/go's cache.GetFile). Sharing ArtifactRef across
// concurrent waiters avoids O(waiters * objSize) buffer cloning under cold
// builds.
type ArtifactRef struct {
	Path       string
	Digest     [32]byte
	Size       int64
	PCLNPath   string   // Optional companion cached PCLN unit path (external mode)
	PCLNDigest [32]byte // Digest of companion PCLN unit
}

// DefaultCacheDir returns the canonical default on-disk artifact cache directory
// under the current user's cache directory. It returns an error when
// os.UserCacheDir is unavailable rather than falling back to a predictable
// shared temp directory.
func DefaultCacheDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(base) == "" {
		if err == nil {
			err = errors.New("empty user cache directory")
		}
		return "", fmt.Errorf("diskcache: resolve default cache dir (set CacheDir explicitly): %w", err)
	}
	return filepath.Join(base, "llgo-cache"), nil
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
// files or writer-in-progress ETXTBSY when executing a previously published
// binary (in-process multi-goroutine fork/exec races still use bounded ETXTBSY
// exec retries; see golang/go#22315).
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
