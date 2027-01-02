//go:build llgo && baremetal && esp32s3

package vendortask

import "time"

// proxyYield lets the Go proxy goroutine yield after a vendor task suspends.
// A short sleep parks the proxy through the timer queue; runtime.Gosched alone
// can leave the controller proxy unscheduled under the Xtensa stackless
// scheduler, stalling the Vendor HCI handshake.
func proxyYield() { time.Sleep(time.Millisecond) }
