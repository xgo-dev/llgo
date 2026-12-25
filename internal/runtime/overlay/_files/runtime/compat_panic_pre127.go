//go:build llgo && !go1.27

package runtime

// Go 1.24-1.26 PanicNilError.Error message without the "runtime error: " prefix.
const panicNilErrorMsg = "panic called with nil argument"
