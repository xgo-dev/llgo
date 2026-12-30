//go:build llgo && freestanding

package runtime

const (
	itabCacheSize    = 64 // power of two; sized for MCU SRAM budgets
	syncTableBuckets = 8  // power of two; sized for MCU SRAM budgets
)
