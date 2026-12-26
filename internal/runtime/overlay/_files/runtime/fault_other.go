//go:build llgo && !darwin && !linux

package runtime

// Fallback fault-handling stubs for non-Unix targets (Windows, Wasm, embedded).

var rtPanicOnFault bool

//go:nosplit
func rtFaultInstall() {}
