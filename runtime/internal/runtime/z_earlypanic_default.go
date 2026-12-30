//go:build !llgo || !baremetal || nogc || !esp || !(tinygo.riscv32 || (xtensa && llgo.baremetal.fiber && esp32s3))

package runtime

// Hosted and the baremetal targets without early-panic diagnostics compile
// no early-panic helpers: they keep the plain stdio-backed panic path. The
// complement of earlypanic_baremetal.go's build tag.
func earlyPanicReport(any) {}

const earlyPanicLLGoFiles = ""
