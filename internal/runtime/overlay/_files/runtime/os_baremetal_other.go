//go:build llgo && embedded && !avr && !esp

package runtime

// 4 KiB fallback static SRAM pool for non-AVR bare-metal builds without linker
// script heap symbols.
var bmFallbackHeap [4096]byte
