//go:build !coro

package runtime

func allocOutOfMemory() {
	panic("out of memory")
}
