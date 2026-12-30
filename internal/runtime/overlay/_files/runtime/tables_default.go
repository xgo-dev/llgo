//go:build llgo && !freestanding

package runtime

const (
	itabCacheSize    = 1024 // power of two
	syncTableBuckets = 64   // power of two
)
