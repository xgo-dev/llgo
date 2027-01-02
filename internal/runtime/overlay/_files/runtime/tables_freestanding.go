//go:build llgo && freestanding

package runtime

const (
	itabCacheSize        = 64  // power of two; sized for MCU SRAM budgets
	syncTableBuckets     = 8   // power of two; sized for MCU SRAM budgets
	gcPageCacheSize      = 512 // power of two; 2 KiB on 32-bit MCU, covers 8 MiB
	gcNewSpanBucketCount = 32  // power of two; sized for MCU SRAM budgets
	gcNewSpanBloomWords  = 16  // power of two; 1024-bit bloom filter
	gcCoroWideBootCap    = 8   // bootstrap wide coro desc table entries (32 B SRAM on 32-bit MCU)
	gcWorkL1Cap          = 16  // 2-level workbuf slab directory L1 cap
	gcCentralPadBytes    = 0   // compact layout for MCU SRAM budgets
)
