//go:build llgo && llgo_sanitizer

package runtime

// Under sanitizer builds (-race/-asan/-msan), runtime functions carry
// sanitizer instrumentation: disable concurrent GC marking (use STW mark) and
// use relaxed atomic stores on TLAB/seqlock slots read concurrently by
// ReadMemStats.
const rtSanitizerEnabled = true

//go:nosplit
func rtIsSanitizerBuild() bool { return true }
