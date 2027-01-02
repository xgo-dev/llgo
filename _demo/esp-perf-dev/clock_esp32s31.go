//go:build llgo && baremetal && esp32s31

package main

// #cgo llgo CFLAGS: -DLLGO_TARGET_ESP32S31=1
import "C"
