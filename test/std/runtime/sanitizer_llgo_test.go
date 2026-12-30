//go:build llgo

package runtime_test

import _ "unsafe"

//go:linkname rtIsSanitizerBuild runtime.rtIsSanitizerBuild
func rtIsSanitizerBuild() bool

func isLLGoSanitizer() bool { return rtIsSanitizerBuild() }
