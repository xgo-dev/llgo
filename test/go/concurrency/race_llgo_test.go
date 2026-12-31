//go:build llgo

package concurrency_test

import _ "unsafe"

//go:linkname rtIsSanitizerBuild runtime.rtIsSanitizerBuild
func rtIsSanitizerBuild() bool

func isRaceEnabled() bool { return rtIsSanitizerBuild() }
