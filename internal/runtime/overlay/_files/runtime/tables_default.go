//go:build llgo && !freestanding

package runtime

const (
	itabCacheSize        = 2048  // power of two
	syncTableBuckets     = 64    // power of two
	gcPageCacheSize      = 16384 // power of two; covers 256 MiB working set
	gcNewSpanBucketCount = 512   // power of two; 4 KiB static BSS on 64-bit
	gcNewSpanBloomWords  = 256   // power of two; 16384-bit bloom filter
	gcCoroHashMinCap     = 256   // power of two; open-addressing coro desc hash
	gcCoroDescsBootCap   = 128   // bootstrap dynamic coro desc entries
	gcWorkL1Cap          = 256   // 2-level workbuf slab directory L1 cap
	gcCentralPadBytes    = 96    // pad each gcCentralBin to a 128-byte cache line
)
