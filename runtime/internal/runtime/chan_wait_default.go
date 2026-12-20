//go:build !llgo || !coro || wasm || baremetal

package runtime

type chanWaitSignal = chanSignal

func blockForever() {
	chanBlockForever()
}
