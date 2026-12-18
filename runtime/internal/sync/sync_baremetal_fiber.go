//go:build baremetal && !llgo.singlecontext

package sync

import (
	_ "unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
)

//go:linkname fiberGosched github.com/xgo-dev/llgo/runtime/internal/runtime.Gosched
func fiberGosched()

// Bare-metal fiber targets link newlib's libnosys pthread stubs where
// pthread_once returns -1 without invoking the callback. Implement the
// runtime's internal sync primitives directly on the single-core cooperative
// fiber model (mirrors sync_cortexqemu_mutex.go).

func pthreadMutexInit(m *Mutex, _ *MutexAttr) c.Int {
	m.unused[0] = 0
	return 0
}

func pthreadMutexDestroy(m *Mutex) c.Int {
	return pthreadMutexInit(m, nil)
}

func pthreadMutexLock(m *Mutex) c.Int {
	m.unused[0] = 1
	return 0
}

func pthreadMutexTryLock(m *Mutex) c.Int {
	if m.unused[0] != 0 {
		return 1
	}
	m.unused[0] = 1
	return 0
}

func pthreadMutexUnlock(m *Mutex) c.Int {
	m.unused[0] = 0
	return 0
}

func (o *Once) Do(f OnceFunc) c.Int {
	for o.unused[0] == 1 {
		fiberGosched()
	}
	if o.unused[0] == 2 {
		return 0
	}
	o.unused[0] = 1
	f()
	o.unused[0] = 2
	return 0
}

func pthreadCondInit(_ *Cond, _ *CondAttr) c.Int      { return 0 }
func pthreadCondDestroy(_ *Cond) c.Int                { return 0 }
func pthreadCondSignal(_ *Cond) c.Int                 { return 0 }
func pthreadCondBroadcast(_ *Cond) c.Int              { return 0 }
func pthreadCondWait(_ *Cond, _ *Mutex) c.Int         { return 0 }
