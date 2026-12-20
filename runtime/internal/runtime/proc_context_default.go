//go:build !llgo || !coro || wasm || baremetal

package runtime

func failGInit(msg string) { panic(msg) }

func releaseForeignP(*g) {}
