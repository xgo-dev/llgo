//go:build !wasm && !baremetal && (!llgo || !coro || (!darwin && !linux && !windows))

package runtime

import psync "github.com/xgo-dev/llgo/runtime/internal/sync"

type signalCond struct{ cond psync.Cond }

func (c *signalCond) init()                { c.cond.Init(nil) }
func (c *signalCond) wait(mu *psync.Mutex) { c.cond.Wait(mu) }
func (c *signalCond) broadcast()           { c.cond.Broadcast() }

type signalBarrierLock struct{ mu psync.Mutex }

func (l *signalBarrierLock) init()   { l.mu.Init(nil) }
func (l *signalBarrierLock) lock()   { l.mu.Lock() }
func (l *signalBarrierLock) unlock() { l.mu.Unlock() }
