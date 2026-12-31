//go:build riscv32

package goarch

// ArchFamilyType has no RISCV32 constant, so 32-bit RISC-V shares the
// RISCV64 family value (the only ArchFamily consumer in GOROOT is
// internal/abi.UseInterfaceSwitchCache).
const (
	_ArchFamily          = RISCV64
	_DefaultPhysPageSize = 4096
	_PCQuantum           = 2
	_MinFrameSize        = 8
	_StackAlign          = PtrSize
)
