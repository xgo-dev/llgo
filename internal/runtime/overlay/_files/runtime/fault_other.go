//go:build llgo && !darwin && !linux

package runtime

// Fallback fault-handling stubs for non-Unix targets (Windows, Wasm, embedded).
// rtFaultInstall is called by debugSetPanicOnFault(true) on all platforms.

var rtPanicOnFault bool

//go:nosplit
func rtFaultInstall() {}
