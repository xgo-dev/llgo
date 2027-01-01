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

// CacheStats captures cumulative hit, upload, and error counters for a DiskCache.
type CacheStats = diskcache.CacheStats

// CacheDirStats summarizes the on-disk contents of a DiskCache directory.
type CacheDirStats = diskcache.CacheDirStats

// ExportSysrootOptions configures exporting a portable read-only sysroot cache.
type ExportSysrootOptions = diskcache.ExportSysrootOptions

// ExportSysrootStats summarizes an ExportSysroot operation.
type ExportSysrootStats = diskcache.ExportSysrootStats

// RemoteActionEntry holds the content-addressed blob digest and size for an action.
type RemoteActionEntry = diskcache.RemoteActionEntry

// RemoteBackend is a pluggable remote CAS backend interface.
type RemoteBackend = diskcache.RemoteBackend

// RemoteOptions configures OpenRemoteBackend.
type RemoteOptions = diskcache.RemoteOptions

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

// DetectSysrootCacheDir locates a valid sibling sysroot cache next to exePath.
func DetectSysrootCacheDir(exePath string) string {
	return diskcache.DetectSysrootCacheDir(exePath)
}

// ResolveReadOnlyLayers builds the ordered list of read-only sysroot cache dirs.
func ResolveReadOnlyLayers(envVal, exePath string) []string {
	return diskcache.ResolveReadOnlyLayers(envVal, exePath)
}

// OpenRemoteBackend constructs a RemoteBackend from an http(s):// or file:// URL.
func OpenRemoteBackend(rawURL string, opts RemoteOptions) (RemoteBackend, error) {
	return diskcache.OpenRemoteBackend(rawURL, opts)
}

// ResolveRemoteFromEnv configures a RemoteBackend from LLGO_REMOTE_CACHE env vars.
func ResolveRemoteFromEnv(getenv func(string) string) (RemoteBackend, bool, error) {
	return diskcache.ResolveRemoteFromEnv(getenv)
}

// RedactRemoteURL returns rawURL with any embedded userinfo password redacted.
func RedactRemoteURL(rawURL string) string {
	return diskcache.RedactRemoteURL(rawURL)
}

// ExportSysrootDir exports verified entries from srcDir to a portable sysroot dir.
func ExportSysrootDir(srcDir, dstDir string, opts ExportSysrootOptions) (ExportSysrootStats, error) {
	return diskcache.ExportSysrootDir(srcDir, dstDir, opts)
}

// InspectCacheDir scans dir and returns entry and byte counts.
func InspectCacheDir(dir string) (CacheDirStats, error) {
	return diskcache.InspectCacheDir(dir)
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
