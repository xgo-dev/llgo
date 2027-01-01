//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

package vendortask

import "unsafe"

func Run(fn, param unsafe.Pointer, stackDepth uint32) {
	panic("vendortask: unsupported on host")
}

func Active() bool        { return false }
func OnStack() bool       { return false }
func Yield() bool         { return false }
func Sleep(ns int64) bool { return false }

// Supported reports whether stackful vendor tasks are available on this target.
func Supported() bool { return false }
