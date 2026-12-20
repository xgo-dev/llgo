//go:build llgo && coro && !wasm && !baremetal

package stacktrace

const LLGoFiles = "_wrap/traceback_coro_" + tracebackPlatform + ".c; _wrap/traceback_accessors.c"
