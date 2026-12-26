package dag

import (
	"os"

	"github.com/xgo-dev/llgo/internal/diskcache"
)

// Default disk cache maintenance intervals and marker constants re-exported
// from internal/diskcache.
const (
	DefaultMtimeInterval  = diskcache.DefaultMtimeInterval
	DefaultTrimInterval   = diskcache.DefaultTrimInterval
	DefaultTrimLimit      = diskcache.DefaultTrimLimit
	DiskCacheMarkerFile   = diskcache.DiskCacheMarkerFile
	DiskCacheMarkerPrefix = diskcache.DiskCacheMarkerPrefix

	cacheFilePerm = 0o644
)

// ErrCacheVerifyMismatch is re-exported from internal/diskcache.
var ErrCacheVerifyMismatch = diskcache.ErrCacheVerifyMismatch

// ArtifactRef is an immutable handle to a verified, content-addressed on-disk
// artifact.
type ArtifactRef = diskcache.ArtifactRef

// DiskCacheOptions configures a two-tier content-addressed on-disk artifact cache.
type DiskCacheOptions = diskcache.DiskCacheOptions

// TrimStats summarizes the result of a DiskCache.Trim invocation.
type TrimStats = diskcache.TrimStats

// DiskCache implements a Go-style two-tier content-addressed on-disk cache.
type DiskCache = diskcache.DiskCache

// DefaultCacheDir returns the canonical default on-disk artifact cache directory.
func DefaultCacheDir() (string, error) {
	return diskcache.DefaultCacheDir()
}

// OpenDiskCache opens or initializes an on-disk artifact cache rooted at dir.
func OpenDiskCache(dir string, opts DiskCacheOptions) (*DiskCache, error) {
	return diskcache.OpenDiskCache(dir, opts)
}

// IsDiskCacheDir reports whether dir contains an LLGo DiskCache marker file.
func IsDiskCacheDir(dir string) bool {
	return diskcache.IsDiskCacheDir(dir)
}

// PublishFile writes data to a sibling temporary file in dstPath's directory
// and commits it via atomic os.Rename.
func PublishFile(dstPath string, data []byte, perm os.FileMode) error {
	return diskcache.PublishFile(dstPath, data, perm)
}

// PublishFromFile streams srcPath into a sibling temporary file in dstPath's
// directory and commits it via atomic os.Rename.
func PublishFromFile(dstPath, srcPath string, perm os.FileMode) error {
	return diskcache.PublishFromFile(dstPath, srcPath, perm)
}
