//go:build llgo

package multicore

import _ "unsafe"

//go:linkname rtIsSanitizerBuild runtime.rtIsSanitizerBuild
func rtIsSanitizerBuild() bool

func effIsRaceEnabled() bool { return rtIsSanitizerBuild() }
