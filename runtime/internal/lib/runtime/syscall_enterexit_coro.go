//go:build llgo && coro && !wasm && !baremetal

package runtime

import _ "unsafe"

//go:linkname entersyscall github.com/xgo-dev/llgo/runtime/internal/runtime.enterNativeWait
func entersyscall()

//go:linkname exitsyscall github.com/xgo-dev/llgo/runtime/internal/runtime.exitNativeWait
func exitsyscall()

const handoffPOnWait = true
