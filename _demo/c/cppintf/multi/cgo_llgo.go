//go:build llgo

package multi

// #cgo darwin LDFLAGS: -lc++
// #cgo !darwin,!windows LDFLAGS: -lstdc++
import "C"
