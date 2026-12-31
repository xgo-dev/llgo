//go:build riscv32 || xtensa

// CacheLinePadSize and doinit are defined in GOROOT's cpu_<arch>.go files,
// none of which exists for riscv32 or xtensa.
package cpu

const CacheLinePadSize = 32

func doinit() {}
