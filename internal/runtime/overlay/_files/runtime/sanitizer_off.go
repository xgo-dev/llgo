//go:build llgo && !llgo_sanitizer

package runtime

const rtSanitizerEnabled = false

//go:nosplit
func rtIsSanitizerBuild() bool { return false }
