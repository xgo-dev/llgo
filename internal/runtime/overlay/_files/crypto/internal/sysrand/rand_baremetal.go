//go:build llgo && baremetal

// Package sysrand provides the system entropy interface.
package sysrand

import _ "unsafe" // for go:linkname

//go:linkname baremetalFatal
func baremetalFatal()

// Read requires a trusted entropy source. Bare-metal targets without one
// cannot satisfy the crypto/rand contract. Do not fall back to a PRNG.
func Read(b []byte) {
	if len(b) == 0 {
		return
	}
	baremetalFatal()
}
