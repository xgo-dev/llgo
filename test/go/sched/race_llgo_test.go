//go:build llgo

package sched_test

import _ "unsafe"

//go:linkname rtIsSanitizerBuild runtime.rtIsSanitizerBuild
func rtIsSanitizerBuild() bool

func isRaceEnabled() bool { return rtIsSanitizerBuild() }
