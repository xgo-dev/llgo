//go:build !(llgo && baremetal && (esp32c3 || esp32s31))

package vendortask

import "unsafe"

func Run(fn, param unsafe.Pointer, stackDepth uint32) {
	panic("vendortask: unsupported on host")
}

func Active() bool        { return false }
func OnStack() bool       { return false }
func Yield() bool         { return false }
func Sleep(ns int64) bool { return false }
