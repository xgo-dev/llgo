//go:build llgo && !darwin && !freestanding

package runtime

func osSymbolForPC(pc uintptr) (name string, entry uintptr) {
	_ = pc
	return "", 0
}
