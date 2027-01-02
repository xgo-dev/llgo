//go:build llgo && baremetal

// Package sysrand provides the system entropy interface.
package sysrand

import "unsafe"

//go:linkname baremetalFatal
func baremetalFatal()

//go:linkname rtBaremetalRandFill runtime.rtBaremetalRandFill
func rtBaremetalRandFill(buf unsafe.Pointer, n uint32) int32

// Read requires a trusted entropy source. Bare-metal targets without one
// cannot satisfy the crypto/rand contract. The provider hook is supplied by
// a board or radio package; the weak fallback fails closed instead of
// returning a PRNG stream.
func Read(b []byte) {
	if len(b) == 0 {
		return
	}
	if rtBaremetalRandFill(unsafe.Pointer(&b[0]), uint32(len(b))) != 0 {
		baremetalFatal()
	}
}
