//go:build llgo && !darwin && !linux && !(windows && amd64)

package runtime

// Fallback fault-handling stubs for targets without hardware fault redirection.
// rtFaultInstall is called by debugSetPanicOnFault(true) on all platforms.

var rtPanicOnFault bool

//go:nosplit
func rtFaultInstall() {}
