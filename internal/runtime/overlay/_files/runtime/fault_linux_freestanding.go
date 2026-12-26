//go:build llgo && linux && freestanding

package runtime

//go:noinline
//go:nosplit
func linuxSigreturnPtr() uintptr { return 0 }
