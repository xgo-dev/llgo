//go:build llgo && (amd64 || 386) && !freestanding && !go1.26

package runtime

func cpuInitDerivedX86() {}
