//go:build llgo && baremetal && (esp32c3 || esp32s31)

package vendortask

import "time"

// proxyYield parks the Go proxy for one tick so other goroutines (the timer
// service and sibling vendor proxies) can run. runtime.Gosched's baremetal
// fast path returns without switching when no other goroutine is runnable,
// which leaves a vendor task that yields in a tight loop spinning back into
// C and starves the timer/task scheduling needed by Bluedroid's pairing and
// HCI control path. time.Sleep enters the timer queue and always yields.
func proxyYield() { time.Sleep(time.Millisecond) }
