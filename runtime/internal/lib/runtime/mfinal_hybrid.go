//go:build (darwin || linux) && (amd64 || arm64) && !nogc && !baremetal && hybridgc

// Copyright 2009 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license.
// See LICENSES/Go-BSD-3-Clause.txt at this module root for license terms.

package runtime

import (
	"unsafe"

	"github.com/xgo-dev/llgo/runtime/abi"
	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	"github.com/xgo-dev/llgo/runtime/internal/clite/hybridgc"
	"github.com/xgo-dev/llgo/runtime/internal/ffi"
	llruntime "github.com/xgo-dev/llgo/runtime/internal/runtime"
	psync "github.com/xgo-dev/llgo/runtime/internal/sync"
	"github.com/xgo-dev/llgo/runtime/internal/sync/atomic"
)

type finalizerEntry struct {
	fn          eface // _type is nil for a compiler-proven Go closure
	sig         *ffi.Signature
	argTypes    []*ffi.Type
	retSize     uintptr
	arg         unsafe.Pointer
	key         uintptr
	offset      uintptr
	next        *finalizerEntry
	state       int32
	explicitEnv bool
}

var finalizerState struct {
	once       psync.Once
	registryMu psync.Mutex
	queueMu    psync.Mutex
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
	cb := decodeCallback(finalizerFace)
	explicitEnv := cb.env != nil && ffi.ClosureEnvExplicit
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
	base = hybridgc.Base(c.Pointer(objPtr))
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
		hybridgc.SetFinalizer(c.Pointer(base), nil, nil)
	}
	finalizerState.registryMu.Unlock()
	return
}

func registerFinalizer(base, objPtr unsafe.Pointer, key uintptr, entry *finalizerEntry) {
	entry.key = key
	entry.offset = uintptr(objPtr) - uintptr(base)
	hybridgc.SetFinalizer(c.Pointer(base), setFinalizerCallbackHybrid, c.Pointer(entry))

	finalizerState.registryMu.Lock()
	finalizerState.m[key] = entry
	finalizerState.registryMu.Unlock()
}

//llgo:cdecl
func setFinalizerCallbackHybrid(ptr c.Pointer, cb c.Pointer) {
	entry := (*finalizerEntry)(cb)
	state := atomic.Load(&entry.state)
	if state == finalizerStopped {
		return
	}

	objPtr := unsafe.Add(ptr, entry.offset)
	hybridgc.ShadePtr(objPtr)

	finalizerState.queueMu.Lock()
	if state == finalizerInterfaceState {
		(*finalizerInterfaceArg)(entry.arg).data = objPtr
	} else {
		entry.arg = objPtr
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
