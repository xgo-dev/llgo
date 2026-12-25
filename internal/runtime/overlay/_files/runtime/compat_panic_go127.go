//go:build llgo && go1.27

package runtime

// Go 1.27+ prefixes PanicNilError.Error with "runtime error: ".
const panicNilErrorMsg = "runtime error: panic called with nil argument"
