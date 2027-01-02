//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

// Every build without a register window behind it: a hosted go build, an
// ESP-IDF build, and a baremetal target whose chip has no counter behind the
// C accessors in _wrap/mmio.c (so only the supported SoCs can use this package
// at all). The one caller - the pkg/esp baremetal backends - is excluded by
// the same constraint, so every function here panics instead of inventing a
// register value: reaching one means the build tags of a caller are wrong.
package mmio

const noRegisterLayer = "esp/internal/mmio: no register layer in a hosted build"

// Read32 reports that register access does not exist in a hosted build.
func Read32(addr uintptr) uint32 {
	_ = addr
	panic(noRegisterLayer)
}

// Write32 reports that register access does not exist in a hosted build.
func Write32(addr uintptr, v uint32) {
	_, _ = addr, v
	panic(noRegisterLayer)
}

// Set32 reports that register access does not exist in a hosted build.
func Set32(addr uintptr, mask uint32) {
	_, _ = addr, mask
	panic(noRegisterLayer)
}

// Clear32 reports that register access does not exist in a hosted build.
func Clear32(addr uintptr, mask uint32) {
	_, _ = addr, mask
	panic(noRegisterLayer)
}

// SARAcquire reports that no SAR ownership layer exists in a hosted build.
func SARAcquire(owner uint32) bool {
	_ = owner
	panic(noRegisterLayer)
}

// SARRelease reports that no SAR ownership layer exists in a hosted build.
func SARRelease(owner uint32) {
	_ = owner
	panic(noRegisterLayer)
}

// Cycles reports that no cycle counter exists in a hosted build.
func Cycles() uint32 {
	panic(noRegisterLayer)
}

// TicksPerUs reports that no counter rate exists in a hosted build.
func TicksPerUs() uint32 {
	panic(noRegisterLayer)
}
