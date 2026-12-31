//go:build baremetal

package runtime

// Baremetal SRAM budgets cannot host the hosted symbolization caches, so
// every table shrinks to a small power-of-two (masking in symtab.go relies on
// the capacity being a power of two).
//
// 32 entries each: the four tables are 1,280 bytes of .bss instead of
// 2,560, and a collision only costs a pclntab scan for one panic frame
// (correctness does not depend on the caches; the ESP32-C3 net/http image
// is short of GC heap).
const (
	frameSymbolCacheCapacity       = 32
	frameSymbolResultCacheCapacity = 32
	funcForPCCacheSetCapacity      = 32
)
