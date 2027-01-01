//go:build llgo && !freestanding

package runtime

const (
	itabCacheSize    = 2048 // power of two
	syncTableBuckets = 64   // power of two
)
