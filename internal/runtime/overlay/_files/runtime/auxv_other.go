//go:build llgo && (!linux || freestanding)

package runtime

func getAuxv() []uintptr { return nil }
