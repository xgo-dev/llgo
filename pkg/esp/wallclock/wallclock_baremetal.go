//go:build llgo && baremetal

package wallclock

import _ "unsafe" // for go:linkname

// runtimeSetWallTime resolves to the bare-metal runtime's settable wall
// clock anchor (runtime.SetWallTime, defined by the runtime's time hooks for
// every llgo target). Declaring the symbol here keeps this package off the
// separate github.com/xgo-dev/llgo/runtime module, so every baremetal demo
// links without extra go.mod replaces.
//
//go:linkname runtimeSetWallTime runtime.SetWallTime
func runtimeSetWallTime(now int64)

// setRuntime mirrors the anchor into the runtime wall clock so time.Now on
// the bare-metal fiber targets reports the SNTP-corrected calendar time.
func setRuntime(unixNs int64) {
	runtimeSetWallTime(unixNs)
}
