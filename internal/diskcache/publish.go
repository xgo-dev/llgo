package diskcache

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"time"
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

const (
	transientRenameRetries = 18
	transientReadRetries   = 8
	transientInitialDelay  = 2 * time.Millisecond
	transientMaxDelay      = 64 * time.Millisecond
)

// Package-level hooks for deterministic tests across all platforms.
var (
	renameFileFn         func(oldpath, newpath string) error
	readFileFn           = os.ReadFile
	lstatFn              = os.Lstat
	transientAccessErrFn func(error) bool
	retrySleepFn         = time.Sleep
)

func callRenameReplace(src, dst string) error {
	if renameFileFn != nil {
		return renameFileFn(src, dst)
	}
	return os.Rename(src, dst)
}

func callRenameNoReplace(src, dst string) error {
	if renameFileFn != nil {
		return renameFileFn(src, dst)
	}
	return platformRenameNoReplace(src, dst)
}

func isTransientAccessErr(err error) bool {
	if transientAccessErrFn != nil {
		return transientAccessErrFn(err)
	}
	return isPlatformTransientAccessErr(err)
}

func nextRetryDelay(delay time.Duration) (sleep, next time.Duration) {
	half := max(delay/2, 1)
	sleep = delay*3/4 + time.Duration(rand.Int64N(int64(half)))
	next = min(delay*2, transientMaxDelay)
	return sleep, next
}

func renameWithRetryFn(src, dst string, fn func(string, string) error) error {
	err := fn(src, dst)
	if err == nil || !isTransientAccessErr(err) {
		return err
	}
	delay := transientInitialDelay
	for range transientRenameRetries {
		var sleep time.Duration
		sleep, delay = nextRetryDelay(delay)
		retrySleepFn(sleep)
		err = fn(src, dst)
		if err == nil || !isTransientAccessErr(err) {
			return err
		}
	}
	return err
}

func readFileWithRetry(path string) ([]byte, error) {
	data, err := readFileFn(path)
	if err == nil || !isTransientAccessErr(err) {
		return data, err
	}
	delay := transientInitialDelay
	for range transientReadRetries {
		var sleep time.Duration
		sleep, delay = nextRetryDelay(delay)
		retrySleepFn(sleep)
		data, err = readFileFn(path)
		if err == nil || !isTransientAccessErr(err) {
			return data, err
		}
	}
	return data, err
}

func lstatWithRetry(path string) (os.FileInfo, error) {
	info, err := lstatFn(path)
	if err == nil || !isTransientAccessErr(err) {
		return info, err
	}
	delay := transientInitialDelay
	for range transientReadRetries {
		var sleep time.Duration
		sleep, delay = nextRetryDelay(delay)
		retrySleepFn(sleep)
		info, err = lstatFn(path)
		if err == nil || !isTransientAccessErr(err) {
			return info, err
		}
	}
	return info, err
}

func fileMatchesBytes(path string, want []byte) bool {
	info, err := lstatResilient(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(want)) {
		return false
	}
	got, err := readFileResilient(path)
	return err == nil && bytes.Equal(got, want)
}

func hashFile(path string) ([32]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return [32]byte{}, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return [32]byte{}, err
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum, nil
}

func hashFileResilient(path string) ([32]byte, error) {
	sum, err := hashFile(path)
	if err == nil || !isTransientAccessErr(err) {
		return sum, err
	}
	delay := transientInitialDelay
	for range transientReadRetries {
		var sleep time.Duration
		sleep, delay = nextRetryDelay(delay)
		retrySleepFn(sleep)
		sum, err = hashFile(path)
		if err == nil || !isTransientAccessErr(err) {
			return sum, err
		}
	}
	return [32]byte{}, err
}

func fileMatchesFile(dstPath, refPath string) bool {
	dstInfo, err := lstatResilient(dstPath)
	if err != nil || !dstInfo.Mode().IsRegular() {
		return false
	}
	refInfo, err := os.Lstat(refPath)
	if err != nil || !refInfo.Mode().IsRegular() || dstInfo.Size() != refInfo.Size() {
		return false
	}
	dstHash, err := hashFileResilient(dstPath)
	if err != nil {
		return false
	}
	refHash, err := hashFile(refPath)
	return err == nil && dstHash == refHash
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

func publishReader(dstPath string, r io.Reader, perm os.FileMode, acceptExisting func(tmpPath string) bool) error {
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
	if err := renameAtomic(tmpPath, dstPath); err != nil {
		if isTransientAccessErr(err) && acceptExisting != nil && acceptExisting(tmpPath) {
			return nil
		}
		return err
	}
	cleanup = false
	return nil
}

// PublishFile writes data to a sibling temporary file in dstPath's directory
// and commits it via atomic rename so concurrent readers never see partial
// files or writer-in-progress ETXTBSY when executing a previously published
// binary (in-process multi-goroutine fork/exec races still use bounded ETXTBSY
// exec retries; see golang/go#22315).
func PublishFile(dstPath string, data []byte, perm os.FileMode) error {
	return publishReader(dstPath, bytes.NewReader(data), perm, func(string) bool {
		return fileMatchesBytes(dstPath, data)
	})
}

// PublishFromFile streams srcPath into a sibling temporary file in dstPath's
// directory and commits it via atomic rename.
func PublishFromFile(dstPath, srcPath string, perm os.FileMode) error {
	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()
	return publishReader(dstPath, in, perm, func(tmpPath string) bool {
		return fileMatchesFile(dstPath, tmpPath)
	})
}
