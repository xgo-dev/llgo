//go:build xtensa

package goarch

// Xtensa instructions are variable-width, so PCQuantum is 1. The family is
// ARM: a 32-bit little-endian family that does not enable internal/abi's
// interface switch cache (UseInterfaceSwitchCache).
const (
	_ArchFamily          = ARM
	_DefaultPhysPageSize = 4096
	_PCQuantum           = 1
	_MinFrameSize        = 0
	_StackAlign          = PtrSize
)
