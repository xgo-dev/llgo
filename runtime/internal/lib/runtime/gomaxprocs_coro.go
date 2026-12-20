//go:build llgo && coro && !wasm && !baremetal

package runtime

import _ "unsafe"

//go:linkname coroMaxProcs github.com/xgo-dev/llgo/runtime/internal/runtime.coroMaxProcs
func coroMaxProcs(n int) int

func GOMAXPROCS(n int) int { return coroMaxProcs(n) }
