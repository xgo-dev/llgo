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

type finalizerInterfaceArg struct {
	typeOrItab unsafe.Pointer
	data       unsafe.Pointer
}

const (
	finalizerStopped        int32 = 1
	finalizerInterfaceState       = 2
)

type finalizerEntry struct {
	fn          any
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

	base := hybridgc.Base(c.Pointer(objPtr))
	if base == nil {
		base = objPtr
	}
	finalizerState.once.Do(initFinalizerState)
	key := hideFinalizerPtr(objPtr)

	finalizerState.registryMu.Lock()
	if old := finalizerState.m[key]; old != nil {
		atomic.Store(&old.state, finalizerStopped)
		delete(finalizerState.m, key)
		hybridgc.SetFinalizer(c.Pointer(base), nil, nil)
	}
	finalizerState.registryMu.Unlock()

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
	if len(ft.In) != 1 {
		throw("runtime.SetFinalizer: cannot pass " + objFace._type.String() + " to finalizer " + finalizerFace._type.String())
	}
	argFFIType, interfaceTypeOrItab, ok := prepareFinalizerArgument(objFace._type, ft.In[0])
	if !ok {
		throw("runtime.SetFinalizer: cannot pass " + objFace._type.String() + " to finalizer " + finalizerFace._type.String())
	}
	cb := decodeCallback(finalizerFace)
	explicitEnv := cb.env != nil && ffi.ClosureEnvExplicit
	sig, argTypes, retSize := newFinalizerFFISignature(ft, explicitEnv, argFFIType)
	entry := &finalizerEntry{
		fn: finalizer, sig: sig, argTypes: argTypes, explicitEnv: explicitEnv,
		retSize: retSize, key: key, offset: uintptr(objPtr) - uintptr(base),
	}
	if interfaceTypeOrItab != nil {
		entry.state = finalizerInterfaceState
		entry.arg = unsafe.Pointer(&finalizerInterfaceArg{typeOrItab: interfaceTypeOrItab})
	}
	hybridgc.SetFinalizer(c.Pointer(base), setFinalizerCallbackHybrid, c.Pointer(entry))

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
	face := (*eface)(unsafe.Pointer(&entry.fn))
	cb := decodeCallback(face)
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
		ffi.Call(entry.sig, cb.code, ret, arg)
	} else if entry.explicitEnv {
		ffi.CallWithEnv(entry.sig, cb.code, cb.env, ret, unsafe.Pointer(&cb.env), arg)
	} else {
		ffi.CallWithEnv(entry.sig, cb.code, cb.env, ret, arg)
	}
	// Scrub the address-taken argument slot so -O3/-lto inlining into
	// runFinalizers cannot leave the finalized object pinned on the idle
	// worker's conservatively scanned stack frame.
	atomic.Store(&ptr, nil)
	KeepAlive(entry.fn)
	KeepAlive(entry.sig)
	KeepAlive(entry.argTypes)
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

		finalizerState.registryMu.Lock()
		if finalizerState.m[entry.key] == entry {
			delete(finalizerState.m, entry.key)
		}
		finalizerState.registryMu.Unlock()

		state := atomic.Load(&entry.state)
		if state != finalizerStopped {
			llruntime.MarkUserGoroutine()
			callFinalizer(entry, state == finalizerInterfaceState)
			llruntime.MarkSystemGoroutine()
		}
		if state == finalizerInterfaceState && entry.arg != nil {
			atomic.Store(&(*finalizerInterfaceArg)(entry.arg).data, nil)
		}
		atomic.Store(&entry.arg, nil)
		entry = nil
		llruntime.ScrubStack()
	}
}

func hideFinalizerPtr(ptr unsafe.Pointer) uintptr {
	return ^uintptr(ptr)
}
