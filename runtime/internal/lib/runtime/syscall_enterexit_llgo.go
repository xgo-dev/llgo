//go:build !llgo || !coro || wasm || baremetal

package runtime

// entersyscall/exitsyscall are stubs for llgo to satisfy syscall hooks.
func entersyscall() {}

func exitsyscall() {}

const handoffPOnWait = false
