//go:build llgo && !embedded

package runtime

// osIdleWaitNs is the scheduler idle wait on hosted, Wasm and other
// non-embedded targets: they keep the OS/emscripten sleep primitive and have
// no bare-metal light-sleep hook.
//
//go:nosplit
func osIdleWaitNs(ns int64) { osSleepNs(ns) }
