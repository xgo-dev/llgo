//go:build darwin

// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package runtime

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	"github.com/xgo-dev/llgo/runtime/internal/clite/os"
	"github.com/xgo-dev/llgo/runtime/internal/clite/syscall"
	"github.com/xgo-dev/llgo/runtime/internal/sync"
	"github.com/xgo-dev/llgo/runtime/internal/sync/atomic"
)

const (
	chanMutexLocked         uint32 = 1 << 0
	chanMutexWoken          uint32 = 1 << 1
	chanMutexStarving       uint32 = 1 << 2
	chanMutexWaiterShift           = 3
	chanMutexWaiterInc      uint32 = 1 << chanMutexWaiterShift
	chanClockUptimeRaw             = 8
	chanMutexStarveThreshNs uint64 = 1_000_000 // 1 ms
)

//go:linkname chanClockNsec C.clock_gettime_nsec_np
func chanClockNsec(clockID int32) uint64

// chanMutex is a hybrid spin + starvation-mode futex mutex backed by Darwin's
// os_sync_wait_on_address (macOS 14.4+), falling back to os_unfair_lock on
// older macOS versions.
//
// Unlike raw os_unfair_lock — which traps immediately to __ulock_wait on first
// contention and allows unbounded barging starvation under heavy multi-thread
// contention — chanMutex spins briefly in user space to resolve short (~100ns)
// channel critical sections without syscalls. A waiter that has waited over
// 1 ms can switch the lock to strict handoff when it contends for it again.
// The address-wait backend gives up os_unfair_lock's priority inheritance.
type chanMutex struct {
	state   uint32
	sema    uint32
	waiters uint32
	unfair  sync.UnfairMutex
	address bool
}

func (m *chanMutex) init() {
	// Pick the backend before the mutex is published. A mutex initialized
	// before address wait is available keeps using os_unfair_lock.
	m.address = chanAddressWaitAvailable()
}

func (m *chanMutex) Lock() {
	if !m.address {
		m.unfair.Lock()
		return
	}
	if _, ok := atomic.CompareAndExchange(&m.state, uint32(0), chanMutexLocked); ok {
		return
	}
	m.lockSlow()
}

func (m *chanMutex) Unlock() {
	if !m.address {
		m.unfair.Unlock()
		return
	}
	prev := atomic.Sub(&m.state, chanMutexLocked)
	if prev == chanMutexLocked {
		return
	}
	m.unlockSlow(prev - chanMutexLocked)
}

func (m *chanMutex) semaAcquire() {
	for {
		v := atomic.Load(&m.sema)
		if v != 0 {
			if _, ok := atomic.CompareAndExchange(&m.sema, v, v-1); ok {
				return
			}
			continue
		}
		atomic.Add(&m.waiters, uint32(1))
		if v = atomic.Load(&m.sema); v != 0 {
			atomic.Sub(&m.waiters, uint32(1))
			continue
		}
		chanAddressWaitVal(&m.sema, 0)
		atomic.Sub(&m.waiters, uint32(1))
	}
}

func (m *chanMutex) semaRelease() {
	atomic.Add(&m.sema, uint32(1))
	if atomic.Load(&m.waiters) != 0 {
		chanAddressNotify(&m.sema)
	}
}

func (m *chanMutex) lockSlow() {
	var waitStart uint64
	awoke := false
	iter := 0
	starving := false
	old := atomic.Load(&m.state)
	for {
		if old&(chanMutexLocked|chanMutexStarving) == chanMutexLocked && iter < 4 && chanIsMultiCPU() {
			if !awoke && old&chanMutexWoken == 0 && old>>chanMutexWaiterShift != 0 {
				if _, ok := atomic.CompareAndExchange(&m.state, old, old|chanMutexWoken); ok {
					awoke = true
				}
			}
			for s := 0; s < 8; s++ {
				chanSignalSpinHint()
			}
			iter++
			old = atomic.Load(&m.state)
			continue
		}
		next := old
		if old&chanMutexStarving == 0 {
			next |= chanMutexLocked
		}
		if old&(chanMutexLocked|chanMutexStarving) != 0 {
			next += chanMutexWaiterInc
		}
		if starving && old&chanMutexLocked != 0 {
			next |= chanMutexStarving
		}
		if awoke {
			if next&chanMutexWoken == 0 {
				panic("chanMutex: inconsistent mutex state")
			}
			next &^= chanMutexWoken
		}
		if cur, ok := atomic.CompareAndExchange(&m.state, old, next); ok {
			if old&(chanMutexLocked|chanMutexStarving) == 0 {
				return
			}
			if waitStart == 0 {
				waitStart = chanClockNsec(chanClockUptimeRaw)
			}
			m.semaAcquire()
			starving = starving || (chanClockNsec(chanClockUptimeRaw)-waitStart) > chanMutexStarveThreshNs
			old = atomic.Load(&m.state)
			if old&chanMutexStarving != 0 {
				if old&(chanMutexLocked|chanMutexWoken) != 0 || old>>chanMutexWaiterShift == 0 {
					panic("chanMutex: inconsistent starving mutex state")
				}
				delta := int32(chanMutexLocked) - int32(chanMutexWaiterInc)
				if !starving || old>>chanMutexWaiterShift == 1 {
					delta -= int32(chanMutexStarving)
				}
				atomic.Add(&m.state, uint32(delta))
				return
			}
			awoke = true
			iter = 0
		} else {
			old = cur
		}
	}
}

func (m *chanMutex) unlockSlow(newState uint32) {
	if (newState+chanMutexLocked)&chanMutexLocked == 0 {
		panic("chanMutex: unlock of unlocked mutex")
	}
	if newState&chanMutexStarving == 0 {
		old := newState
		for {
			if old>>chanMutexWaiterShift == 0 || old&(chanMutexLocked|chanMutexWoken|chanMutexStarving) != 0 {
				return
			}
			next := (old - chanMutexWaiterInc) | chanMutexWoken
			cur, ok := atomic.CompareAndExchange(&m.state, old, next)
			if ok {
				m.semaRelease()
				return
			}
			old = cur
		}
	} else {
		m.semaRelease()
	}
}

const chanSignalLLGoFiles = "; _wrap/chan_sync_darwin.c"

//go:linkname bindChanAddressWait C.llgo_bind_channel_address_wait
func bindChanAddressWait() int32

//go:linkname chanAddressWait C.llgo_channel_address_wait
func chanAddressWait(notified *uint32, expected uint32) int32

//go:linkname chanAddressWake C.llgo_channel_address_wake
func chanAddressWake(notified *uint32) int32

//go:linkname chanAddressWakeAll C.llgo_channel_address_wake_all
func chanAddressWakeAll(notified *uint32) int32

var chanAddressWaitEnabled uint32

func chanAddressWaitInit() {
	if bindChanAddressWait() != 0 {
		atomic.Store(&chanAddressWaitEnabled, 1)
	}
}

func chanAddressWaitAvailable() bool {
	return atomic.Load(&chanAddressWaitEnabled) != 0
}

func chanAddressSleep(notified *uint32) {
	for atomic.Load(notified) == sigSleeping {
		if chanAddressWait(notified, sigSleeping) < 0 {
			switch syscall.Errno(os.Errno()) {
			case syscall.EINTR:
			case syscall.ENOMEM, syscall.EFAULT:
				c.Usleep(100)
			default:
				panic("channel address wait failed")
			}
		}
	}
}

func chanAddressWaitVal(addr *uint32, expected uint32) {
	if atomic.Load(addr) != expected {
		return
	}
	if chanAddressWait(addr, expected) < 0 {
		switch syscall.Errno(os.Errno()) {
		case syscall.EINTR:
		case syscall.ENOMEM, syscall.EFAULT:
			c.Usleep(100)
		default:
			panic("channel address wait failed")
		}
	}
}

//llgo:cdecl
func parkIdleBlockingDarwinAddress(arg unsafe.Pointer) unsafe.Pointer {
	chanAddressSleep((*uint32)(arg))
	return nil
}

func chanAddressSleepIdle(notified *uint32) {
	mPoolDoBlocking(parkIdleBlockingDarwinAddress, unsafe.Pointer(notified))
}

func chanAddressNotify(notified *uint32) {
	// ENOENT means the waiter has not entered (or already left) the kernel wait
	// on notified; publishing the new state before calling wake ensures it
	// observes the notification safely.
	if chanAddressWake(notified) < 0 && syscall.Errno(os.Errno()) != syscall.ENOENT {
		panic("channel address wake failed")
	}
}

func chanAddressNotifyAll(notified *uint32) {
	if chanAddressWakeAll(notified) < 0 && syscall.Errno(os.Errno()) != syscall.ENOENT {
		panic("channel address wake all failed")
	}
}

//llgo:cdecl
func parkIdleBlockingDarwinCond(arg unsafe.Pointer) unsafe.Pointer {
	s := (*chanSignal)(arg)
	s.cond.Wait(&s.mutex)
	return nil
}

func chanCondSleepIdle(s *chanSignal) {
	mPoolDoBlocking(parkIdleBlockingDarwinCond, unsafe.Pointer(s))
}
