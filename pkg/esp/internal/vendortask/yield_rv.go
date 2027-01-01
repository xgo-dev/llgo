//go:build llgo && baremetal && (esp32c3 || esp32s31)

package vendortask

import "runtime"

func proxyYield() { runtime.Gosched() }
