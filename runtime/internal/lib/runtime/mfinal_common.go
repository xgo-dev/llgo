//go:build !nogc && !wasm && !(baremetal && llgo.baremetal.stdio)

// Copyright 2009 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license.
// See LICENSES/Go-BSD-3-Clause.txt at this module root for license terms.

// Garbage collector: finalizers and block profiling.

package runtime

import (
	"unsafe"

	"github.com/xgo-dev/llgo/runtime/abi"
	"github.com/xgo-dev/llgo/runtime/internal/ffi"
	llruntime "github.com/xgo-dev/llgo/runtime/internal/runtime"
	"github.com/xgo-dev/llgo/runtime/internal/sync/atomic"
)

type finalizerInterfaceArg struct {
	typeOrItab unsafe.Pointer
	data       unsafe.Pointer
}

const (
	finalizerStopped        int32 = 1
	finalizerInterfaceState       = 2
)

func prepareFinalizerArgument(objType, argType *abi.Type) (*ffi.Type, unsafe.Pointer, bool) {
	if argType == objType {
		return ffi.TypePointer, nil, true
	}
	switch argType.Kind() {
	case abi.Pointer:
		if (argType.Uncommon() == nil || objType.Uncommon() == nil) && argType.Elem() == objType.Elem() {
			return ffi.TypePointer, nil, true
		}
	case abi.Interface:
		if llruntime.Implements(argType, objType) {
			interfaceType := argType.InterfaceType()
			typeOrItab := unsafe.Pointer(objType)
			if len(interfaceType.Methods) != 0 {
				typeOrItab = unsafe.Pointer(llruntime.NewItab(interfaceType, objType))
			}
			return ffi.TypeInterface, typeOrItab, true
		}
	}
	return nil, nil, false
}

func ifacePointerData(e *eface) unsafe.Pointer {
	if e._type.IsDirectIface() {
		return e.data
	}
	return *(*unsafe.Pointer)(e.data)
}

func finalizerFuncType(t *abi.Type) *abi.FuncType {
	return callbackFuncType(t)
}

//go:noinline
func callFinalizer(entry *finalizerEntry, hasInterfaceArg bool) {
	face := &entry.fn
	c := decodeCallback(face)
	var ret unsafe.Pointer
	if entry.retSize != 0 {
		ret = llruntime.AllocU(entry.retSize)
	}
	var ptr unsafe.Pointer
	arg := entry.arg
	if !hasInterfaceArg {
		ptr = entry.arg
		arg = unsafe.Pointer(&ptr)
	}
	if face._type.HasNativeLayout() {
		ffi.Call(entry.sig, c.code, ret, arg)
	} else if entry.explicitEnv {
		ffi.CallWithEnv(entry.sig, c.code, c.env, ret, unsafe.Pointer(&c.env), arg)
	} else {
		ffi.CallWithEnv(entry.sig, c.code, c.env, ret, arg)
	}
	// Clear the address-taken argument box so conservative scanning cannot keep
	// the finalized object (or anything reachable from it) alive while idle.
	atomic.Store(&ptr, nil)
	KeepAlive(entry.fn)
	KeepAlive(entry.sig)
	KeepAlive(entry.argTypes)
}

func runFinalizers(started chan struct{}) {
	llruntime.MarkSystemGoroutine()
	close(started)
	for {
		finalizerState.queueMu.Lock()
		for finalizerState.head == nil {
			finalizerState.ready.Wait(&finalizerState.queueMu)
		}
		entry := finalizerState.head
		finalizerState.head = entry.next
		if finalizerState.head == nil {
			finalizerState.tail = nil
		}
		entry.next = nil
		finalizerState.queueMu.Unlock()

		// A later SetFinalizer may already have installed a replacement entry
		// for the same object key; do not delete that newer entry.
		finalizerState.registryMu.Lock()
		invoke := finalizerState.invoke
		if finalizerState.m[entry.key] == entry {
			delete(finalizerState.m, entry.key)
		}
		finalizerState.registryMu.Unlock()

		state := atomic.Load(&entry.state)
		if state != finalizerStopped {
			llruntime.MarkUserGoroutine()
			if entry.fn._type != nil {
				invoke(entry, state == finalizerInterfaceState)
			} else if entry.retSize == 0 {
				(*(*func(unsafe.Pointer))(entry.fn.data))(entry.arg)
			} else {
				_ = (*(*func(unsafe.Pointer) error)(entry.fn.data))(entry.arg)
			}
			llruntime.MarkSystemGoroutine()
		}
		// A finalizerEntry is registered and dequeued at most once, so no
		// callback can race this release of its retained argument.
		if state == finalizerInterfaceState && entry.arg != nil {
			atomic.Store(&(*finalizerInterfaceArg)(entry.arg).data, nil)
		}
		atomic.Store(&entry.arg, nil)
		entry = nil
		// Scrub callFinalizer's dead stack frame and volatile registers before
		// parking in ready.Wait so GC_do_blocking cannot conservatively pin the
		// just-finalized object (and any objects reachable from it).
		llruntime.ScrubStack()
	}
}

func hideFinalizerPtr(ptr unsafe.Pointer) uintptr {
	return ^uintptr(ptr)
}
