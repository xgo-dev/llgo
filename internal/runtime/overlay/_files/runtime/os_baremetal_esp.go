//go:build llgo && embedded && esp && !avr

package runtime

// ESP targets always provide a linker-script heap window; keep only a minimal
// fallback symbol so the 4 KiB fallback pool does not reduce the Go heap.
var bmFallbackHeap [1]byte
