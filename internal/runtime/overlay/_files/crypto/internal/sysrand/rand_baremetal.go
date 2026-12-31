//go:build llgo && baremetal

// Bare-metal crypto/internal/sysrand has no operating-system entropy source.
// read fills b from a deterministic splitmix64 stream; a target with a
// hardware RNG (such as the ESP32 RNG peripheral) can replace this via a
// runtime linkname hook.

package sysrand

import "sync/atomic"

var randState atomic.Uint64

func read(b []byte) error {
	for len(b) > 0 {
		x := randState.Add(0x9e3779b97f4a7c15)
		x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
		x = (x ^ (x >> 27)) * 0x94d049bb133111eb
		x ^= x >> 31
		for i := 0; i < 8 && len(b) > 0; i++ {
			b[0] = byte(x)
			x >>= 8
			b = b[1:]
		}
	}
	return nil
}
