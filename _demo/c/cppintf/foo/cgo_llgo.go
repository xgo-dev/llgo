//go:build llgo

package foo

// #cgo darwin LDFLAGS: -lc++
// #cgo !darwin,!windows LDFLAGS: -lstdc++
import "C"
