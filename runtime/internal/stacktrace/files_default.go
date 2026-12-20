//go:build !llgo || !coro || wasm || baremetal

package stacktrace

const LLGoFiles = "_wrap/traceback_" + tracebackPlatform + ".c; _wrap/traceback_accessors.c"
