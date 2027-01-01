//go:build llgo && baremetal && esp32c3

package vendortask

import "runtime"

// proxyYield yields the Go proxy after a C3 vendor task suspends. The C3
// NimBLE host task relies on runtime.Gosched's cooperative handoff; parking
// the proxy on the timer queue here stalled controller/host sync during
// ble.Init (observed as no sync after the glue print). S31 Bluedroid needs
// the timer-queue park instead (see yield_rv.go).
func proxyYield() { runtime.Gosched() }
