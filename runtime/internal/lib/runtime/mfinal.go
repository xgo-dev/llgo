//go:build !nogc && !wasm && !(baremetal && llgo.baremetal.stdio) && (!hybridgc || !(darwin || linux) || !(amd64 || arm64) || baremetal)

// Copyright 2009 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license.
// See LICENSES/Go-BSD-3-Clause.txt at this module root for license terms.

// Garbage collector: finalizers and block profiling.

package runtime

import (
	"unsafe"

	"github.com/xgo-dev/llgo/runtime/abi"
	"github.com/xgo-dev/llgo/runtime/internal/clite/bdwgc"
	"github.com/xgo-dev/llgo/runtime/internal/ffi"
	llruntime "github.com/xgo-dev/llgo/runtime/internal/runtime"
	psync "github.com/xgo-dev/llgo/runtime/internal/sync"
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

type finalizerEntry struct {
	fn          eface          // _type is nil for a compiler-proven Go closure
	sig         *ffi.Signature // retains the conservatively allocated return-type graph
	argTypes    []*ffi.Type    // owns the backing storage referenced by sig.ArgTypes
	retSize     uintptr
	arg         unsafe.Pointer // object pointer or preallocated interface header
	key         uintptr
	offset      uintptr // logical object offset within its collector allocation
	next        *finalizerEntry
	prevFn      bdwgc.FinalizerFunc
	prevCb      unsafe.Pointer
	state       int32
	explicitEnv bool
}

var finalizerState struct {
	once       psync.Once
	registryMu psync.Mutex // protects m
	queueMu    psync.Mutex // protects queue state and callback argument publication
	ready      psync.Cond
	m          map[uintptr]*finalizerEntry
	head       *finalizerEntry
	tail       *finalizerEntry
	invoke     func(*finalizerEntry, bool) // installed by generic registrations under registryMu
}

func initFinalizerState() {
	finalizerState.registryMu.Init(nil)
	finalizerState.queueMu.Init(nil)
	finalizerState.ready.Init(nil)
	finalizerState.m = make(map[uintptr]*finalizerEntry)
	llruntime.SynctestOutside(func() {
		started := make(chan struct{})
		go runFinalizers(started)
		<-started
	})
}

func SetFinalizer(obj any, finalizer any) {
	objFace := (*eface)(unsafe.Pointer(&obj))
	if objFace._type == nil {
		throw("runtime.SetFinalizer: first argument is nil")
	}
	if objFace._type.Kind() != abi.Pointer {
		throw("runtime.SetFinalizer: first argument is " + objFace._type.String() + ", not pointer")
	}
	objPtr := ifacePointerData(objFace)
	if objPtr == nil {
		throw("runtime.SetFinalizer: first argument is nil")
	}

	base, key := clearFinalizer(objPtr, callFinalizer)
	finalizerFace := (*eface)(unsafe.Pointer(&finalizer))
	if finalizerFace._type == nil {
		return
	}
	ft := finalizerFuncType(finalizerFace._type)
	if ft == nil {
		throw("runtime.SetFinalizer: second argument is " + finalizerFace._type.String() + ", not a function")
	}
	if ft.Variadic() {
		throw("runtime.SetFinalizer: cannot pass " + objFace._type.String() + " to finalizer " + finalizerFace._type.String() + " because dotdotdot")
	}
	if ft.InCount != 1 {
		throw("runtime.SetFinalizer: cannot pass " + objFace._type.String() + " to finalizer " + finalizerFace._type.String())
	}
	argFFIType, interfaceTypeOrItab, ok := prepareFinalizerArgument(objFace._type, ft.In()[0])
	if !ok {
		throw("runtime.SetFinalizer: cannot pass " + objFace._type.String() + " to finalizer " + finalizerFace._type.String())
	}
	c := decodeCallback(finalizerFace)
	explicitEnv := c.env != nil && ffi.ClosureEnvExplicit
	sig, argTypes, retSize := newFinalizerFFISignature(ft, explicitEnv, argFFIType)
	entry := &finalizerEntry{
		fn: *finalizerFace, sig: sig, argTypes: argTypes, explicitEnv: explicitEnv,
		retSize: retSize,
	}
	if interfaceTypeOrItab != nil {
		entry.state = finalizerInterfaceState
		entry.arg = unsafe.Pointer(&finalizerInterfaceArg{typeOrItab: interfaceTypeOrItab})
	}
	registerFinalizer(base, objPtr, key, entry)
	KeepAlive(obj)
}

// llgoSetFinalizerPointer takes the data box of an exact Go closure selected
// by the compiler. A nil box clears the finalizer. The compiler emits only
// void and error results for this native entry point.
func llgoSetFinalizerPointer(objPtr, fn unsafe.Pointer, resultSize uintptr) {
	if objPtr == nil {
		throw("runtime.SetFinalizer: first argument is nil")
	}
	base, key := clearFinalizer(objPtr, nil)
	if fn != nil {
		entry := &finalizerEntry{fn: eface{data: fn}, retSize: resultSize}
		registerFinalizer(base, objPtr, key, entry)
	}
	KeepAlive(objPtr)
}

func clearFinalizer(objPtr unsafe.Pointer, invoke func(*finalizerEntry, bool)) (base unsafe.Pointer, key uintptr) {
	// Register on the allocation base, but pass the original logical object
	// address to the finalizer for aligned allocations.
	base = bdwgc.Base(objPtr)
	if base == nil {
		base = objPtr
	}
	finalizerState.once.Do(initFinalizerState)
	key = hideFinalizerPtr(objPtr)
	finalizerState.registryMu.Lock()
	if invoke != nil && finalizerState.invoke == nil {
		finalizerState.invoke = invoke
	}
	if old := finalizerState.m[key]; old != nil {
		atomic.Store(&old.state, finalizerStopped)
		delete(finalizerState.m, key)
		restoreFinalizer(base, old)
	}
	finalizerState.registryMu.Unlock()
	return
}

func registerFinalizer(base, objPtr unsafe.Pointer, key uintptr, entry *finalizerEntry) {
	entry.key = key
	entry.offset = uintptr(objPtr) - uintptr(base)

	var oldFn bdwgc.FinalizerFunc
	var oldCb unsafe.Pointer
	bdwgc.RegisterFinalizer(base, setFinalizerCallback, unsafe.Pointer(entry), &oldFn, &oldCb)
	entry.prevFn = oldFn
	entry.prevCb = oldCb

	finalizerState.registryMu.Lock()
	finalizerState.m[key] = entry
	finalizerState.registryMu.Unlock()
}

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

func setFinalizerCallback(ptr unsafe.Pointer, cb unsafe.Pointer) {
	entry := (*finalizerEntry)(cb)
	if entry.prevFn != nil {
		entry.prevFn(ptr, entry.prevCb)
	}
	state := atomic.Load(&entry.state)
	if state == finalizerStopped {
		return
	}

	ptr = unsafe.Add(ptr, entry.offset)

	// GC_invoke_finalizers may run on several threads concurrently. BDWGC
	// releases its allocation lock before invoking client finalizers, including
	// from its default allocation-time path, so serialize queue publication
	// with the finalizer worker.
	// Do not acquire registryMu here: this callback may run during an allocation
	// made while registryMu is held.
	finalizerState.queueMu.Lock()
	// Keep the object alive until runFinalizers invokes the Go finalizer. The
	// mutex publishes these writes together with the queue entry.
	if state == finalizerInterfaceState {
		(*finalizerInterfaceArg)(entry.arg).data = ptr
	} else {
		entry.arg = ptr
	}
	entry.next = nil
	if finalizerState.tail == nil {
		finalizerState.head = entry
		finalizerState.tail = entry
	} else {
		finalizerState.tail.next = entry
		finalizerState.tail = entry
	}
	finalizerState.ready.Signal()
	finalizerState.queueMu.Unlock()
}

func restoreFinalizer(ptr unsafe.Pointer, entry *finalizerEntry) {
	var oldFn bdwgc.FinalizerFunc
	var oldCb unsafe.Pointer
	if entry.prevFn != nil {
		bdwgc.RegisterFinalizer(ptr, entry.prevFn, entry.prevCb, &oldFn, &oldCb)
		return
	}
	bdwgc.RegisterFinalizer(ptr, nil, nil, &oldFn, &oldCb)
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
