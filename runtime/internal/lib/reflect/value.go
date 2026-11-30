/*
 * Copyright (c) 2024 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

// Copyright 2009 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license.
// See LICENSES/Go-BSD-3-Clause.txt at this module root for license terms.

package reflect

import (
	"errors"
	"math"
	"unsafe"

	"github.com/xgo-dev/llgo/runtime/abi"
	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	"github.com/xgo-dev/llgo/runtime/internal/clite/bitcast"
	"github.com/xgo-dev/llgo/runtime/internal/ffi"
	"github.com/xgo-dev/llgo/runtime/internal/runtime"
	"github.com/xgo-dev/llgo/runtime/internal/runtime/goarch"
)

// Value is the reflection interface to a Go value.
//
// Not all methods apply to all kinds of values. Restrictions,
// if any, are noted in the documentation for each method.
// Use the Kind method to find out the kind of value before
// calling kind-specific methods. Calling a method
// inappropriate to the kind of type causes a run time panic.
//
// The zero Value represents no value.
// Its IsValid method returns false, its Kind method returns Invalid,
// its String method returns "<invalid Value>", and all other methods panic.
// Most functions and methods never return an invalid value.
// If one does, its documentation states the conditions explicitly.
//
// A Value can be used concurrently by multiple goroutines provided that
// the underlying Go value can be used concurrently for the equivalent
// direct operations.
//
// To compare two Values, compare the results of the Interface method.
// Using == on two Values does not compare the underlying values
// they represent.
type Value struct {
	// typ_ holds the type of the value represented by a Value.
	// Access using the typ method to avoid escape of v.
	typ_ *abi.Type

	// Pointer-valued data or, if flagIndir is set, pointer to data.
	// Valid when either flagIndir is set or typ.pointers() is true.
	ptr unsafe.Pointer

	// flag holds metadata about the value.
	//
	// The lowest five bits give the Kind of the value, mirroring typ.Kind().
	//
	// The next set of bits are flag bits:
	//	- flagStickyRO: obtained via unexported not embedded field, so read-only
	//	- flagEmbedRO: obtained via unexported embedded field, so read-only
	//	- flagIndir: val holds a pointer to the data
	//	- flagAddr: v.CanAddr is true (implies flagIndir and ptr is non-nil)
	//	- flagMethod: v is a method value.
	// If ifaceIndir(typ), code can assume that flagIndir is set.
	//
	// Two layout bits distinguish native callback storage from ordinary Go
	// storage on Memory32. The remaining bits give method numbers.
	// If flag.kind() != Func, code can assume that flagMethod is unset.
	flag

	// A method value represents a curried method invocation
	// like r.Read for some receiver r. The typ+val+flag bits describe
	// the receiver r, but the flag's Kind bits say Func (methods are
	// functions), and the top bits of the flag give the method number
	// in r's type's method table.
}

type flag uintptr

const (
	flagKindWidth           = 5 // there are 27 kinds
	flagKindMask       flag = 1<<flagKindWidth - 1
	flagStickyRO       flag = 1 << 5
	flagEmbedRO        flag = 1 << 6
	flagIndir          flag = 1 << 7
	flagAddr           flag = 1 << 8
	flagMethod         flag = 1 << 9
	flagNarrowCallback flag = 1 << 10 // storage in a native record or array
	flagWideCallback   flag = 1 << 11 // storage known to have full-width Go slots
	flagCallbackSlot        = flagNarrowCallback | flagWideCallback
	flagMethodShift         = 12
	flagRO             flag = flagStickyRO | flagEmbedRO
)

func (f flag) kind() Kind {
	return Kind(f & flagKindMask)
}

func (f flag) ro() flag {
	if f&flagRO != 0 {
		return flagStickyRO
	}
	return 0
}

func (v Value) typ() *abi.Type {
	// Types are either static (for compiler-created types) or
	// heap-allocated but always reachable (for reflection-created
	// types, held in the central map). So there is no need to
	// escape types. noescape here help avoid unnecessary escape
	// of v.
	return (*abi.Type)(unsafe.Pointer(v.typ_))
}

// A named native callback can refer to a field in a C record. Even when
// ordinary Go pointer slots are wider, only the native pointer belongs to it.
//
//llgo:cdecl
type nativeFuncSlot struct{ entry unsafe.Pointer }

const wideGoCallbackSlots = unsafe.Sizeof(nativeFuncSlot{}) < unsafe.Sizeof(uintptr(0))

// A C record or a native array anywhere in the element type packs callback
// pointers. Ordinary Go arrays use full-width slots for those same callbacks.
func callbackLayout(typ *abi.Type, native bool) (packedBytes uintptr, slot flag) {
	if !wideGoCallbackSlots {
		return 0, 0
	}
	size := unsafe.Sizeof(nativeFuncSlot{})
	for typ.Kind() == abi.Array {
		arr := typ.ArrayType()
		native = native || typ.HasName() && typ.HasNativeLayout()
		size *= arr.Len
		typ = arr.Elem
	}
	if size == 0 || typ.Kind() != abi.Func || !typ.HasNativeLayout() {
		return 0, 0
	}
	if native {
		return size, flagNarrowCallback
	}
	return size, flagWideCallback
}

func callbackSlotFlag(typ *abi.Type, native bool) flag {
	_, slot := callbackLayout(typ, native)
	return slot
}

func (v Value) callbackElement(typ *abi.Type) (uintptr, flag) {
	if !wideGoCallbackSlots {
		return typ.Size(), 0
	}
	slot := v.flag & flagCallbackSlot
	if slot != flagWideCallback {
		native := slot == flagNarrowCallback || v.kind() == Array && v.typ().HasName() && v.typ().HasNativeLayout()
		if size, layout := callbackLayout(typ, native); layout == flagNarrowCallback {
			return size, layout
		}
	}
	return typ.Size(), slot
}

func (v Value) narrowNativeFunc() bool {
	// A separately boxed pointer may refer to a field in a C record. Only a
	// known Go slot owns the padding above its native entry.
	return wideGoCallbackSlots && v.flag&flagWideCallback == 0 && v.kind() == Func &&
		v.typ().Kind() == abi.Func && v.typ().HasNativeLayout()
}

// Addr preserves the packed slot for Elem. A Go *Callback expects a full-width slot.
func (v Value) pointsToPackedCallback() bool {
	return wideGoCallbackSlots && v.flag&flagNarrowCallback != 0 &&
		v.kind() == Pointer && v.typ().Elem().Kind() == abi.Func
}

func (v Value) mustNotPointToPackedCallback() {
	if v.pointsToPackedCallback() {
		panic("reflect: cannot use a Go pointer to a packed callback")
	}
}

// goValue gives packed callbacks the storage expected by their Go type.
// A Go slice cannot retain a native callback stride, so materialize its full
// capacity before exposing it outside reflection.
func (v Value) goValue() Value {
	if !wideGoCallbackSlots {
		return v
	}
	switch v.kind() {
	case Pointer:
		v.mustNotPointToPackedCallback()
	case Func:
		if v.narrowNativeFunc() && v.flag&flagIndir != 0 {
			v.ptr = (*nativeFuncSlot)(v.ptr).entry
			v.flag &^= flagIndir | flagAddr | flagCallbackSlot
		}
	case Array:
		if size, slot := v.callbackElement(v.typ()); slot == flagNarrowCallback && size != v.typ().Size() {
			out := New(toType(v.typ())).Elem()
			out.setCallbackArray(v)
			out.flag = out.flag&^flagAddr | v.flag.ro()
			return out
		}
	case Slice:
		elem := physicalType(v.typ().Elem())
		if v.flag&flagNarrowCallback != 0 && callbackSlotFlag(elem, false) == flagWideCallback {
			sh := (*unsafeheaderSlice)(v.ptr)
			out := MakeSlice(toType(v.typ()), sh.Len, sh.Cap)
			// Access checks belong to the caller; internal interface packing
			// also handles values obtained from unexported fields.
			src := v
			src.flag &^= flagRO
			copyElements(out.Slice(0, sh.Cap), src.Slice(0, sh.Cap), sh.Cap)
			out.flag |= v.flag.ro()
			return out
		}
	}
	return v
}

// pointer returns the underlying pointer represented by v.
// v.Kind() must be Pointer, Map, Chan, Func, or UnsafePointer
// if v.Kind() == Pointer, the base type must not be not-in-heap.
func (v Value) pointer() unsafe.Pointer {
	if v.typ_.IsClosure() {
		return v.ptr
	}
	if v.typ().Size() != goarch.PtrSize || !v.typ().Pointers() {
		panic("can't call pointer on a non-pointer Value")
	}
	if v.flag&flagIndir != 0 {
		return *(*unsafe.Pointer)(v.ptr)
	}
	return v.ptr
}

// packEface converts v to the empty interface.
func packEface(v Value) any {
	t := v.typ()
	var i any
	e := (*emptyInterface)(unsafe.Pointer(&i))
	e.word = packEfaceData(v)
	// Now, fill in the type portion. We're very careful here not
	// to have any operation between the e.word and e.typ assignments
	// that would let the garbage collector observe the partially-built
	// interface value.
	e.typ = t
	return i
}

// packEfaceData packs the data word of an empty interface for packEface and
// TypeAssert, normalizing callback storage and copying addressable values.
func packEfaceData(v Value) unsafe.Pointer {
	v = v.goValue()
	t := v.typ()
	switch {
	case t.IfaceIndir():
		if v.flag&flagIndir == 0 {
			panic("bad indir")
		}
		ptr := v.ptr
		if v.flag&flagAddr != 0 {
			c := unsafe_New(t)
			typedmemmove(t, c, ptr)
			ptr = c
		}
		return ptr
	case v.flag&flagIndir != 0:
		if wideGoCallbackSlots && t.Size() < unsafe.Sizeof(uintptr(0)) {
			// A direct-interface native aggregate may own only a narrow slot.
			var ptr unsafe.Pointer
			c.Memcpy(unsafe.Pointer(&ptr), v.ptr, t.Size())
			return ptr
		}
		return *(*unsafe.Pointer)(v.ptr)
	default:
		return v.ptr
	}
}

// assertFunc matches a concrete assertion whose descriptors differ. An
// unqualified Go function needs a callable closure for a native alias entry.
func assertFunc(v Value, dst *abi.Type) Value {
	if dst.IsClosure() {
		if v.typ().IsClosure() && runtime.MatchesClosure(dst, v.typ()) {
			return v
		}
		if alias := v.typ().NativeFuncAlias(); alias != nil && toPublicType(dst) == v.Type() {
			return v.goValue().nativeAliasClosure(dst, alias)
		}
	}
	return Value{}
}

// unpackEface converts the empty interface i to a Value.
func unpackEface(i any) Value {
	e := (*emptyInterface)(unsafe.Pointer(&i))
	// NOTE: don't read e.word until we know whether it is really a pointer or not.
	t := e.typ
	if t == nil {
		return Value{}
	}
	f := flag(t.Kind())
	if t.IsClosure() {
		f = flag(Func)
	}
	if t.IfaceIndir() {
		f |= flagIndir
	}
	return Value{t, e.word, f}
}

// A ValueError occurs when a Value method is invoked on
// a Value that does not support it. Such cases are documented
// in the description of each method.
type ValueError struct {
	Method string
	Kind   Kind
}

func (e *ValueError) Error() string {
	if e.Kind == 0 {
		return "reflect: call of " + e.Method + " on zero Value"
	}
	return "reflect: call of " + e.Method + " on " + e.Kind.String() + " Value"
}

// valueMethodName returns the name of the exported calling method on Value.
func valueMethodName() string {
	/* TODO(xsw):
	var pc [5]uintptr
	n := runtime.Callers(1, pc[:])
	frames := runtime.CallersFrames(pc[:n])
	var frame runtime.Frame
	for more := true; more; {
		const prefix = "reflect.Value."
		frame, more = frames.Next()
		name := frame.Function
		if len(name) > len(prefix) && name[:len(prefix)] == prefix {
			methodName := name[len(prefix):]
			if len(methodName) > 0 && 'A' <= methodName[0] && methodName[0] <= 'Z' {
				return name
			}
		}
	}
	*/
	return "unknown method"
}

// emptyInterface is the header for an interface{} value.
type emptyInterface struct {
	typ  *abi.Type
	word unsafe.Pointer
}

// nonEmptyInterface is the header for an interface value with methods.
type nonEmptyInterface struct {
	// see ../runtime/iface.go:/Itab
	itab *struct {
		inter *abi.InterfaceType
		typ   *abi.Type
		hash  uint32     // copy of _type.hash. Used for type switches.
		fun   [1]uintptr // variable sized. fun[0]==0 means _type does not implement inter.
	}
	word unsafe.Pointer
}

// mustBe panics if f's kind is not expected.
// Making this a method on flag instead of on Value
// (and embedding flag in Value) means that we can write
// the very clear v.mustBe(Bool) and have it compile into
// v.flag.mustBe(Bool), which will only bother to copy the
// single important word for the receiver.
func (f flag) mustBe(expected Kind) {
	// TODO(mvdan): use f.kind() again once mid-stack inlining gets better
	if Kind(f&flagKindMask) != expected {
		panic(&ValueError{valueMethodName(), f.kind()})
	}
}

// mustBeExported panics if f records that the value was obtained using
// an unexported field.
func (f flag) mustBeExported() {
	if f == 0 || f&flagRO != 0 {
		f.mustBeExportedSlow()
	}
}

func (f flag) mustBeExportedSlow() {
	if f == 0 {
		panic(&ValueError{valueMethodName(), Invalid})
	}
	if f&flagRO != 0 {
		panic("reflect: " + valueMethodName() + " using value obtained using unexported field")
	}
}

// mustBeAssignable panics if f records that the value is not assignable,
// which is to say that either it was obtained using an unexported field
// or it is not addressable.
func (f flag) mustBeAssignable() {
	if f&flagRO != 0 || f&flagAddr == 0 {
		f.mustBeAssignableSlow()
	}
}

func (f flag) mustBeAssignableSlow() {
	if f == 0 {
		panic(&ValueError{valueMethodName(), Invalid})
	}
	// Assignable if addressable and not read-only.
	if f&flagRO != 0 {
		panic("reflect: " + valueMethodName() + " using value obtained using unexported field")
	}
	if f&flagAddr == 0 {
		panic("reflect: " + valueMethodName() + " using unaddressable value")
	}
}

// Equal reports true if v is equal to u.
// For two invalid values, Equal will report true.
// For an interface value, Equal will compare the value within the interface.
// Otherwise, If the values have different types, Equal will report false.
// Otherwise, for arrays and structs Equal will compare each element in order,
// and report false if it finds non-equal elements.
// During all comparisons, if values of the same type are compared,
// and the type is not comparable, Equal will panic.
func (v Value) Equal(u Value) bool {
	if v.Kind() == Interface {
		v = v.Elem()
	}
	if u.Kind() == Interface {
		u = u.Elem()
	}

	if !v.IsValid() || !u.IsValid() {
		return v.IsValid() == u.IsValid()
	}

	if v.Kind() != u.Kind() || v.Type() != u.Type() {
		return false
	}

	// Handle each Kind directly rather than calling valueInterface
	// to avoid allocating.
	switch v.Kind() {
	default:
		panic("reflect.Value.Equal: invalid Kind")
	case Bool:
		return v.Bool() == u.Bool()
	case Int, Int8, Int16, Int32, Int64:
		return v.Int() == u.Int()
	case Uint, Uint8, Uint16, Uint32, Uint64, Uintptr:
		return v.Uint() == u.Uint()
	case Float32, Float64:
		return v.Float() == u.Float()
	case Complex64, Complex128:
		return v.Complex() == u.Complex()
	case String:
		return v.String() == u.String()
	case Chan, Pointer, UnsafePointer:
		return v.Pointer() == u.Pointer()
	case Array:
		// u and v have the same type so they have the same length
		vl := v.Len()
		if vl == 0 {
			// panic on [0]func()
			if !v.Type().Elem().Comparable() {
				break
			}
			return true
		}
		for i := 0; i < vl; i++ {
			if !v.Index(i).Equal(u.Index(i)) {
				return false
			}
		}
		return true
	case Struct:
		// u and v have the same type so they have the same fields
		nf := v.NumField()
		for i := 0; i < nf; i++ {
			if !v.Field(i).Equal(u.Field(i)) {
				return false
			}
		}
		return true
	case Func, Map, Slice:
		break
	}
	panic("reflect.Value.Equal: values of type " + v.Type().String() + " are not comparable")
}

// Addr returns a pointer value representing the address of v.
// It panics if CanAddr() returns false.
// Addr is typically used to obtain a pointer to a struct field
// or slice element in order to call a method that requires a
// pointer receiver.
func (v Value) Addr() Value {
	if v.flag&flagAddr == 0 {
		panic("reflect.Value.Addr of unaddressable value")
	}
	// Preserve flagRO instead of using v.flag.ro() so that
	// v.Addr().Elem() is equivalent to v (#32772)
	fl := v.flag & (flagRO | flagCallbackSlot)
	return Value{ptrTo(v.typ()), v.ptr, fl | flag(Pointer)}
}

// Bool returns v's underlying value.
// It panics if v's kind is not Bool.
func (v Value) Bool() bool {
	// panicNotBool is split out to keep Bool inlineable.
	if v.kind() != Bool {
		v.panicNotBool()
	}
	if v.flag&flagIndir != 0 {
		return *(*bool)(v.ptr)
	}
	return uintptr(v.ptr) != 0
}

func (v Value) panicNotBool() {
	v.mustBe(Bool)
}

var bytesType = rtypeOf(([]byte)(nil))

// Bytes returns v's underlying value.
// It panics if v's underlying value is not a slice of bytes or
// an addressable array of bytes.
func (v Value) Bytes() []byte {
	// bytesSlow is split out to keep Bytes inlineable for unnamed []byte.
	if v.typ_ == bytesType { // ok to use v.typ_ directly as comparison doesn't cause escape
		return *(*[]byte)(v.ptr)
	}
	return v.bytesSlow()
}

func (v Value) bytesSlow() []byte {
	switch v.kind() {
	case Slice:
		if v.typ().Elem().Kind() != abi.Uint8 {
			panic("reflect.Value.Bytes of non-byte slice")
		}
		// Slice is always bigger than a word; assume flagIndir.
		return *(*[]byte)(v.ptr)
	case Array:
		if v.typ().Elem().Kind() != abi.Uint8 {
			panic("reflect.Value.Bytes of non-byte array")
		}
		if !v.CanAddr() {
			panic("reflect.Value.Bytes of unaddressable byte array")
		}
		p := (*byte)(v.ptr)
		n := int((*arrayType)(unsafe.Pointer(v.typ())).Len)
		return unsafe.Slice(p, n)
	}
	panic(&ValueError{"reflect.Value.Bytes", v.kind()})
}

// runes returns v's underlying value.
// It panics if v's underlying value is not a slice of runes (int32s).
func (v Value) runes() []rune {
	v.mustBe(Slice)
	if v.typ().Elem().Kind() != abi.Int32 {
		panic("reflect.Value.Bytes of non-rune slice")
	}
	// Slice is always bigger than a word; assume flagIndir.
	return *(*[]rune)(v.ptr)
}

// CanAddr reports whether the value's address can be obtained with Addr.
// Such values are called addressable. A value is addressable if it is
// an element of a slice, an element of an addressable array,
// a field of an addressable struct, or the result of dereferencing a pointer.
// If CanAddr returns false, calling Addr will panic.
func (v Value) CanAddr() bool {
	return v.flag&flagAddr != 0
}

// CanSet reports whether the value of v can be changed.
// A Value can be changed only if it is addressable and was not
// obtained by the use of unexported struct fields.
// If CanSet returns false, calling Set or any type-specific
// setter (e.g., SetBool, SetInt) will panic.
func (v Value) CanSet() bool {
	return v.flag&(flagAddr|flagRO) == flagAddr
}

// Cap returns v's capacity.
// It panics if v's Kind is not Array, Chan, Slice or pointer to Array.
func (v Value) Cap() int {
	// capNonSlice is split out to keep Cap inlineable for slice kinds.
	if v.kind() == Slice {
		return (*unsafeheaderSlice)(v.ptr).Cap
	}
	return v.capNonSlice()
}

func (v Value) capNonSlice() int {
	k := v.kind()
	switch k {
	case Array:
		return v.typ().Len()
	case Chan:
		return chancap(v.pointer())
	case Ptr:
		if v.typ().Elem().Kind() == abi.Array {
			return v.typ().Elem().Len()
		}
		panic("reflect: call of reflect.Value.Cap on ptr to non-array Value")
	}
	panic(&ValueError{"reflect.Value.Cap", v.kind()})
}

// Close closes the channel v.
// It panics if v's Kind is not Chan.
func (v Value) Close() {
	v.mustBe(Chan)
	v.mustBeExported()
	tt := (*chanType)(unsafe.Pointer(v.typ()))
	if ChanDir(tt.Dir)&SendDir == 0 {
		panic("reflect: close of receive-only channel")
	}
	if v.pointer() == nil {
		panic("close of nil channel")
	}
	runtime.ChanClose((*runtime.Chan)(v.pointer()))
}

// CanComplex reports whether Complex can be used without panicking.
func (v Value) CanComplex() bool {
	switch v.kind() {
	case Complex64, Complex128:
		return true
	default:
		return false
	}
}

// Complex returns v's underlying value, as a complex128.
// It panics if v's Kind is not Complex64 or Complex128
func (v Value) Complex() complex128 {
	k := v.kind()
	switch k {
	case Complex64:
		return complex128(*(*complex64)(v.ptr))
	case Complex128:
		return *(*complex128)(v.ptr)
	}
	panic(&ValueError{"reflect.Value.Complex", v.kind()})
}

// Elem returns the value that the interface v contains
// or that the pointer v points to.
// It panics if v's Kind is not Interface or Pointer.
// It returns the zero Value if v is nil.
func (v Value) Elem() Value {
	k := v.kind()
	switch k {
	case Interface:
		var eface any
		if v.typ().NumMethod() == 0 {
			eface = *(*any)(v.ptr)
		} else {
			eface = (any)(*(*interface {
				M()
			})(v.ptr))
		}
		x := unpackEface(eface)
		if x.flag != 0 {
			x.flag |= v.flag.ro()
		}
		return x
	case Pointer:
		ptr := v.ptr
		if v.flag&flagIndir != 0 {
			if ifaceIndir(v.typ()) {
				// This is a pointer to a not-in-heap object. ptr points to a uintptr
				// in the heap. That uintptr is the address of a not-in-heap object.
				// In general, pointers to not-in-heap objects can be total junk.
				// But Elem() is asking to dereference it, so the user has asserted
				// that at least it is a valid pointer (not just an integer stored in
				// a pointer slot). So let's check, to make sure that it isn't a pointer
				// that the runtime will crash on if it sees it during GC or write barriers.
				// Since it is a not-in-heap pointer, all pointers to the heap are
				// forbidden! That makes the test pretty easy.
				// See issue 48399.
				// if !verifyNotInHeapPtr(*(*uintptr)(ptr)) {
				// 	panic("reflect: reflect.Value.Elem on an invalid notinheap pointer")
				// }
			}
			ptr = *(*unsafe.Pointer)(ptr)
		}
		// The returned value's address is v's value.
		if ptr == nil {
			return Value{}
		}
		tt := (*ptrType)(unsafe.Pointer(v.typ()))
		typ, kind := funcElem(tt.Elem)
		fl := v.flag&(flagRO|flagCallbackSlot) | flagIndir | flagAddr
		fl |= flag(kind)
		return Value{typ, ptr, fl}
	}
	panic(&ValueError{"reflect.Value.Elem", v.kind()})
}

func ifaceIndir(typ *abi.Type) bool {
	return typ.IfaceIndir()
}

// Field returns the i'th field of the struct v.
// It panics if v's Kind is not Struct or i is out of range.
func (v Value) Field(i int) Value {
	if v.kind() != Struct {
		panic(&ValueError{"reflect.Value.Field", v.kind()})
	}
	tt := (*structType)(unsafe.Pointer(v.typ()))
	if uint(i) >= uint(len(tt.Fields)) {
		panic("reflect: Field index out of range")
	}
	field := &tt.Fields[i]
	typ, kind := funcElem(field.Typ)
	// Inherit permission bits from v, but clear flagEmbedRO.
	fl := v.flag&(flagStickyRO|flagIndir|flagAddr) | flag(kind)
	fl |= callbackSlotFlag(typ, tt.HasNativeLayout())
	// Using an unexported field forces flagRO.
	if !field.Exported() {
		if field.Embedded() {
			fl |= flagEmbedRO
		} else {
			fl |= flagStickyRO
		}
	}
	// Either flagIndir is set and v.ptr points at struct,
	// or flagIndir is not set and v.ptr is the actual struct data.
	// In the former case, we want v.ptr + offset.
	// In the latter case, we must have field.offset = 0,
	// so v.ptr + field.offset is still the correct address.
	ptr := add(v.ptr, field.Offset, "same as non-reflect &v.field")
	return Value{typ, ptr, fl}
}

// FieldByIndex returns the nested field corresponding to index.
// It panics if evaluation requires stepping through a nil
// pointer or a field that is not a struct.
func (v Value) FieldByIndex(index []int) Value {
	if len(index) == 1 {
		return v.Field(index[0])
	}
	v.mustBe(Struct)
	for i, x := range index {
		if i > 0 {
			if v.Kind() == Pointer && v.typ().Elem().Kind() == abi.Struct {
				if v.IsNil() {
					panic("reflect: indirection through nil pointer to embedded struct")
				}
				v = v.Elem()
			}
		}
		v = v.Field(x)
	}
	return v
}

// FieldByIndexErr returns the nested field corresponding to index.
// It returns an error if evaluation requires stepping through a nil
// pointer, but panics if it must step through a field that
// is not a struct.
func (v Value) FieldByIndexErr(index []int) (Value, error) {
	if len(index) == 1 {
		return v.Field(index[0]), nil
	}
	v.mustBe(Struct)
	for i, x := range index {
		if i > 0 {
			if v.Kind() == Ptr && v.typ().Elem().Kind() == abi.Struct {
				if v.IsNil() {
					return Value{}, errors.New("reflect: indirection through nil pointer to embedded struct field " + nameFor(v.typ().Elem()))
				}
				v = v.Elem()
			}
		}
		v = v.Field(x)
	}
	return v, nil
}

// FieldByName returns the struct field with the given name.
// It returns the zero Value if no field was found.
// It panics if v's Kind is not struct.
func (v Value) FieldByName(name string) Value {
	v.mustBe(Struct)
	if f, ok := toRType(v.typ()).FieldByName(name); ok {
		return v.FieldByIndex(f.Index)
	}
	return Value{}
}

// FieldByNameFunc returns the struct field with a name
// that satisfies the match function.
// It panics if v's Kind is not struct.
// It returns the zero Value if no field was found.
func (v Value) FieldByNameFunc(match func(string) bool) Value {
	if f, ok := toRType(v.typ()).FieldByNameFunc(match); ok {
		return v.FieldByIndex(f.Index)
	}
	return Value{}
}

// CanFloat reports whether Float can be used without panicking.
func (v Value) CanFloat() bool {
	switch v.kind() {
	case Float32, Float64:
		return true
	default:
		return false
	}
}

// Float returns v's underlying value, as a float64.
// It panics if v's Kind is not Float32 or Float64
func (v Value) Float() float64 {
	k := v.kind()
	if v.flag&flagIndir != 0 {
		switch k {
		case Float32:
			return float64(*(*float32)(v.ptr))
		case Float64:
			return *(*float64)(v.ptr)
		}
	} else {
		switch k {
		case Float32:
			return float64(bitcast.ToFloat32(int32(uintptr(v.ptr))))
		case Float64:
			if is64bit {
				return bitcast.ToFloat64(int64(uintptr(v.ptr)))
			} else {
				return *(*float64)(v.ptr)
			}
		}
	}
	panic(&ValueError{"reflect.Value.Float", v.kind()})
}

var uint8Type = rtypeOf(uint8(0))

// funcElem returns the in-memory type and public kind of an element.
func funcElem(typ *abi.Type) (*abi.Type, abi.Kind) {
	if typ.IsClosure() {
		return typ, abi.Func
	}
	return physicalType(typ), typ.Kind()
}

// Index returns v's i'th element.
// It panics if v's Kind is not Array, Slice, or String or i is out of range.
func (v Value) Index(i int) Value {
	switch v.kind() {
	case Slice:
		// Element flag same as Elem of Pointer.
		// Addressable, indirect, possibly read-only.
		s := (*unsafeheaderSlice)(v.ptr)
		if uint(i) >= uint(s.Len) {
			panic("reflect: slice index out of range")
		}
		tt := (*sliceType)(unsafe.Pointer(v.typ()))
		typ, kind := funcElem(tt.Elem)
		stride, slot := v.callbackElement(typ)
		val := arrayAt(s.Data, i, stride, "i < s.Len")
		fl := flagAddr | flagIndir | v.flag.ro() | flag(kind) | slot
		return Value{typ, val, fl}

	case String:
		s := (*unsafeheaderString)(v.ptr)
		if uint(i) >= uint(s.Len) {
			panic("reflect: string index out of range")
		}
		p := arrayAt(s.Data, i, 1, "i < s.Len")
		fl := v.flag.ro() | flag(Uint8) | flagIndir
		return Value{uint8Type, p, fl}

	case Array:
		tt := (*arrayType)(unsafe.Pointer(v.typ()))
		if uint(i) >= uint(tt.Len) {
			panic("reflect: array index out of range")
		}
		typ, kind := funcElem(tt.Elem)
		stride, slot := v.callbackElement(typ)
		fl := v.flag&(flagIndir|flagAddr) | v.flag.ro() | flag(kind) | slot
		offset := uintptr(i) * stride

		// Either flagIndir is set and v.ptr points at array,
		// or flagIndir is not set and v.ptr is the actual array data.
		// In the former case, we want v.ptr + offset.
		// In the latter case, we must be doing Index(0), so offset = 0,
		// so v.ptr + offset is still the correct address.
		val := add(v.ptr, offset, "same as &v[i], i < tt.len")
		return Value{typ, val, fl}
	}
	panic(&ValueError{"reflect.Value.Index", v.kind()})
}

// CanInt reports whether Int can be used without panicking.
func (v Value) CanInt() bool {
	switch v.kind() {
	case Int, Int8, Int16, Int32, Int64:
		return true
	default:
		return false
	}
}

// Int returns v's underlying value, as an int64.
// It panics if v's Kind is not Int, Int8, Int16, Int32, or Int64.
func (v Value) Int() int64 {
	f := v.flag
	k := f.kind()
	p := v.ptr
	if f&flagIndir != 0 {
		switch k {
		case Int:
			return int64(*(*int)(p))
		case Int8:
			return int64(*(*int8)(p))
		case Int16:
			return int64(*(*int16)(p))
		case Int32:
			return int64(*(*int32)(p))
		case Int64:
			return *(*int64)(p)
		}
	} else {
		switch k {
		case Int, Int8, Int16, Int32:
			return int64(uintptr(p))
		case Int64:
			if is64bit {
				return int64(uintptr(p))
			} else {
				return *(*int64)(p)
			}
		}
	}
	panic(&ValueError{"reflect.Value.Int", v.kind()})
}

// CanInterface reports whether Interface can be used without panicking.
func (v Value) CanInterface() bool {
	if v.flag == 0 {
		panic(&ValueError{"reflect.Value.CanInterface", Invalid})
	}
	return v.flag&flagRO == 0 && !v.pointsToPackedCallback()
}

// Interface returns v's current value as an interface{}.
// It is equivalent to:
//
//	var i interface{} = (v's underlying value)
//
// It panics if the Value was obtained by accessing unexported struct fields
// or is a pointer to a callback slot narrower than its Go type requires.
func (v Value) Interface() (i any) {
	return valueInterface(v, true)
}

func valueInterface(v Value, safe bool) any {
	if v.flag == 0 {
		panic(&ValueError{"reflect.Value.Interface", Invalid})
	}
	if safe && v.flag&flagRO != 0 {
		// Do not allow access to unexported values via Interface,
		// because they might be pointers that should not be
		// writable or methods or function that should not be callable.
		panic("reflect.Value.Interface: cannot return value obtained from unexported field or method")
	}
	if v.flag&flagMethod != 0 {
		v = makeMethodValue("Interface", v)
	}

	if v.kind() == Interface {
		// Special case: return the element inside the interface.
		return packIfaceValueIntoEmptyIface(v)
	}

	// TODO: pass safe to packEface so we don't need to copy if safe==true?
	return packEface(v)
}

// packIfaceValueIntoEmptyIface converts an interface Value into an empty interface.
//
// The representation of empty and non-empty interface values differs, but both
// use the same two-word payload when copied out of an interface Value.
func packIfaceValueIntoEmptyIface(v Value) any {
	if v.NumMethod() == 0 {
		return *(*any)(v.ptr)
	}
	return *(*interface {
		M()
	})(v.ptr)
}

// InterfaceData returns a pair of unspecified uintptr values.
// It panics if v's Kind is not Interface.
//
// In earlier versions of Go, this function returned the interface's
// value as a uintptr pair. As of Go 1.4, the implementation of
// interface values precludes any defined use of InterfaceData.
//
// Deprecated: The memory representation of interface values is not
// compatible with InterfaceData.
func (v Value) InterfaceData() [2]uintptr {
	v.mustBe(Interface)
	// The compiler loses track as it converts to uintptr. Force escape.
	escapes(v.ptr)
	// We treat this as a read operation, so we allow
	// it even for unexported data, because the caller
	// has to import "unsafe" to turn it into something
	// that can be abused.
	// Interface value is always bigger than a word; assume flagIndir.
	return *(*[2]uintptr)(v.ptr)
}

// IsNil reports whether its argument v is nil. The argument must be
// a chan, func, interface, map, pointer, or slice value; if it is
// not, IsNil panics. Note that IsNil is not always equivalent to a
// regular comparison with nil in Go. For example, if v was created
// by calling ValueOf with an uninitialized interface variable i,
// i==nil will be true but v.IsNil will panic as v will be the zero
// Value.
func (v Value) IsNil() bool {
	k := v.kind()
	switch k {
	case Chan, Func, Map, Pointer, UnsafePointer:
		if v.flag&flagMethod != 0 {
			return false
		}
		ptr := v.ptr
		if v.flag&flagIndir != 0 {
			ptr = *(*unsafe.Pointer)(ptr)
		}
		return ptr == nil
	case Interface, Slice:
		// Both interface and slice are nil if first word is 0.
		// Both are always bigger than a word; assume flagIndir.
		return *(*unsafe.Pointer)(v.ptr) == nil
	}
	panic(&ValueError{"reflect.Value.IsNil", v.kind()})
}

// IsValid reports whether v represents a value.
// It returns false if v is the zero Value.
// If IsValid returns false, all other methods except String panic.
// Most functions and methods never return an invalid Value.
// If one does, its documentation states the conditions explicitly.
func (v Value) IsValid() bool {
	return v.flag != 0
}

// IsZero reports whether v is the zero value for its type.
// It panics if the argument is invalid.
func (v Value) IsZero() bool {
	switch v.kind() {
	case Bool:
		return !v.Bool()
	case Int, Int8, Int16, Int32, Int64:
		return v.Int() == 0
	case Uint, Uint8, Uint16, Uint32, Uint64, Uintptr:
		return v.Uint() == 0
	case Float32, Float64:
		return math.Float64bits(v.Float()) == 0
	case Complex64, Complex128:
		c := v.Complex()
		return math.Float64bits(real(c)) == 0 && math.Float64bits(imag(c)) == 0
	case Array:
		// If the type is comparable, then compare directly with zero.
		if v.typ().Equal != nil && v.typ().Size() <= maxZero {
			if v.flag&flagIndir == 0 {
				return v.ptr == nil
			}
			// v.ptr doesn't escape, as Equal functions are compiler generated
			// and never escape. The escape analysis doesn't know, as it is a
			// function pointer call.
			return v.typ().Equal(noescape(v.ptr), unsafe.Pointer(&zeroVal[0]))
		}

		n := v.Len()
		for i := 0; i < n; i++ {
			if !v.Index(i).IsZero() {
				return false
			}
		}
		return true
	case Chan, Func, Interface, Map, Pointer, Slice, UnsafePointer:
		return v.IsNil()
	case String:
		return v.Len() == 0
	case Struct:
		// If the type is comparable, then compare directly with zero.
		if v.typ().Equal != nil && v.typ().Size() <= maxZero {
			if v.flag&flagIndir == 0 {
				return v.ptr == nil
			}
			// See noescape justification above.
			return v.typ().Equal(noescape(v.ptr), unsafe.Pointer(&zeroVal[0]))
		}

		n := v.NumField()
		for i := 0; i < n; i++ {
			if !v.Field(i).IsZero() {
				return false
			}
		}
		return true
	default:
		// This should never happen, but will act as a safeguard for later,
		// as a default value doesn't makes sense here.
		panic(&ValueError{"reflect.Value.IsZero", v.Kind()})
	}
}

// SetZero sets v to be the zero value of v's type.
// It panics if CanSet returns false.
func (v Value) SetZero() {
	v.mustBeAssignable()
	switch v.kind() {
	case Bool:
		*(*bool)(v.ptr) = false
	case Int:
		*(*int)(v.ptr) = 0
	case Int8:
		*(*int8)(v.ptr) = 0
	case Int16:
		*(*int16)(v.ptr) = 0
	case Int32:
		*(*int32)(v.ptr) = 0
	case Int64:
		*(*int64)(v.ptr) = 0
	case Uint:
		*(*uint)(v.ptr) = 0
	case Uint8:
		*(*uint8)(v.ptr) = 0
	case Uint16:
		*(*uint16)(v.ptr) = 0
	case Uint32:
		*(*uint32)(v.ptr) = 0
	case Uint64:
		*(*uint64)(v.ptr) = 0
	case Uintptr:
		*(*uintptr)(v.ptr) = 0
	case Float32:
		*(*float32)(v.ptr) = 0
	case Float64:
		*(*float64)(v.ptr) = 0
	case Complex64:
		*(*complex64)(v.ptr) = 0
	case Complex128:
		*(*complex128)(v.ptr) = 0
	case String:
		*(*string)(v.ptr) = ""
	case Slice:
		*(*unsafeheaderSlice)(v.ptr) = unsafeheaderSlice{}
	case Interface:
		*(*[2]unsafe.Pointer)(v.ptr) = [2]unsafe.Pointer{}
	case Chan, Func, Map, Pointer, UnsafePointer:
		if v.narrowNativeFunc() {
			(*nativeFuncSlot)(v.ptr).entry = nil
		} else {
			*(*unsafe.Pointer)(v.ptr) = nil
		}
	case Array, Struct:
		if wideGoCallbackSlots && v.kind() == Array {
			if size, slot := v.callbackElement(v.typ()); slot == flagNarrowCallback {
				c.Memset(v.ptr, 0, size)
				return
			}
		}
		typedmemclr(v.typ(), v.ptr)
	default:
		// This should never happen, but will act as a safeguard for later,
		// as a default value doesn't makes sense here.
		panic(&ValueError{"reflect.Value.SetZero", v.Kind()})
	}
}

// Kind returns v's Kind.
// If v is the zero Value (IsValid returns false), Kind returns Invalid.
func (v Value) Kind() Kind {
	return v.kind()
}

// Len returns v's length.
// It panics if v's Kind is not Array, Chan, Map, Slice, String, or pointer to Array.
func (v Value) Len() int {
	// lenNonSlice is split out to keep Len inlineable for slice kinds.
	if v.kind() == Slice {
		return (*unsafeheaderSlice)(v.ptr).Len
	}
	return v.lenNonSlice()
}

func (v Value) lenNonSlice() int {
	switch k := v.kind(); k {
	case Array:
		tt := (*arrayType)(unsafe.Pointer(v.typ()))
		return int(tt.Len)
	case Chan:
		return chanlen(v.pointer())
	case Map:
		return maplen(v.pointer())
	case String:
		// String is bigger than a word; assume flagIndir.
		return (*unsafeheaderString)(v.ptr).Len
	case Ptr:
		if v.typ().Elem().Kind() == abi.Array {
			return v.typ().Elem().Len()
		}
		panic("reflect: call of reflect.Value.Len on ptr to non-array Value")
	}
	panic(&ValueError{"reflect.Value.Len", v.kind()})
}

// Pointer returns v's value as a uintptr.
// It panics if v's Kind is not Chan, Func, Map, Pointer, Slice, or UnsafePointer.
//
// If v's Kind is Func, the returned pointer is an underlying
// code pointer, but not necessarily enough to identify a
// single function uniquely. The only guarantee is that the
// result is zero if and only if v is a nil func Value.
//
// If v's Kind is Slice, the returned pointer is to the first
// element of the slice. If the slice is nil the returned value
// is 0.  If the slice is empty but non-nil the return value is non-zero.
//
// It's preferred to use uintptr(Value.UnsafePointer()) to get the equivalent result.
func (v Value) Pointer() uintptr {
	// The compiler loses track as it converts to uintptr. Force escape.
	escapes(v.ptr)

	k := v.kind()
	switch k {
	case Pointer:
		if !v.typ().Pointers() {
			val := *(*uintptr)(v.ptr)
			// Since it is a not-in-heap pointer, all pointers to the heap are
			// forbidden! See comment in Value.Elem and issue #48399.
			// if !verifyNotInHeapPtr(val) {
			// 	panic("reflect: reflect.Value.Pointer on an invalid notinheap pointer")
			// }
			return val
		}
		fallthrough
	case Chan, Map, UnsafePointer:
		return uintptr(v.pointer())
	case Func:
		if v.flag&flagMethod != 0 {
			// As the doc comment says, the returned pointer is an
			// underlying code pointer but not necessarily enough to
			// identify a single function uniquely. All method expressions
			// created via reflect have the same underlying code pointer,
			// so their Pointers are equal. The function used here must
			// match the one used in makeMethodValue.
			//			return methodValueCallCodePtr()
			_, _, fn := methodReceiver("unsafePointer", v, int(v.flag)>>flagMethodShift)
			return uintptr(fn)
		}
		p := v.pointer()
		// Non-nil func value points at data block.
		// First word of data block is actual code.
		if p != nil && v.typ_.IsClosure() {
			p = *(*unsafe.Pointer)(p)
		}
		return runtime.FunctionPC(p)

	case Slice:
		return uintptr((*unsafeheaderSlice)(v.ptr).Data)
	}
	panic(&ValueError{"reflect.Value.Pointer", v.kind()})
}

// Recv receives and returns a value from the channel v.
// It panics if v's Kind is not Chan.
// The receive blocks until a value is ready.
// The boolean value ok is true if the value x corresponds to a send
// on the channel, false if it is a zero value received because the channel is closed.
func (v Value) Recv() (x Value, ok bool) {
	v.mustBe(Chan)
	v.mustBeExported()
	return v.recv(false)
}

// internal recv, possibly non-blocking (nb).
// v is known to be a channel.
func (v Value) recv(nb bool) (val Value, ok bool) {
	tt := (*chanType)(unsafe.Pointer(v.typ()))
	if ChanDir(tt.Dir)&RecvDir == 0 {
		panic("reflect: recv on send-only channel")
	}
	t := tt.Elem
	val = Value{t, nil, flag(t.Kind())}
	var p unsafe.Pointer
	if ifaceIndir(t) {
		p = unsafe_New(t)
		val.ptr = p
		val.flag |= flagIndir
	} else {
		p = unsafe.Pointer(&val.ptr)
	}
	ch := (*runtime.Chan)(v.pointer())
	if ch == nil {
		if nb {
			return Value{}, false
		}
		select {}
	}
	selected := true
	if nb {
		var tryOK bool
		ok, tryOK = runtime.ChanTryRecv(ch, p, int(t.Size()))
		selected = tryOK
	} else {
		ok = runtime.ChanRecv(ch, p, int(t.Size()))
	}
	if !selected {
		val = Value{}
	}
	return
}

// Send sends x on the channel v.
// It panics if v's kind is not Chan or if x's type is not the same type as v's element type.
// As in Go, x's value must be assignable to the channel's element type.
func (v Value) Send(x Value) {
	v.mustBe(Chan)
	v.mustBeExported()
	v.send(x, false)
}

// internal send, possibly non-blocking.
// v is known to be a channel.
func (v Value) send(x Value, nb bool) (selected bool) {
	tt := (*chanType)(unsafe.Pointer(v.typ()))
	if ChanDir(tt.Dir)&SendDir == 0 {
		panic("reflect: send on recv-only channel")
	}
	x.mustBeExported()
	x = x.assignTo("reflect.Value.Send", tt.Elem, nil)
	var p unsafe.Pointer
	if x.flag&flagIndir != 0 {
		p = x.ptr
	} else {
		p = unsafe.Pointer(&x.ptr)
	}
	ch := (*runtime.Chan)(v.pointer())
	if ch == nil {
		if nb {
			return false
		}
		select {}
	}
	if nb {
		return runtime.ChanTrySend(ch, p, int(tt.Elem.Size()))
	}
	if !runtime.ChanSend(ch, p, int(tt.Elem.Size())) {
		panic("send on closed channel")
	}
	return true
}

// Set assigns x to the value v.
// It panics if CanSet returns false.
// As in Go, x's value must be assignable to v's type and
// must not be derived from an unexported field.
func (v Value) Set(x Value) {
	v.mustBeAssignable()
	x.mustBeExported() // do not let unexported x leak
	if wideGoCallbackSlots && v.kind() == Array && x.kind() == Array &&
		directlyAssignable(v.typ(), x.typ()) && v.setCallbackArray(x) {
		return
	}
	var target unsafe.Pointer
	if v.kind() == Interface {
		target = v.ptr
	}
	x = x.assignTo("reflect.Set", v.typ(), target)
	if v.narrowNativeFunc() {
		entry := x.ptr
		if x.flag&flagIndir != 0 {
			entry = (*nativeFuncSlot)(entry).entry
		}
		(*nativeFuncSlot)(v.ptr).entry = entry
		return
	}
	if x.flag&flagIndir != 0 {
		if x.ptr == unsafe.Pointer(&runtime.ZeroVal[0]) {
			typedmemclr(v.typ(), v.ptr)
		} else {
			typedmemmove(v.typ(), v.ptr, x.ptr)
		}
	} else {
		*(*unsafe.Pointer)(v.ptr) = x.ptr
	}
}

// setCallbackArray copies a packed C callback array, converting pointer slots
// when the other array uses Go storage. Stage conversions before writing so
// overlapping arrays retain the source entries.
func (v Value) setCallbackArray(x Value) bool {
	dstSize, dstSlot := v.callbackElement(v.typ())
	srcSize, srcSlot := x.callbackElement(x.typ())
	if dstSlot != flagNarrowCallback && srcSlot != flagNarrowCallback {
		return false
	}
	src := x.ptr
	if x.flag&flagIndir == 0 {
		src = unsafe.Pointer(&x.ptr)
	}
	switch {
	case dstSlot == srcSlot:
		c.Memmove(v.ptr, src, dstSize)
	case dstSlot == flagNarrowCallback:
		n := dstSize / unsafe.Sizeof(nativeFuncSlot{})
		packed := make([]nativeFuncSlot, n)
		for i, entry := range unsafe.Slice((*unsafe.Pointer)(src), n) {
			packed[i].entry = entry
		}
		copy(unsafe.Slice((*nativeFuncSlot)(v.ptr), n), packed)
	default:
		n := srcSize / unsafe.Sizeof(nativeFuncSlot{})
		wide := make([]unsafe.Pointer, n)
		for i, slot := range unsafe.Slice((*nativeFuncSlot)(src), n) {
			wide[i] = slot.entry
		}
		copy(unsafe.Slice((*unsafe.Pointer)(v.ptr), n), wide)
	}
	return true
}

// SetBool sets v's underlying value.
// It panics if v's Kind is not Bool or if CanSet() is false.
func (v Value) SetBool(x bool) {
	v.mustBeAssignable()
	v.mustBe(Bool)
	*(*bool)(v.ptr) = x
}

// SetBytes sets v's underlying value.
// It panics if v's underlying value is not a slice of bytes.
func (v Value) SetBytes(x []byte) {
	v.mustBeAssignable()
	v.mustBe(Slice)
	if toRType(v.typ()).Elem().Kind() != Uint8 { // TODO add Elem method, fix mustBe(Slice) to return slice.
		panic("reflect.Value.SetBytes of non-byte slice")
	}
	*(*[]byte)(v.ptr) = x
}

// setRunes sets v's underlying value.
// It panics if v's underlying value is not a slice of runes (int32s).
func (v Value) setRunes(x []rune) {
	v.mustBeAssignable()
	v.mustBe(Slice)
	if v.typ().Elem().Kind() != abi.Int32 {
		panic("reflect.Value.setRunes of non-rune slice")
	}
	*(*[]rune)(v.ptr) = x
}

// SetComplex sets v's underlying value to x.
// It panics if v's Kind is not Complex64 or Complex128, or if CanSet() is false.
func (v Value) SetComplex(x complex128) {
	v.mustBeAssignable()
	switch k := v.kind(); k {
	default:
		panic(&ValueError{"reflect.Value.SetComplex", v.kind()})
	case Complex64:
		*(*complex64)(v.ptr) = complex64(x)
	case Complex128:
		*(*complex128)(v.ptr) = x
	}
}

// SetFloat sets v's underlying value to x.
// It panics if v's Kind is not Float32 or Float64, or if CanSet() is false.
func (v Value) SetFloat(x float64) {
	v.mustBeAssignable()
	switch k := v.kind(); k {
	default:
		panic(&ValueError{"reflect.Value.SetFloat", v.kind()})
	case Float32:
		*(*float32)(v.ptr) = float32(x)
	case Float64:
		*(*float64)(v.ptr) = x
	}
}

// SetInt sets v's underlying value to x.
// It panics if v's Kind is not Int, Int8, Int16, Int32, or Int64, or if CanSet() is false.
func (v Value) SetInt(x int64) {
	v.mustBeAssignable()
	switch k := v.kind(); k {
	default:
		panic(&ValueError{"reflect.Value.SetInt", v.kind()})
	case Int:
		*(*int)(v.ptr) = int(x)
	case Int8:
		*(*int8)(v.ptr) = int8(x)
	case Int16:
		*(*int16)(v.ptr) = int16(x)
	case Int32:
		*(*int32)(v.ptr) = int32(x)
	case Int64:
		*(*int64)(v.ptr) = x
	}
}

// SetLen sets v's length to n.
// It panics if v's Kind is not Slice or if n is negative or
// greater than the capacity of the slice.
func (v Value) SetLen(n int) {
	v.mustBeAssignable()
	v.mustBe(Slice)
	s := (*unsafeheaderSlice)(v.ptr)
	if uint(n) > uint(s.Cap) {
		panic("reflect: slice length out of range in SetLen")
	}
	s.Len = n
}

// SetCap sets v's capacity to n.
// It panics if v's Kind is not Slice or if n is smaller than the length or
// greater than the capacity of the slice.
func (v Value) SetCap(n int) {
	v.mustBeAssignable()
	v.mustBe(Slice)
	s := (*unsafeheaderSlice)(v.ptr)
	if n < s.Len || n > s.Cap {
		panic("reflect: slice capacity out of range in SetCap")
	}
	s.Cap = n
}

// SetMapIndex sets the element associated with key in the map v to elem.
// It panics if v's Kind is not Map.
// If elem is the zero Value, SetMapIndex deletes the key from the map.
// Otherwise if v holds a nil map, SetMapIndex will panic.
// As in Go, key's elem must be assignable to the map's key type,
// and elem's value must be assignable to the map's elem type.
func (v Value) SetMapIndex(key, elem Value) {
	v.mustBe(Map)
	v.mustBeExported()
	key.mustBeExported()
	tt := (*mapType)(unsafe.Pointer(v.typ()))

	// if (tt.Key == stringType || key.kind() == String) && tt.Key == key.typ() && tt.Elem.Size() <= maxValSize {
	// 	k := *(*string)(key.ptr)
	// 	if elem.typ() == nil {
	// 		mapdelete_faststr(v.typ(), v.pointer(), k)
	// 		return
	// 	}
	// 	elem.mustBeExported()
	// 	elem = elem.assignTo("reflect.Value.SetMapIndex", tt.Elem, nil)
	// 	var e unsafe.Pointer
	// 	if elem.flag&flagIndir != 0 {
	// 		e = elem.ptr
	// 	} else {
	// 		e = unsafe.Pointer(&elem.ptr)
	// 	}
	// 	mapassign_faststr(v.typ(), v.pointer(), k, e)
	// 	return
	// }

	key = key.assignTo("reflect.Value.SetMapIndex", tt.Key, nil)
	var k unsafe.Pointer
	if key.flag&flagIndir != 0 {
		k = key.ptr
	} else {
		k = directValuePtr(key.ptr)
	}
	if elem.typ() == nil {
		mapdelete(v.typ(), v.pointer(), k)
		return
	}
	elem.mustBeExported()
	elem = elem.assignTo("reflect.Value.SetMapIndex", tt.Elem, nil)
	var e unsafe.Pointer
	if elem.flag&flagIndir != 0 {
		e = elem.ptr
	} else {
		e = directValuePtr(elem.ptr)
	}
	mapassign(v.typ(), v.pointer(), k, e)
}

// SetUint sets v's underlying value to x.
// It panics if v's Kind is not Uint, Uintptr, Uint8, Uint16, Uint32, or Uint64, or if CanSet() is false.
func (v Value) SetUint(x uint64) {
	v.mustBeAssignable()
	switch k := v.kind(); k {
	default:
		panic(&ValueError{"reflect.Value.SetUint", v.kind()})
	case Uint:
		*(*uint)(v.ptr) = uint(x)
	case Uint8:
		*(*uint8)(v.ptr) = uint8(x)
	case Uint16:
		*(*uint16)(v.ptr) = uint16(x)
	case Uint32:
		*(*uint32)(v.ptr) = uint32(x)
	case Uint64:
		*(*uint64)(v.ptr) = x
	case Uintptr:
		*(*uintptr)(v.ptr) = uintptr(x)
	}
}

// SetPointer sets the [unsafe.Pointer] value v to x.
// It panics if v's Kind is not UnsafePointer.
func (v Value) SetPointer(x unsafe.Pointer) {
	v.mustBeAssignable()
	v.mustBe(UnsafePointer)
	*(*unsafe.Pointer)(v.ptr) = x
}

// SetString sets v's underlying value to x.
// It panics if v's Kind is not String or if CanSet() is false.
func (v Value) SetString(x string) {
	v.mustBeAssignable()
	v.mustBe(String)
	*(*string)(v.ptr) = x
}

// Slice returns v[i:j].
// It panics if v's Kind is not Array, Slice or String, or if v is an unaddressable array,
// or if the indexes are out of bounds.
func (v Value) Slice(i, j int) Value {
	var (
		cap  int
		typ  *sliceType
		base unsafe.Pointer
	)
	switch kind := v.kind(); kind {
	default:
		panic(&ValueError{"reflect.Value.Slice", v.kind()})

	case Array:
		if v.flag&flagAddr == 0 {
			panic("reflect.Value.Slice: slice of unaddressable array")
		}
		tt := (*arrayType)(unsafe.Pointer(v.typ()))
		cap = int(tt.Len)
		typ = (*sliceType)(unsafe.Pointer(tt.Slice))
		base = v.ptr

	case Slice:
		typ = (*sliceType)(unsafe.Pointer(v.typ()))
		s := (*unsafeheaderSlice)(v.ptr)
		base = s.Data
		cap = s.Cap

	case String:
		s := (*unsafeheaderString)(v.ptr)
		if i < 0 || j < i || j > s.Len {
			panic("reflect.Value.Slice: string slice index out of bounds")
		}
		var t unsafeheaderString
		if i < s.Len {
			t = unsafeheaderString{Data: arrayAt(s.Data, i, 1, "i < s.Len"), Len: j - i}
		}
		return Value{v.typ(), unsafe.Pointer(&t), v.flag}
	}

	if i < 0 || j < i || j > cap {
		panic("reflect.Value.Slice: slice index out of bounds")
	}

	// Declare slice so that gc can see the base pointer in it.
	var x []unsafe.Pointer

	// Reinterpret as *unsafeheader.Slice to edit.
	s := (*unsafeheaderSlice)(unsafe.Pointer(&x))
	s.Len = j - i
	s.Cap = cap - i
	stride, slot := v.callbackElement(physicalType(typ.Elem))
	if cap-i > 0 {
		s.Data = arrayAt(base, i, stride, "i < cap")
	} else {
		// do not advance pointer, to avoid pointing beyond end of slice
		s.Data = base
	}

	fl := v.flag.ro() | flagIndir | flag(Slice) | slot
	return Value{typ.Common(), unsafe.Pointer(&x), fl}
}

// Slice3 is the 3-index form of the slice operation: it returns v[i:j:k].
// It panics if v's Kind is not Array or Slice, or if v is an unaddressable array,
// or if the indexes are out of bounds.
func (v Value) Slice3(i, j, k int) Value {
	var (
		cap  int
		typ  *sliceType
		base unsafe.Pointer
	)
	switch kind := v.kind(); kind {
	default:
		panic(&ValueError{"reflect.Value.Slice3", v.kind()})

	case Array:
		if v.flag&flagAddr == 0 {
			panic("reflect.Value.Slice3: slice of unaddressable array")
		}
		tt := (*arrayType)(unsafe.Pointer(v.typ()))
		cap = int(tt.Len)
		typ = (*sliceType)(unsafe.Pointer(tt.Slice))
		base = v.ptr

	case Slice:
		typ = (*sliceType)(unsafe.Pointer(v.typ()))
		s := (*unsafeheaderSlice)(v.ptr)
		base = s.Data
		cap = s.Cap
	}

	if i < 0 || j < i || k < j || k > cap {
		panic("reflect.Value.Slice3: slice index out of bounds")
	}

	// Declare slice so that the garbage collector
	// can see the base pointer in it.
	var x []unsafe.Pointer

	// Reinterpret as *unsafeheader.Slice to edit.
	s := (*unsafeheaderSlice)(unsafe.Pointer(&x))
	s.Len = j - i
	s.Cap = k - i
	stride, slot := v.callbackElement(physicalType(typ.Elem))
	if k-i > 0 {
		s.Data = arrayAt(base, i, stride, "i < k <= cap")
	} else {
		// do not advance pointer, to avoid pointing beyond end of slice
		s.Data = base
	}

	fl := v.flag.ro() | flagIndir | flag(Slice) | slot
	return Value{typ.Common(), unsafe.Pointer(&x), fl}
}

// String returns the string v's underlying value, as a string.
// String is a special case because of Go's String method convention.
// Unlike the other getters, it does not panic if v's Kind is not String.
// Instead, it returns a string of the form "<T value>" where T is v's type.
// The fmt package treats Values specially. It does not call their String
// method implicitly but instead prints the concrete values they hold.
func (v Value) String() string {
	// stringNonString is split out to keep String inlineable for string kinds.
	if v.kind() == String {
		return *(*string)(v.ptr)
	}
	return v.stringNonString()
}

func (v Value) stringNonString() string {
	if v.kind() == Invalid {
		return "<invalid Value>"
	}
	// If you call String on a reflect.Value of other type, it's better to
	// print something than to panic. Useful in debugging.
	return "<" + v.Type().String() + " Value>"
}

// TryRecv attempts to receive a value from the channel v but will not block.
// It panics if v's Kind is not Chan.
// If the receive delivers a value, x is the transferred value and ok is true.
// If the receive cannot finish without blocking, x is the zero Value and ok is false.
// If the channel is closed, x is the zero value for the channel's element type and ok is false.
func (v Value) TryRecv() (x Value, ok bool) {
	v.mustBe(Chan)
	v.mustBeExported()
	return v.recv(true)
}

// TrySend attempts to send x on the channel v but will not block.
// It panics if v's Kind is not Chan.
// It reports whether the value was sent.
// As in Go, x's value must be assignable to the channel's element type.
func (v Value) TrySend(x Value) bool {
	v.mustBe(Chan)
	v.mustBeExported()
	return v.send(x, true)
}

// Type returns v's type.
func (v Value) Type() Type {
	if v.flag != 0 && v.flag&flagMethod == 0 && !v.typ_.IsClosure() {
		return toRType(v.typ_.PublicFunc())
	}
	return v.typeSlow()
}

func (v Value) typeSlow() Type {
	if v.flag == 0 {
		panic(&ValueError{"reflect.Value.Type", Invalid})
	}

	if v.flag&flagMethod == 0 {
		return toRType(v.closureFunc().Type.PublicFunc())
	}

	ft, _ := methodSignature(v)
	return toPublicType(&ft.Type)
}

func methodSignature(v Value) (*abi.FuncType, bool) {
	i := int(v.flag) >> flagMethodShift
	typ := v.typ()
	if typ.Kind() == abi.Interface {
		methods := typ.InterfaceType().Methods
		if uint(i) >= uint(len(methods)) {
			panic("reflect: internal error: invalid method index")
		}
		m := &methods[i]
		return m.Typ_, abi.IsExported(m.Name())
	}
	methods := typ.ExportedMethods()
	if uint(i) >= uint(len(methods)) {
		panic("reflect: internal error: invalid method index")
	}
	return methods[i].Mtyp_, true
}

// CanUint reports whether Uint can be used without panicking.
func (v Value) CanUint() bool {
	switch v.kind() {
	case Uint, Uint8, Uint16, Uint32, Uint64, Uintptr:
		return true
	default:
		return false
	}
}

// Uint returns v's underlying value, as a uint64.
// It panics if v's Kind is not Uint, Uintptr, Uint8, Uint16, Uint32, or Uint64.
func (v Value) Uint() uint64 {
	f := v.flag
	k := v.kind()
	p := v.ptr
	if f&flagIndir != 0 {
		switch k {
		case Uint:
			return uint64(*(*uint)(p))
		case Uint8:
			return uint64(*(*uint8)(p))
		case Uint16:
			return uint64(*(*uint16)(p))
		case Uint32:
			return uint64(*(*uint32)(p))
		case Uint64:
			return *(*uint64)(p)
		case Uintptr:
			return uint64(*(*uintptr)(p))
		}
	} else {
		switch k {
		case Uint, Uint8, Uint16, Uint32:
			return uint64(uintptr(p))
		case Uint64, Uintptr:
			if is64bit {
				return uint64(uintptr(p))
			} else {
				return *(*uint64)(p)
			}
		}
	}
	panic(&ValueError{"reflect.Value.Uint", v.kind()})
}

// This prevents inlining Value.UnsafeAddr when -d=checkptr is enabled,
// which ensures cmd/compile can recognize unsafe.Pointer(v.UnsafeAddr())
// and make an exception.

// UnsafeAddr returns a pointer to v's data, as a uintptr.
// It panics if v is not addressable.
//
// It's preferred to use uintptr(Value.Addr().UnsafePointer()) to get the equivalent result.
func (v Value) UnsafeAddr() uintptr {
	if v.typ() == nil {
		panic(&ValueError{"reflect.Value.UnsafeAddr", Invalid})
	}
	if v.flag&flagAddr == 0 {
		panic("reflect.Value.UnsafeAddr of unaddressable value")
	}
	return uintptr(v.ptr)
}

// UnsafePointer returns v's value as a [unsafe.Pointer].
// It panics if v's Kind is not Chan, Func, Map, Pointer, Slice, or UnsafePointer.
//
// If v's Kind is Func, the returned pointer is an underlying
// code pointer, but not necessarily enough to identify a
// single function uniquely. The only guarantee is that the
// result is zero if and only if v is a nil func Value.
//
// If v's Kind is Slice, the returned pointer is to the first
// element of the slice. If the slice is nil the returned value
// is nil.  If the slice is empty but non-nil the return value is non-nil.
func (v Value) UnsafePointer() unsafe.Pointer {
	k := v.kind()
	switch k {
	case Pointer:
		if !v.typ().Pointers() {
			// Since it is a not-in-heap pointer, all pointers to the heap are
			// forbidden! See comment in Value.Elem and issue #48399.
			if !verifyNotInHeapPtr(*(*uintptr)(v.ptr)) {
				panic("reflect: reflect.Value.UnsafePointer on an invalid notinheap pointer")
			}
			return *(*unsafe.Pointer)(v.ptr)
		}
		fallthrough
	case Chan, Map, UnsafePointer:
		return v.pointer()
	case Func:
		if v.flag&flagMethod != 0 {
			// As the doc comment says, the returned pointer is an
			// underlying code pointer but not necessarily enough to
			// identify a single function uniquely. All method expressions
			// created via reflect have the same underlying code pointer,
			// so their Pointers are equal. The function used here must
			// match the one used in makeMethodValue.
			_, _, fn := methodReceiver("unsafePointer", v, int(v.flag)>>flagMethodShift)
			return fn
		}
		p := v.pointer()
		// Non-nil func value points at data block.
		// First word of data block is actual code.
		if p != nil && v.typ_.IsClosure() {
			p = *(*unsafe.Pointer)(p)
		}
		return p

	case Slice:
		return (*unsafeheaderSlice)(v.ptr).Data
	}
	panic(&ValueError{"reflect.Value.UnsafePointer", v.kind()})
}

//go:linkname unsafe_New github.com/xgo-dev/llgo/runtime/internal/runtime.New
func unsafe_New(*abi.Type) unsafe.Pointer

//go:linkname unsafe_NewArray github.com/xgo-dev/llgo/runtime/internal/runtime.NewArray
func unsafe_NewArray(*abi.Type, int) unsafe.Pointer

// ValueOf returns a new Value initialized to the concrete value
// stored in the interface i. ValueOf(nil) returns the zero Value.
func ValueOf(i any) Value {
	if i == nil {
		return Value{}
	}

	return unpackEface(i)
}

// Indirect returns the value that v points to.
// If v is a nil pointer, Indirect returns a zero Value.
// If v is not a pointer, Indirect returns v.
func Indirect(v Value) Value {
	if v.Kind() != Pointer {
		return v
	}
	return v.Elem()
}

func mustMatchElementTypes(op string, dst, src *abi.Type) {
	if dst == src {
		return
	}
	if d, s := toPublicType(dst), toPublicType(src); d != s {
		panic(op + ": " + d.String() + " != " + s.String())
	}
}

// arrayAt returns the i-th element of p,
// an array whose elements are eltSize bytes wide.
// The array pointed at by p must have at least i+1 elements:
// it is invalid (but impossible to check here) to pass i >= len,
// because then the result will point outside the array.
// whySafe must explain why i < len. (Passing "i < len" is fine;
// the benefit is to surface this assumption at the call site.)
func arrayAt(p unsafe.Pointer, i int, eltSize uintptr, whySafe string) unsafe.Pointer {
	return add(p, uintptr(i)*eltSize, "i < len")
}

// Grow increases the slice's capacity, if necessary, to guarantee space for
// another n elements. After Grow(n), at least n elements can be appended
// to the slice without another allocation.
//
// It panics if v's Kind is not a Slice or if n is negative or too large to
// allocate the memory.
func (v Value) Grow(n int) {
	v.mustBeAssignable()
	v.mustBe(Slice)
	v.grow(n)
}

// grow is identical to Grow but does not check for assignability.
func (v Value) grow(n int) {
	p := (*unsafeheaderSlice)(v.ptr)
	oldLen := p.Len
	switch {
	case n < 0:
		panic("reflect.Value.Grow: negative len")
	case oldLen+n < 0:
		panic("reflect.Value.Grow: slice overflow")
	case oldLen+n > p.Cap:
		t := physicalType(v.typ().Elem())
		src := *(*runtime.Slice)(unsafe.Pointer(p))
		stride, _ := v.callbackElement(t)
		grown := runtime.ReflectGrowSlice(src, n, t, stride)
		*p = *(*unsafeheaderSlice)(unsafe.Pointer(&grown))
	}
}

// extendSlice grows a copy of the slice header and returns it with the new length.
func (v Value) extendSlice(n int) Value {
	v.mustBeExported()
	v.mustBe(Slice)
	if v.flag&flagNarrowCallback != 0 && n > v.Cap()-v.Len() {
		// The new backing array uses Go slots. Within capacity, keep the native stride.
		v = v.goValue()
	}

	sh := *(*unsafeheaderSlice)(v.ptr)
	v.ptr = unsafe.Pointer(&sh)
	v.flag &^= flagAddr
	v.grow(n)
	sh.Len += n
	return v
}

// Append appends the values x to a slice s and returns the resulting slice.
// As in Go, each x's value must be assignable to the slice's element type.
func Append(s Value, x ...Value) Value {
	s.mustBe(Slice)
	n := s.Len()
	s = s.extendSlice(len(x))
	for i, v := range x {
		s.Index(n + i).Set(v)
	}
	return s
}

// AppendSlice appends a slice t to a slice s and returns the resulting slice.
// The slices s and t must have the same element type.
func AppendSlice(s, t Value) Value {
	s.mustBe(Slice)
	t.mustBe(Slice)
	mustMatchElementTypes("reflect.AppendSlice", s.typ().Elem(), t.typ().Elem())
	ns := s.Len()
	nt := t.Len()
	s = s.extendSlice(nt)
	Copy(s.Slice(ns, ns+nt), t)
	return s
}

// Copy copies the contents of src into dst until either
// dst has been filled or src has been exhausted.
// It returns the number of elements copied.
// Dst and src each must have kind Array or Slice, and
// dst and src must have the same element type.
// If dst is an Array, it panics if Value.CanSet returns false.
//
// As a special case, src can have kind String if the element type of dst is kind Uint8.
func Copy(dst, src Value) int {
	dk := dst.kind()
	if dk != Array && dk != Slice {
		panic(&ValueError{"reflect.Copy", dk})
	}
	if dk == Array {
		dst.mustBeAssignable()
	}
	dst.mustBeExported()

	sk := src.kind()
	stringCopy := false
	if sk != Array && sk != Slice {
		stringCopy = sk == String && dst.typ().Elem().Kind() == abi.Uint8
		if !stringCopy {
			panic(&ValueError{"reflect.Copy", sk})
		}
	}
	src.mustBeExported()

	de := physicalType(dst.typ().Elem())
	var se *abi.Type
	if !stringCopy {
		se = physicalType(src.typ().Elem())
		mustMatchElementTypes("reflect.Copy", de, se)
	}

	var ds, ss unsafeheaderSlice
	if dk == Array {
		ds.Data = dst.ptr
		ds.Len = dst.Len()
		ds.Cap = ds.Len
	} else {
		ds = *(*unsafeheaderSlice)(dst.ptr)
	}
	if sk == Array {
		ss.Data = src.ptr
		if src.flag&flagIndir == 0 {
			ss.Data = unsafe.Pointer(&src.ptr)
		}
		ss.Len = src.Len()
		ss.Cap = ss.Len
	} else if sk == Slice {
		ss = *(*unsafeheaderSlice)(src.ptr)
	} else {
		sh := *(*unsafeheaderString)(src.ptr)
		ss.Data = sh.Data
		ss.Len = sh.Len
		ss.Cap = sh.Len
	}

	if !stringCopy && (de != se || wideGoCallbackSlots) {
		dstSize, dstSlot := dst.callbackElement(de)
		srcSize, srcSlot := src.callbackElement(se)
		if de != se || dstSlot == flagNarrowCallback || srcSlot == flagNarrowCallback {
			n := ds.Len
			if n > ss.Len {
				n = ss.Len
			}
			if n == 0 {
				return 0
			}
			if de == se && dstSize == srcSize {
				c.Memmove(ds.Data, ss.Data, uintptr(n)*dstSize)
				return n
			}
			// Native entries and Go closures can share a public type. Stage
			// conversions before writing, in case the slices overlap or a
			// closure cannot supply a native entry.
			tmp := MakeSlice(SliceOf(dst.Type().Elem()), n, n)
			copyElements(tmp, src, n)
			copyElements(dst, tmp, n)
			return n
		}
	}
	return typedslicecopy(de, ds, ss)
}

// copyElements converts n elements with Set. The source and destination must
// not overlap; callers either allocate the destination or stage the source.
func copyElements(dst, src Value, n int) {
	for i := 0; i < n; i++ {
		dst.Index(i).Set(src.Index(i))
	}
}

// Zero returns a Value representing the zero value for the specified type.
// The result is different from the zero value of the Value struct,
// which represents no value at all.
// For example, Zero(TypeOf(42)) returns a Value with Kind Int and value 0.
// The returned value is neither addressable nor settable.
func Zero(typ Type) Value {
	if typ == nil {
		panic("reflect: Zero(nil)")
	}
	t := &typ.(*rtype).t
	fl := flag(t.Kind())
	if t.IfaceIndir() {
		var p unsafe.Pointer
		if t.Size() <= maxZero {
			p = unsafe.Pointer(&runtime.ZeroVal[0])
		} else {
			p = unsafe_New(t)
		}
		return Value{t, p, fl | flagIndir}
	}
	return Value{t, nil, fl}
}

// TODO(xsw): check this
// must match declarations in runtime/map.go.
const maxZero = runtime.MaxZero

//go:linkname zeroVal runtime.ZeroVal
var zeroVal [maxZero]byte

// New returns a Value representing a pointer to a new zero value
// for the specified type. That is, the returned Value's Type is PointerTo(typ).
func New(typ Type) Value {
	if typ == nil {
		panic("reflect: New(nil)")
	}
	t := physicalType(&typ.(*rtype).t)
	pt := ptrTo(t)
	if ifaceIndir(pt) {
		// This is a pointer to a not-in-heap type.
		panic("reflect: New of type that may not be allocated in heap (possibly undefined cgo C type)")
	}
	ptr := unsafe_New(t)
	fl := flag(Pointer) | callbackSlotFlag(t, false)
	return Value{pt, ptr, fl}
}

// NewAt returns a Value representing a pointer to a value of the
// specified type, using p as that pointer.
func NewAt(typ Type, p unsafe.Pointer) Value {
	fl := flag(Pointer)
	t := physicalType(&typ.(*rtype).t)
	return Value{ptrTo(t), p, fl}
}

// assignTo returns a value v that can be assigned directly to dst.
// It panics if v is not assignable to dst.
// For a conversion to an interface type, target, if not nil,
// is a suggested scratch space to use.
// target must be initialized memory (or nil).
func (v Value) assignTo(context string, dst *abi.Type, target unsafe.Pointer) Value {
	if v.flag&flagMethod != 0 {
		v = makeMethodValue(context, v)
	}
	v = v.goValue()
	typ := physicalType(v.typ())
	if v.ptr == nil && typ.IsClosure() {
		// Zero can supply a direct nil. Use zeroed closure storage so
		// assignment clears both the code and the environment.
		v = Value{typ, unsafe.Pointer(&runtime.ZeroVal[0]), flag(Func) | flagIndir | v.flag.ro()}
	}

	assignDst := physicalType(dst)
	if alias := typ.NativeFuncAlias(); alias != nil && assignDst.IsClosure() &&
		directlyAssignable(&toFuncType(assignDst.StructType()).Type, alias.Public) {
		return v.nativeAliasClosure(assignDst, alias)
	}

	switch {
	case directlyAssignable(assignDst, typ):
		// Overwrite type so that they match.
		// Same memory layout, so no harm done.
		fl := v.flag&(flagAddr|flagIndir) | v.flag.ro()
		fl |= flag(dst.Kind())
		return Value{dst, v.ptr, fl}

	case typ.IsClosure() && assignDst.IsClosure():
		srcFunc := toFuncType(typ.StructType())
		dstFunc := toFuncType(assignDst.StructType())
		if assignableCallback(dstFunc, srcFunc) {
			return v.adaptFuncFrame(assignDst, &dstFunc.Type)
		}

	case dst.Kind() == abi.Func && dst.HasNativeLayout() && v.typ().IsClosure() &&
		assignableCallback(dst.FuncType(), v.closureFunc()):
		return v.nativeFuncValue(context, dst)

	case implements(assignDst, typ):
		if v.Kind() == Interface && v.IsNil() {
			// A nil ReadWriter passed to nil Reader is OK,
			// but using ifaceE2I below will panic.
			// Avoid the panic by returning a nil dst (e.g., Reader) explicitly.
			return Value{dst, nil, flag(Interface)}
		}
		x := valueInterface(v, false)
		if target == nil {
			target = unsafe_New(dst)
		}
		if dst.NumMethod() == 0 {
			*(*any)(target) = x
		} else {
			ifaceE2I(dst, x, target)
		}
		return Value{dst, target, flagIndir | flag(Interface)}
	}

	// Failed.
	panic(context + ": value of type " + stringFor(v.typ()) + " is not assignable to type " + stringFor(dst))
}

// Assignment uses the Go types of the parameters and results, including
// callbacks whose physical types differ in the native entry.
func assignableCallback(dst, src *abi.FuncType) bool {
	if dst == src {
		return true
	}
	if dst.HasName() && src.HasName() || dst.Variadic() != src.Variadic() {
		return false
	}
	same := func(a, b []*abi.Type) bool {
		if len(a) != len(b) {
			return false
		}
		for i, t := range a {
			if toPublicType(t) != toPublicType(b[i]) {
				return false
			}
		}
		return true
	}
	return same(dst.In, src.In) && same(dst.Out, src.Out)
}

func (v Value) nativeFuncValue(context string, dst *abi.Type) Value {
	entry, why := nativeFuncEntry(v, dst)
	if why != "" {
		panic(context + ": " + why)
	}
	return Value{dst, entry, flag(Func) | v.flag.ro()}
}

// A closure can supply a native entry if it wraps that entry already, or
// if its own code can be called with the destination ABI and no environment.
func nativeFuncEntry(v Value, dst *abi.Type) (unsafe.Pointer, string) {
	entry := (*closure)(v.ptr)
	if entry.fn == nil {
		return nil, ""
	}
	if alias := dst.NativeFuncAlias(); alias != nil && entry.fn == alias.GoEntry {
		return entry.env, ""
	}
	src := v.closureFunc()
	if origin := providerNativeSource(src, entry); origin != nil && origin.typ().IsStdcall() == dst.IsStdcall() &&
		haveIdenticalUnderlyingType(dst, origin.typ(), true) {
		return origin.pointer(), ""
	}
	if entry.env != nil {
		return nil, "C callback must not capture variables"
	}
	if !directGoCallback(dst, src) {
		return nil, "C callback with a different ABI must be a direct function reference"
	}
	return entry.fn, ""
}

func directGoCallback(dst *abi.Type, src *abi.FuncType) bool {
	return dst.TFlag&abi.TFlagDirectGoCallback != 0 && haveIdenticalUnderlyingType(dst, &src.Type, true)
}

// The closure code and its environment use the physical parameter and result
// frame. Moving a higher-order value between two different frames needs a
// callable adapter even though reflection reports the same Go signature.
func (v Value) adaptFuncFrame(dst, ft *abi.Type) Value {
	if v.IsNil() {
		return Value{dst, unsafe.Pointer(&closure{}), flag(Func) | flagIndir | v.flag.ro()}
	}
	var origin *Value
	if v.typ().IsClosure() {
		if v.flag&flagAddr != 0 {
			v = cvtDirect(v, toRType(v.typ()))
		}
		origin = providerNativeSource(v.closureFunc(), (*closure)(v.ptr))
	} else {
		// Take a snapshot even when the original function is an addressable field.
		v = Value{v.typ(), v.pointer(), flag(Func) | v.flag.ro()}
		origin = &v
	}
	call := v.Call
	if ft.FuncType().Variadic() {
		call = v.CallSlice
	}
	result := makeProviderFunc(ft.FuncType(), call, ValueOf(call).UnsafePointer(), origin)
	result.flag |= v.flag.ro()
	return result
}

func (v Value) nativeAliasClosure(dst *abi.Type, alias *abi.QualifiedFuncType) Value {
	ft := &toFuncType(dst.StructType()).Type
	if !haveIdenticalUnderlyingType(ft, &alias.FuncType.Type, true) {
		return v.adaptFuncFrame(dst, ft)
	}
	c := &closure{fn: v.pointer()}
	if alias.GoEntry != nil && c.fn != nil {
		c.fn, c.env = alias.GoEntry, c.fn
	}
	return Value{dst, unsafe.Pointer(c), flag(Func) | flagIndir | v.flag.ro()}
}

// Convert returns the value v converted to type t.
// If the usual Go conversion rules do not allow conversion
// of the value v to type t, or if converting v to type t panics, Convert panics.
func (v Value) Convert(t Type) Value {
	if v.flag&flagMethod != 0 {
		v = makeMethodValue("Convert", v)
	}
	var op func(Value, Type) Value
	if kind := v.Kind(); kind == Func && kind == t.Kind() {
		op = convertOp(t.common(), v.Type().common())
	} else {
		op = convertOp(t.common(), v.typ())
	}
	if op == nil {
		panic("reflect.Value.Convert: value of type " + stringFor(v.typ()) + " cannot be converted to type " + t.String())
	}
	if t.common() != v.typ() {
		v.mustNotPointToPackedCallback()
	}
	return op(v, t)
}

// CanConvert reports whether the value v can be converted to type t.
// If v.CanConvert(t) returns true then v.Convert(t) will not panic.
func (v Value) CanConvert(t Type) bool {
	vt := v.Type()
	if !vt.ConvertibleTo(t) || vt != t && v.pointsToPackedCallback() {
		return false
	}
	// Callback entries and slice backing storage impose value-level constraints.
	switch {
	case vt.Kind() == Func && t.Kind() == Func && t.common().HasNativeLayout():
		dst := t.common()
		if v.flag&flagMethod != 0 {
			// A bound method owns its receiver. Only libffi can close over
			// that receiver behind an environment-free entry.
			if baremetalReflection || v.typ().Kind() == abi.Interface && (*nonEmptyInterface)(v.ptr).itab == nil {
				return false
			}
			ft, exported := methodSignature(v)
			return exported && (ft.HasNativeLayout() || !useWasmReflectBridges && directGoCallback(dst, ft))
		}
		if v.typ().IsClosure() && !v.closureFunc().HasNativeLayout() {
			_, why := nativeFuncEntry(v, dst)
			return why == ""
		}
	case vt.Kind() == Slice && t.Kind() == Array:
		return t.Len() <= v.Len()
	case vt.Kind() == Slice && t.Kind() == Pointer && t.Elem().Kind() == Array:
		array := t.common().Elem()
		src, dst := sliceArrayCallbackSlots(v, array)
		return array.Len() <= v.Len() && src == dst
	}
	return true
}

// memmove copies size bytes to dst from src. No write barriers are used.
//
//go:linkname memmove C.memmove
func memmove(dst, src unsafe.Pointer, size uintptr)

// typedmemmove copies a value of type t to dst from src.
//
//go:linkname typedmemmove github.com/xgo-dev/llgo/runtime/internal/runtime.Typedmemmove
func typedmemmove(t *abi.Type, dst, src unsafe.Pointer)

// typedmemclr zeros the value at ptr of type t.
//
//go:linkname typedmemclr github.com/xgo-dev/llgo/runtime/internal/runtime.Typedmemclr
func typedmemclr(t *abi.Type, ptr unsafe.Pointer)

// typedslicecopy copies a slice of elemType values from src to dst,
// returning the number of elements copied.
func typedslicecopy(t *abi.Type, dst, src unsafeheaderSlice) int {
	rdst := *(*runtime.Slice)(unsafe.Pointer(&dst))
	rsrc := *(*runtime.Slice)(unsafe.Pointer(&src))
	return runtime.Typedslicecopy(t, rdst, rsrc)
}

/*
	TODO(xsw):

// typedmemclrpartial is like typedmemclr but assumes that
// dst points off bytes into the value and only clears size bytes.
//
//go:noescape
func typedmemclrpartial(t *abi.Type, ptr unsafe.Pointer, off, size uintptr)

// typedarrayclear zeroes the value at ptr of an array of elemType,
// only clears len elem.
//
//go:noescape
func typedarrayclear(elemType *abi.Type, ptr unsafe.Pointer, len int)

//go:noescape
func typehash(t *abi.Type, p unsafe.Pointer, h uintptr) uintptr
*/
func verifyNotInHeapPtr(p uintptr) bool {
	return true
}

// Dummy annotation marking that the value x escapes,
// for use in cases where the reflect code is so clever that
// the compiler cannot follow.
func escapes(x any) {
	if dummy.b {
		dummy.x = x
	}
}

var dummy struct {
	b bool
	x any
}

// Dummy annotation marking that the content of value x
// escapes (i.e. modeling roughly heap=*x),
// for use in cases where the reflect code is so clever that
// the compiler cannot follow.
func contentEscapes(x unsafe.Pointer) {
	if dummy.b {
		escapes(*(*any)(x)) // the dereference may not always be safe, but never executed
	}
}

//go:nosplit
func noescape(p unsafe.Pointer) unsafe.Pointer {
	x := uintptr(p)
	return unsafe.Pointer(x ^ 0)
}

// Method returns a function value corresponding to v's i'th method.
// The arguments to a Call on the returned function should not include
// a receiver; the returned function will always use v as the receiver.
// Method panics if i is out of range or if v is a nil interface value.
func (v Value) Method(i int) Value {
	if v.typ() == nil {
		panic(&ValueError{"reflect.Value.Method", Invalid})
	}
	if v.flag&flagMethod != 0 || uint(i) >= uint(toRType(v.typ()).NumMethod()) {
		panic("reflect: Method index out of range")
	}
	if v.typ().Kind() == abi.Interface && v.IsNil() {
		panic("reflect: Method on nil interface value")
	}
	v.mustNotPointToPackedCallback()
	fl := v.flag.ro() | (v.flag & flagIndir)
	fl |= flag(Func)
	fl |= flag(i)<<flagMethodShift | flagMethod
	return Value{v.typ(), v.ptr, fl}
}

// NumMethod returns the number of methods in the value's method set.
//
// For a non-interface type, it returns the number of exported methods.
//
// For an interface type, it returns the number of exported and unexported methods.
func (v Value) NumMethod() int {
	if v.typ() == nil {
		panic(&ValueError{"reflect.Value.NumMethod", Invalid})
	}
	if v.flag&flagMethod != 0 {
		return 0
	}
	return toRType(v.typ()).NumMethod()
}

// MethodByName returns a function value corresponding to the method
// of v with the given name.
// The arguments to a Call on the returned function should not include
// a receiver; the returned function will always use v as the receiver.
// It returns the zero Value if no method was found.
func (v Value) MethodByName(name string) Value {
	if v.typ() == nil {
		panic(&ValueError{"reflect.Value.MethodByName", Invalid})
	}
	if v.flag&flagMethod != 0 {
		return Value{}
	}
	m, ok := toRType(v.typ()).MethodByName(name)
	if !ok {
		return Value{}
	}
	return v.Method(m.Index)
}

// NumField returns the number of fields in the struct v.
// It panics if v's Kind is not Struct.
func (v Value) NumField() int {
	v.mustBe(Struct)
	tt := (*structType)(unsafe.Pointer(v.typ()))
	return len(tt.Fields)
}

// Call calls the function v with the input arguments in.
// For example, if len(in) == 3, v.Call(in) represents the Go call v(in[0], in[1], in[2]).
// Call panics if v's Kind is not Func.
// It returns the output results as Values.
// As in Go, each input argument must be assignable to the
// type of the function's corresponding input parameter.
// If v is a variadic function, Call creates the variadic slice parameter
// itself, copying in the corresponding values.
func (v Value) Call(in []Value) []Value {
	v.mustBe(Func)
	v.mustBeExported()
	return v.call("Call", in)
}

// CallSlice calls the variadic function v with the input arguments in,
// assigning the slice in[len(in)-1] to v's final variadic argument.
// For example, if len(in) == 3, v.CallSlice(in) represents the Go call v(in[0], in[1], in[2]...).
// CallSlice panics if v's Kind is not Func or if v is not variadic.
// It returns the output results as Values.
// As in Go, each input argument must be assignable to the
// type of the function's corresponding input parameter.
func (v Value) CallSlice(in []Value) []Value {
	v.mustBe(Func)
	v.mustBeExported()
	return v.call("CallSlice", in)
}

type closure struct {
	fn  unsafe.Pointer
	env unsafe.Pointer
}

func toFFIWordArg(v Value) unsafe.Pointer {
	if v.flag&flagIndir != 0 {
		return v.ptr
	}
	// Direct-iface values store the pointer in v.ptr. v is a by-value copy,
	// so heap-allocate the word to keep it valid after this frame returns.
	p := new(unsafe.Pointer)
	*p = v.ptr
	return unsafe.Pointer(p)
}

func toFFIArg(v Value, typ *abi.Type) unsafe.Pointer {
	kind := typ.Kind()
	switch kind {
	case abi.Bool, abi.Int, abi.Int8, abi.Int16, abi.Int32, abi.Int64,
		abi.Uint, abi.Uint8, abi.Uint16, abi.Uint32, abi.Uint64, abi.Uintptr,
		abi.Float32, abi.Float64:
		if v.flag&flagIndir != 0 {
			return v.ptr
		} else {
			return unsafe.Pointer(&v.ptr)
		}
	case abi.Complex64, abi.Complex128:
		return unsafe.Pointer(v.ptr)
	case abi.Array:
		if v.flag&flagIndir != 0 {
			return v.ptr
		}
		return unsafe.Pointer(&v.ptr)
	case abi.Chan:
		return toFFIWordArg(v)
	case abi.Func:
		src := v.typ()
		if src.IsClosure() {
			src = src.StructType().Fields[0].Typ
		}
		if src.PublicFunc() != src || typ.PublicFunc() != typ {
			v = v.assignTo("reflect.Call", physicalType(typ), nil)
		}
		if v.flag&flagIndir != 0 {
			return v.ptr
		}
		return unsafe.Pointer(&v.ptr)
	case abi.Interface:
		i := v.Interface()
		iface := typ.InterfaceType()
		if len(iface.Methods) == 0 {
			return unsafe.Pointer(&i)
		}
		// Interface-valued reflect arguments carry the dynamic concrete type
		// in i. Using v.typ() here instead constructs an itab for the source
		// interface type itself, leaving method entries invalid when the
		// reflected callee invokes them.
		itab := runtime.NewItab(iface, rtypeOf(i))
		data := struct {
			itab *runtime.Itab
			data unsafe.Pointer
		}{itab, (*emptyInterface)(unsafe.Pointer(&i)).word}
		return unsafe.Pointer(&data)
	case abi.Map:
		return toFFIWordArg(v)
	case abi.Pointer:
		v.mustNotPointToPackedCallback()
		return toFFIWordArg(v)
	case abi.Slice:
		return v.ptr
	case abi.String:
		return v.ptr
	case abi.Struct:
		if v.flag&flagIndir != 0 {
			return v.ptr
		}
		return unsafe.Pointer(&v.ptr)
	case abi.UnsafePointer:
		return toFFIWordArg(v)
	}
	panic("reflect.toFFIArg unsupport type " + v.typ().String())
}

var (
	ffiTypeClosure = ffi.StructOf(ffi.TypePointer, ffi.TypePointer)
)

func toFFIType(typ *abi.Type) *ffi.Type {
	return toFFITypeIn(typ, nil)
}

// container is the record or array whose declaration selects field storage.
// A nil container describes a standalone argument or result.
func toFFITypeIn(typ, container *abi.Type) *ffi.Type {
	// Vector storage (including zero-length arrays and enclosing aggregates)
	// has alignment above the ordinary Go maximum of 8. libffi's scalar/struct
	// descriptions cannot represent its vector calling convention. Check before
	// skipping zero-sized fields; pointers and slice headers retain scalar ABI.
	if typ.Align_ > 8 {
		panic("reflect: libffi calls with vector storage are not supported")
	}
	kind := typ.Kind()
	switch kind {
	case abi.Bool, abi.Int, abi.Int8, abi.Int16, abi.Int32, abi.Int64,
		abi.Uint, abi.Uint8, abi.Uint16, abi.Uint32, abi.Uint64, abi.Uintptr,
		abi.Float32, abi.Float64, abi.Complex64, abi.Complex128:
		return ffi.Typ[kind]
	case abi.Array:
		st := typ.ArrayType()
		// An inline array inherits native element storage from an enclosing C
		// record or array. A named native array selects it in any container.
		if container == nil || !container.HasNativeLayout() {
			container = typ
		}
		return ffi.ArrayOf(toFFITypeIn(st.Elem, container), int(st.Len))
	case abi.Chan:
		return ffi.TypePointer
	case abi.Func:
		if typ.HasNativeLayout() {
			return ffiNativeFuncType(container)
		}
		return ffiTypeClosure
	case abi.Interface:
		return ffi.TypeInterface
	case abi.Map:
		return ffi.TypePointer
	case abi.Pointer:
		return ffi.TypePointer
	case abi.Slice:
		return ffi.TypeSlice
	case abi.String:
		return ffi.TypeString
	case abi.Struct:
		if typ.IsClosure() {
			return ffiTypeClosure
		}
		return ffiWidenGoPointerStruct(toFFIStructType(typ), typ)
	case abi.UnsafePointer:
		return ffi.TypePointer
	}
	panic("reflect.toFFIType unsupport type " + typ.String())
}

func toFFIStructType(typ *abi.Type) *ffi.Type {
	st := typ.StructType()
	fields := make([]*ffi.Type, 0, len(st.Fields))
	var off uintptr
	for _, fs := range st.Fields {
		if fs.Offset > off {
			fields, off = appendFFIPadding(fields, off, fs.Offset-off)
		}
		if fs.Typ.Size_ == 0 {
			continue
		}
		fields = append(fields, toFFITypeIn(fs.Typ, typ))
		off = fs.Offset + fs.Typ.Size_
	}
	// Ordinary trailing zero-sized fields can enlarge the Go-visible size
	// without changing llgo's callable ABI. HostLayout keeps that tail
	// protection in LLVM storage, including in enclosing aggregates, so
	// the FFI description must match Size_ wherever that padding is also
	// part of the calling convention.
	if off < typ.Size_ && structHasHostLayout(typ) && ffiHostLayoutTailPadding {
		fields, off = appendFFIPadding(fields, off, typ.Size_-off)
	}
	return ffi.StructOf(fields...)
}

func appendFFIPadding(fields []*ffi.Type, off, size uintptr) ([]*ffi.Type, uintptr) {
	for size > 0 {
		switch {
		case off%8 == 0 && size >= 8:
			fields = append(fields, ffi.TypeUint64)
			off += 8
			size -= 8
		case off%4 == 0 && size >= 4:
			fields = append(fields, ffi.TypeUint32)
			off += 4
			size -= 4
		case off%2 == 0 && size >= 2:
			fields = append(fields, ffi.TypeUint16)
			off += 2
			size -= 2
		default:
			fields = append(fields, ffi.TypeUint8)
			off++
			size--
		}
	}
	return fields, off
}

func omitFFIArg(typ *abi.Type) bool {
	// Keep the vector-storage diagnostic in toFFIType, including for empty
	// arrays with vector alignment.
	return ffiSkipEmptyArgs && typ.Size_ == 0 && typ.Align_ <= 8
}

func toFFISig(tin, tout []*abi.Type) (*ffi.Signature, error) {
	args := make([]*ffi.Type, 0, len(tin))
	for _, in := range tin {
		if omitFFIArg(in) {
			continue
		}
		args = append(args, toFFIType(in))
	}
	return ffi.NewSignature(toFFIRetType(tout), args...)
}

func toFFIRetType(tout []*abi.Type) *ffi.Type {
	switch n := len(tout); n {
	case 0:
		return ffi.TypeVoid
	case 1:
		return toFFIType(tout[0])
	default:
		fields := make([]*ffi.Type, n)
		for i, out := range tout {
			fields[i] = toFFIType(out)
		}
		return ffi.StructOf(fields...)
	}
}

func (v Value) closureFunc() *abi.FuncType {
	return toFuncType(v.typ_.StructType())
}

func (v Value) call(op string, in []Value) (out []Value) {
	if baremetalReflection {
		panic("reflect: dynamic calls require a function call provider")
	}
	var (
		ft   *abi.FuncType
		tin  []*abi.Type
		args []unsafe.Pointer
		fn   unsafe.Pointer
		env  unsafe.Pointer
		ret  unsafe.Pointer
		ioff int
	)
	method := v.flag&flagMethod != 0
	var native bool
	switch {
	case method:
		var rcvrtype *abi.Type
		rcvrtype, ft, fn = methodReceiver(op, v, int(v.flag)>>flagMethodShift)
		tin = append([]*abi.Type{rcvrtype}, ft.In...)
		ioff = 1
		var ptr unsafe.Pointer
		storeRcvr(v, unsafe.Pointer(&ptr))
		args = append(args, unsafe.Pointer(&ptr))
	case v.typ_.IsClosure():
		ft = v.typ_.StructType().Fields[0].Typ.FuncType()
		c := (*closure)(v.ptr)
		fn = c.fn
		env = c.env
		tin = ft.In
		if env != nil && ffi.ClosureEnvExplicit {
			tin = append([]*abi.Type{rtypeOf(unsafe.Pointer(nil))}, tin...)
			ioff = 1
			args = append(args, unsafe.Pointer(&env))
		}
	default:
		native = true
		if v.flag&flagIndir != 0 {
			fn = *(*unsafe.Pointer)(v.ptr)
		} else {
			fn = v.ptr
		}
		ft = v.typ_.FuncType()
		tin = ft.In
	}

	if fn == nil {
		panic("reflect.Value.Call: call of nil function")
	}

	isSlice := op == "CallSlice"
	n := len(ft.In)
	isVariadic := ft.Variadic()
	if isSlice {
		if !isVariadic {
			panic("reflect: CallSlice of non-variadic function")
		}
		if len(in) < n {
			panic("reflect: CallSlice with too few input arguments")
		}
		if len(in) > n {
			panic("reflect: CallSlice with too many input arguments")
		}
	} else {
		if isVariadic {
			n--
		}
		if len(in) < n {
			panic("reflect: Call with too few input arguments")
		}
		if !isVariadic && len(in) > n {
			panic("reflect: Call with too many input arguments")
		}
	}
	for _, x := range in {
		if x.Kind() == Invalid {
			panic("reflect: " + op + " using zero Value argument")
		}
	}
	for i := 0; i < n; i++ {
		if xt, targ := in[i].Type(), ft.In[i]; !xt.AssignableTo(toPublicType(targ)) {
			panic("reflect: " + op + " using " + xt.String() + " as type " + stringFor(targ))
		}
	}
	if !isSlice && isVariadic {
		// prepare slice for remaining values
		m := len(in) - n
		slice := MakeSlice(toRType(ft.In[n]), m, m)
		elem := toPublicType(ft.In[n].Elem()) // FIXME cast to slice type and Elem()
		for i := 0; i < m; i++ {
			x := in[n+i]
			if xt := x.Type(); !xt.AssignableTo(elem) {
				panic("reflect: cannot use " + xt.String() + " as type " + elem.String() + " in " + op)
			}
			slice.Index(i).Set(x)
		}
		origIn := in
		in = make([]Value, n+1)
		copy(in[:n], origIn)
		in[n] = slice
	}

	nin := len(in)
	if nin != len(ft.In) {
		panic("reflect.Value.Call: wrong argument count")
	}
	if useWasmReflectBridges {
		return callWasmBridge(ft, fn, env, method, native, args, in)
	}

	ffiArgs := make([]*ffi.Type, 0, len(tin)+4)
	for i := 0; i < ioff; i++ {
		ffiArgs = append(ffiArgs, toFFIType(tin[i]))
	}
	for i, arg := range in {
		typ := tin[ioff+i]
		if omitFFIArg(typ) {
			continue
		}
		if ffiCallSliceAsTriple && typ.Kind() == abi.Slice {
			h := (*unsafeheaderSlice)(arg.ptr)
			ffiArgs = append(ffiArgs, ffi.TypePointer, ffi.TypeInt, ffi.TypeInt)
			args = append(args, unsafe.Pointer(&h.Data), unsafe.Pointer(&h.Len), unsafe.Pointer(&h.Cap))
			continue
		}
		ffiArgs = append(ffiArgs, toFFIType(typ))
		args = append(args, toFFIArg(arg, typ))
	}

	sig, err := ffi.NewSignature(toFFIRetType(ft.Out), ffiArgs...)
	if err != nil {
		panic(err)
	}
	if sig.ReturnType() != ffi.TypeVoid {
		v := runtime.AllocZAligned(sig.ReturnType().ByteSize(), uintptr(sig.ReturnType().Alignment))
		// libffi expects rvalue to point to the return value storage.
		ret = v
	}

	ffi.CallWithEnv(sig, fn, env, ret, args...)
	tout := toRuntimeTypes(ft.Out)
	switch n := len(tout); n {
	case 0:
	case 1:
		return []Value{valueFromFFIResult(ret, tout[0], sig.ReturnType())}
	default:
		out = make([]Value, n)
		var off uintptr
		for i, tout := range tout {
			field, fieldOffset, next := ffiResultField(sig.ReturnType(), i, off)
			out[i] = valueFromFFIResult(add(ret, fieldOffset, ""), tout, field)
			off = next
		}
	}
	return
}

func valueFromFFIResult(ptr unsafe.Pointer, typ *abi.Type, ffiType *ffi.Type) Value {
	if ffiType.ByteSize() != typ.Size_ || ffiType.Alignment < uint16(typ.Align_) {
		storage := runtime.AllocZAligned(typ.Size_, uintptr(typ.Align_))
		size := ffiType.ByteSize()
		if typ.Size_ < size {
			size = typ.Size_
		}
		if size != 0 {
			memmove(storage, ptr, size)
		}
		ptr = storage
	}
	return valueFromCallResult(ptr, typ)
}

func toRuntimeTypes(typs []*abi.Type) []*abi.Type {
	switch n := len(typs); n {
	case 0:
		return nil
	case 1:
		return []*abi.Type{physicalType(typs[0])}
	default:
		rets := make([]*abi.Type, n)
		for i, typ := range typs {
			rets[i] = physicalType(typ)
		}
		return rets
	}
}

func valueFromCallResult(ptr unsafe.Pointer, typ *abi.Type) Value {
	v := NewAt(toType(typ), ptr).Elem()
	// NewAt exposes the result slot as addressable while unpacking it. Call
	// returns a value, even when its representation still points at that slot.
	v.flag &^= flagAddr
	if !typ.IsDirectIface() || v.flag&flagIndir == 0 {
		return v
	}
	switch typ.Kind() {
	case abi.Float32:
		fv := *(*float32)(v.ptr)
		v.ptr = unsafe.Pointer(uintptr(bitcast.FromFloat32(fv)))
	case abi.Float64:
		fv := *(*float64)(v.ptr)
		v.ptr = unsafe.Pointer(uintptr(bitcast.FromFloat64(fv)))
	default:
		// convert abi.Bool~abi.Uintptr and abi.Struct/abi.Array themselves.
		// struct/array elem conversion by caller func.
		if typ.Size_ < unsafe.Sizeof(0) {
			v.ptr = truncate(*(*unsafe.Pointer)(v.ptr), typ.Size_*8)
		} else {
			v.ptr = *(*unsafe.Pointer)(v.ptr)
		}
	}
	v.flag &^= flagIndir
	return v
}

func truncate(addr unsafe.Pointer, bits uintptr) unsafe.Pointer {
	mask := uintptr(1<<bits) - 1
	return unsafe.Pointer(uintptr(addr) & mask)
}

// v is a method receiver. Store at p the word which is used to
// encode that receiver at the start of the argument list.
// Reflect uses the "interface" calling convention for
// methods, which always uses one word to record the receiver.
func storeRcvr(v Value, p unsafe.Pointer) {
	t := v.typ()
	if t.Kind() == abi.Interface {
		// the interface data word becomes the receiver word
		iface := (*nonEmptyInterface)(v.ptr)
		*(*unsafe.Pointer)(p) = ifacePtrData(iface)
	} else if v.flag&flagIndir != 0 {
		if ifaceIndir(t) {
			*(*unsafe.Pointer)(p) = v.ptr
		} else if runtime.DirectIfaceData(t) {
			*(*unsafe.Pointer)(p) = v.ptr
		} else {
			*(*unsafe.Pointer)(p) = *(*unsafe.Pointer)(v.ptr)
		}
	} else {
		if ifaceIndir(t) {
			*(*unsafe.Pointer)(p) = *(*unsafe.Pointer)(v.ptr)
		} else if runtime.DirectIfaceData(t) {
			*(*unsafe.Pointer)(p) = unsafe.Pointer(&v.ptr)
		} else {
			*(*unsafe.Pointer)(p) = v.ptr
		}
	}
}

func ifacePtrData(i *nonEmptyInterface) unsafe.Pointer {
	if runtime.DirectIfaceData(i.itab.typ) {
		return unsafe.Pointer(&i.word)
	}
	return i.word
}

var stringType = rtypeOf("")

// MapIndex returns the value associated with key in the map v.
// It panics if v's Kind is not Map.
// It returns the zero Value if key is not found in the map or if v represents a nil map.
// As in Go, the key's value must be assignable to the map's key type.
func (v Value) MapIndex(key Value) Value {
	v.mustBe(Map)
	tt := (*mapType)(unsafe.Pointer(v.typ()))

	// Do not require key to be exported, so that DeepEqual
	// and other programs can use all the keys returned by
	// MapKeys as arguments to MapIndex. If either the map
	// or the key is unexported, though, the result will be
	// considered unexported. This is consistent with the
	// behavior for structs, which allow read but not write
	// of unexported fields.

	var e unsafe.Pointer
	// if (tt.Key == stringType || key.kind() == String) && tt.Key == key.typ() && tt.Elem.Size() <= maxValSize {
	// 	k := *(*string)(key.ptr)
	// 	e = mapaccess_faststr(v.typ(), v.pointer(), k)
	// } else {
	key = key.assignTo("reflect.Value.MapIndex", tt.Key, nil)
	var k unsafe.Pointer
	if key.flag&flagIndir != 0 {
		k = key.ptr
	} else {
		k = directValuePtr(key.ptr)
	}
	var ok bool
	e, ok = mapaccess(v.typ(), v.pointer(), k)
	if !ok {
		return Value{}
	}
	typ := tt.Elem
	fl := (v.flag | key.flag).ro()
	fl |= flag(typ.Kind())
	return copyVal(typ, fl, e)
}

// directValuePtr boxes a direct-interface value for a map operation.
// Keeping the address-taking here lets indirect keys and elements use their
// existing storage without boxing the Value parameters on entry.
//
//go:noinline
func directValuePtr(p unsafe.Pointer) unsafe.Pointer {
	return unsafe.Pointer(&p)
}

// MapKeys returns a slice containing all the keys present in the map,
// in unspecified order.
// It panics if v's Kind is not Map.
// It returns an empty slice if v represents a nil map.
func (v Value) MapKeys() []Value {
	v.mustBe(Map)
	tt := (*mapType)(unsafe.Pointer(v.typ()))
	keyType := tt.Key

	fl := v.flag.ro() | flag(keyType.Kind())

	m := v.pointer()
	mlen := int(0)
	if m != nil {
		mlen = maplen(m)
	}
	var it hiter
	mapiterinit(v.typ(), m, &it)
	a := make([]Value, mlen)
	var i int
	for i = 0; i < len(a); i++ {
		key := mapiterkey(&it)
		if key == nil {
			// Someone deleted an entry from the map since we
			// called maplen above. It's a data race, but nothing
			// we can do about it.
			break
		}
		a[i] = copyVal(keyType, fl, key)
		mapiternext(&it)
	}
	return a[:i]
}

// hiter's structure matches runtime.hiter's structure.
// Having a clone here allows us to embed a map iterator
// inside type MapIter so that MapIters can be re-used
// without doing any allocations.
type hiter struct {
	key         unsafe.Pointer
	elem        unsafe.Pointer
	t           unsafe.Pointer
	h           unsafe.Pointer
	buckets     unsafe.Pointer
	bptr        unsafe.Pointer
	overflow    *[]unsafe.Pointer
	oldoverflow *[]unsafe.Pointer
	startBucket uintptr
	offset      uint8
	wrapped     bool
	B           uint8
	i           uint8
	bucket      uintptr
	checkBucket uintptr
}

func (h *hiter) initialized() bool {
	return h.t != nil
}

// A MapIter is an iterator for ranging over a map.
// See Value.MapRange.
type MapIter struct {
	m     Value
	hiter hiter
}

// Key returns the key of iter's current map entry.
func (iter *MapIter) Key() Value {
	if !iter.hiter.initialized() {
		panic("MapIter.Key called before Next")
	}
	iterkey := mapiterkey(&iter.hiter)
	if iterkey == nil {
		panic("MapIter.Key called on exhausted iterator")
	}

	t := (*mapType)(unsafe.Pointer(iter.m.typ()))
	ktype := t.Key
	return copyVal(ktype, iter.m.flag.ro()|flag(ktype.Kind()), iterkey)
}

// SetIterKey assigns to v the key of iter's current map entry.
// It is equivalent to v.Set(iter.Key()), but it avoids allocating a new Value.
// As in Go, the key must be assignable to v's type and
// must not be derived from an unexported field.
func (v Value) SetIterKey(iter *MapIter) {
	if !iter.hiter.initialized() {
		panic("reflect: Value.SetIterKey called before Next")
	}
	iterkey := mapiterkey(&iter.hiter)
	if iterkey == nil {
		panic("reflect: Value.SetIterKey called on exhausted iterator")
	}

	v.mustBeAssignable()
	var target unsafe.Pointer
	if v.kind() == Interface {
		target = v.ptr
	}

	t := (*mapType)(unsafe.Pointer(iter.m.typ()))
	ktype := t.Key

	iter.m.mustBeExported() // do not let unexported m leak
	key := Value{ktype, iterkey, iter.m.flag | flag(ktype.Kind()) | flagIndir}
	key = key.assignTo("reflect.MapIter.SetKey", v.typ(), target)
	typedmemmove(v.typ(), v.ptr, key.ptr)
}

// Value returns the value of iter's current map entry.
func (iter *MapIter) Value() Value {
	if !iter.hiter.initialized() {
		panic("MapIter.Value called before Next")
	}
	iterelem := mapiterelem(&iter.hiter)
	if iterelem == nil {
		panic("MapIter.Value called on exhausted iterator")
	}

	t := (*mapType)(unsafe.Pointer(iter.m.typ()))
	vtype := t.Elem
	return copyVal(vtype, iter.m.flag.ro()|flag(vtype.Kind()), iterelem)
}

// SetIterValue assigns to v the value of iter's current map entry.
// It is equivalent to v.Set(iter.Value()), but it avoids allocating a new Value.
// As in Go, the value must be assignable to v's type and
// must not be derived from an unexported field.
func (v Value) SetIterValue(iter *MapIter) {
	if !iter.hiter.initialized() {
		panic("reflect: Value.SetIterValue called before Next")
	}
	iterelem := mapiterelem(&iter.hiter)
	if iterelem == nil {
		panic("reflect: Value.SetIterValue called on exhausted iterator")
	}

	v.mustBeAssignable()
	var target unsafe.Pointer
	if v.kind() == Interface {
		target = v.ptr
	}

	t := (*mapType)(unsafe.Pointer(iter.m.typ()))
	vtype := t.Elem

	iter.m.mustBeExported() // do not let unexported m leak
	elem := Value{vtype, iterelem, iter.m.flag | flag(vtype.Kind()) | flagIndir}
	elem = elem.assignTo("reflect.MapIter.SetValue", v.typ(), target)
	typedmemmove(v.typ(), v.ptr, elem.ptr)
}

// Next advances the map iterator and reports whether there is another
// entry. It returns false when iter is exhausted; subsequent
// calls to Key, Value, or Next will panic.
func (iter *MapIter) Next() bool {
	if !iter.m.IsValid() {
		panic("MapIter.Next called on an iterator that does not have an associated map Value")
	}
	if !iter.hiter.initialized() {
		mapiterinit(iter.m.typ(), iter.m.pointer(), &iter.hiter)
	} else {
		if mapiterkey(&iter.hiter) == nil {
			panic("MapIter.Next called on exhausted iterator")
		}
		mapiternext(&iter.hiter)
	}
	return mapiterkey(&iter.hiter) != nil
}

// Reset modifies iter to iterate over v.
// It panics if v's Kind is not Map and v is not the zero Value.
// Reset(Value{}) causes iter to not to refer to any map,
// which may allow the previously iterated-over map to be garbage collected.
func (iter *MapIter) Reset(v Value) {
	if v.IsValid() {
		v.mustBe(Map)
	}
	iter.m = v
	iter.hiter = hiter{}
}

// MapRange returns a range iterator for a map.
// It panics if v's Kind is not Map.
//
// Call Next to advance the iterator, and Key/Value to access each entry.
// Next returns false when the iterator is exhausted.
// MapRange follows the same iteration semantics as a range statement.
//
// Example:
//
//	iter := reflect.ValueOf(m).MapRange()
//	for iter.Next() {
//		k := iter.Key()
//		v := iter.Value()
//		...
//	}
func (v Value) MapRange() *MapIter {
	// This is inlinable to take advantage of "function outlining".
	// The allocation of MapIter can be stack allocated if the caller
	// does not allow it to escape.
	// See https://blog.filippo.io/efficient-go-apis-with-the-inliner/
	if v.kind() != Map {
		v.panicNotMap()
	}
	return &MapIter{m: v}
}

// Force slow panicking path not inlined, so it won't add to the
// inlining budget of the caller.
// TODO undo when the inliner is no longer bottom-up only.
//
//go:noinline
func (f flag) panicNotMap() {
	f.mustBe(Map)
}

// copyVal returns a Value containing the map key or value at ptr,
// allocating a new variable as needed.
func copyVal(typ *abi.Type, fl flag, ptr unsafe.Pointer) Value {
	if typ.IsClosure() {
		// Maps retain LLGo's physical two-word closure descriptor so bucket
		// evacuation copies both the code and environment pointers. Expose the
		// semantic Go kind on the reflected value, just as unpackEface does.
		fl = fl&^flagKindMask | flag(Func)
	}
	if typ.IfaceIndir() {
		// Copy result so future changes to the map
		// won't change the underlying value.
		c := unsafe_New(typ)
		typedmemmove(typ, c, ptr)
		return Value{typ, c, fl | flagIndir}
	}
	return Value{typ, *(*unsafe.Pointer)(ptr), fl}
}

// methodReceiver returns information about the receiver
// described by v. The Value v may or may not have the
// flagMethod bit set, so the kind cached in v.flag should
// not be used.
// The return value rcvrtype gives the method's actual receiver type.
// The return value t gives the method type signature (without the receiver).
// The return value fn is a pointer to the method code.
func methodReceiver(op string, v Value, methodIndex int) (rcvrtype *abi.Type, t *funcType, fn unsafe.Pointer) {
	i := methodIndex
	if v.typ().Kind() == abi.Interface {
		tt := (*interfaceType)(unsafe.Pointer(v.typ()))
		if uint(i) >= uint(len(tt.Methods)) {
			panic("reflect: internal error: invalid method index")
		}
		m := &tt.Methods[i]
		if !abi.IsExported(m.Name()) {
			panic("reflect: " + op + " of unexported method")
		}
		iface := (*nonEmptyInterface)(v.ptr)
		if iface.itab == nil {
			panic("reflect: " + op + " of method on nil interface value")
		}
		rcvrtype = iface.itab.typ
		fn = unsafe.Pointer(unsafe.Slice(&iface.itab.fun[0], i+1)[i])
		t = (*funcType)(unsafe.Pointer(m.Typ_))
	} else {
		rcvrtype = v.typ()
		ms := v.typ().ExportedMethods()
		if uint(i) >= uint(len(ms)) {
			panic("reflect: internal error: invalid method index")
		}
		m := ms[i]
		if !abi.IsExported(m.Name()) {
			panic("reflect: " + op + " of unexported method")
		}
		fn = unsafe.Pointer(m.Ifn_)
		t = (*funcType)(unsafe.Pointer(m.Mtyp_))
	}
	if rcvrtype.Kind() != abi.Pointer {
		// convert rcvrtype to abi.Pointer to match ifn call
		rcvrtype = toRType(rcvrtype).ptrTo()
	}
	return
}

// convertOp returns the function to convert a value of type src
// to a value of type dst. If the conversion is illegal, convertOp returns nil.
func convertOp(dst, src *abi.Type) func(Value, Type) Value {
	switch Kind(src.Kind()) {
	case Int, Int8, Int16, Int32, Int64:
		switch Kind(dst.Kind()) {
		case Int, Int8, Int16, Int32, Int64, Uint, Uint8, Uint16, Uint32, Uint64, Uintptr:
			return cvtInt
		case Float32, Float64:
			return cvtIntFloat
		case String:
			return cvtIntString
		}

	case Uint, Uint8, Uint16, Uint32, Uint64, Uintptr:
		switch Kind(dst.Kind()) {
		case Int, Int8, Int16, Int32, Int64, Uint, Uint8, Uint16, Uint32, Uint64, Uintptr:
			return cvtUint
		case Float32, Float64:
			return cvtUintFloat
		case String:
			return cvtUintString
		}

	case Float32, Float64:
		switch Kind(dst.Kind()) {
		case Int, Int8, Int16, Int32, Int64:
			return cvtFloatInt
		case Uint, Uint8, Uint16, Uint32, Uint64, Uintptr:
			return cvtFloatUint
		case Float32, Float64:
			return cvtFloat
		}

	case Complex64, Complex128:
		switch Kind(dst.Kind()) {
		case Complex64, Complex128:
			return cvtComplex
		}

	case String:
		if dst.Kind() == abi.Slice && pkgPathFor(dst.Elem()) == "" {
			switch Kind(dst.Elem().Kind()) {
			case Uint8:
				return cvtStringBytes
			case Int32:
				return cvtStringRunes
			}
		}

	case Slice:
		if dst.Kind() == abi.String && pkgPathFor(src.Elem()) == "" {
			switch Kind(src.Elem().Kind()) {
			case Uint8:
				return cvtBytesString
			case Int32:
				return cvtRunesString
			}
		}
		// "x is a slice, T is a pointer-to-array type,
		// and the slice and array types have identical element types."
		if dst.Kind() == abi.Pointer && dst.Elem().Kind() == abi.Array && src.Elem() == dst.Elem().Elem() {
			return cvtSliceArrayPtr
		}
		// "x is a slice, T is an array type,
		// and the slice and array types have identical element types."
		if dst.Kind() == abi.Array && src.Elem() == dst.Elem() {
			return cvtSliceArray
		}

	case Chan:
		if dst.Kind() == abi.Chan && specialChannelAssignability(dst, src) {
			return cvtDirect
		}
	case Func:
		if dst.Kind() == abi.Func {
			return cvtFunc
		}
	}

	// dst and src have same underlying type.
	if haveIdenticalUnderlyingType(dst, src, false) {
		return cvtDirect
	}

	// dst and src are non-defined pointer types with same underlying base type.
	if dst.Kind() == abi.Pointer && nameFor(dst) == "" &&
		src.Kind() == abi.Pointer && nameFor(src) == "" &&
		haveIdenticalUnderlyingType(elem(dst), elem(src), false) {
		return cvtDirect
	}

	if implements(dst, src) {
		if src.Kind() == abi.Interface {
			return cvtI2I
		}
		return cvtT2I
	}

	return nil
}

// _64bit = true on 64-bit systems, false on 32-bit systems
const is64bit = (1 << (^uintptr(0) >> 63) / 2) == 1

// makeInt returns a Value of type t equal to bits (possibly truncated),
// where t is a signed or unsigned int type.
func makeInt(f flag, bits uint64, t Type) Value {
	typ := t.common()
	ptr := unsafe_New(typ)
	switch typ.Size() {
	case 1:
		*(*uint8)(ptr) = uint8(bits)
	case 2:
		*(*uint16)(ptr) = uint16(bits)
	case 4:
		*(*uint32)(ptr) = uint32(bits)
	case 8:
		*(*uint64)(ptr) = bits
	}
	return Value{typ, ptr, f | flagIndir | flag(typ.Kind())}
}

// makeFloat returns a Value of type t equal to v (possibly truncated to float32),
// where t is a float32 or float64 type.
func makeFloat(f flag, v float64, t Type) Value {
	typ := t.common()
	ptr := unsafe_New(typ)
	switch typ.Size() {
	case 4:
		*(*float32)(ptr) = float32(v)
	case 8:
		*(*float64)(ptr) = v
	}
	return Value{typ, ptr, f | flagIndir | flag(typ.Kind())}
}

// makeFloat32 returns a Value of type t equal to v, where t is a float32 type.
func makeFloat32(f flag, v float32, t Type) Value {
	typ := t.common()
	ptr := unsafe_New(typ)
	*(*float32)(ptr) = v
	return Value{typ, ptr, f | flagIndir | flag(typ.Kind())}
}

// makeComplex returns a Value of type t equal to v (possibly truncated to complex64),
// where t is a complex64 or complex128 type.
func makeComplex(f flag, v complex128, t Type) Value {
	typ := t.common()
	ptr := unsafe_New(typ)
	switch typ.Size() {
	case 8:
		*(*complex64)(ptr) = complex64(v)
	case 16:
		*(*complex128)(ptr) = v
	}
	return Value{typ, ptr, f | flagIndir | flag(typ.Kind())}
}

func makeString(f flag, v string, t Type) Value {
	ret := New(t).Elem()
	ret.SetString(v)
	ret.flag = ret.flag&^flagAddr | f
	return ret
}

func makeBytes(f flag, v []byte, t Type) Value {
	ret := New(t).Elem()
	ret.SetBytes(v)
	ret.flag = ret.flag&^flagAddr | f
	return ret
}

func makeRunes(f flag, v []rune, t Type) Value {
	ret := New(t).Elem()
	ret.setRunes(v)
	ret.flag = ret.flag&^flagAddr | f
	return ret
}

// These conversion functions are returned by convertOp
// for classes of conversions. For example, the first function, cvtInt,
// takes any value v of signed int type and returns the value converted
// to type t, where t is any signed or unsigned int type.

// convertOp: intXX -> [u]intXX
func cvtInt(v Value, t Type) Value {
	return makeInt(v.flag.ro(), uint64(v.Int()), t)
}

// convertOp: uintXX -> [u]intXX
func cvtUint(v Value, t Type) Value {
	return makeInt(v.flag.ro(), v.Uint(), t)
}

// convertOp: floatXX -> intXX
func cvtFloatInt(v Value, t Type) Value {
	return makeInt(v.flag.ro(), uint64(int64(v.Float())), t)
}

// convertOp: floatXX -> uintXX
func cvtFloatUint(v Value, t Type) Value {
	return makeInt(v.flag.ro(), uint64(v.Float()), t)
}

// convertOp: intXX -> floatXX
func cvtIntFloat(v Value, t Type) Value {
	return makeFloat(v.flag.ro(), float64(v.Int()), t)
}

// convertOp: uintXX -> floatXX
func cvtUintFloat(v Value, t Type) Value {
	return makeFloat(v.flag.ro(), float64(v.Uint()), t)
}

// convertOp: floatXX -> floatXX
func cvtFloat(v Value, t Type) Value {
	if v.Type().Kind() == Float32 && t.Kind() == Float32 {
		// Don't do any conversion if both types have underlying type float32.
		// This avoids converting to float64 and back, which will
		// convert a signaling NaN to a quiet NaN. See issue 36400.
		return makeFloat32(v.flag.ro(), *(*float32)(v.ptr), t)
	}
	return makeFloat(v.flag.ro(), v.Float(), t)
}

// convertOp: complexXX -> complexXX
func cvtComplex(v Value, t Type) Value {
	return makeComplex(v.flag.ro(), v.Complex(), t)
}

// convertOp: intXX -> string
func cvtIntString(v Value, t Type) Value {
	s := "\uFFFD"
	if x := v.Int(); int64(rune(x)) == x {
		s = string(rune(x))
	}
	return makeString(v.flag.ro(), s, t)
}

// convertOp: uintXX -> string
func cvtUintString(v Value, t Type) Value {
	s := "\uFFFD"
	if x := v.Uint(); uint64(rune(x)) == x {
		s = string(rune(x))
	}
	return makeString(v.flag.ro(), s, t)
}

// convertOp: []byte -> string
func cvtBytesString(v Value, t Type) Value {
	return makeString(v.flag.ro(), string(v.Bytes()), t)
}

// convertOp: string -> []byte
func cvtStringBytes(v Value, t Type) Value {
	return makeBytes(v.flag.ro(), []byte(v.String()), t)
}

// convertOp: []rune -> string
func cvtRunesString(v Value, t Type) Value {
	return makeString(v.flag.ro(), string(v.runes()), t)
}

// convertOp: string -> []rune
func cvtStringRunes(v Value, t Type) Value {
	return makeRunes(v.flag.ro(), []rune(v.String()), t)
}

// A slice can point into a packed C record. A Go array pointer must use
// the same slots after it leaves reflection; an array value can copy them.
func sliceArrayCallbackSlots(v Value, array *abi.Type) (src, dst flag) {
	if !wideGoCallbackSlots || array.Len() == 0 {
		return 0, 0
	}
	return callbackSlotFlag(array.Elem(), v.flag&flagNarrowCallback != 0), callbackSlotFlag(array, false)
}

// convertOp: []T -> *[N]T
func cvtSliceArrayPtr(v Value, t Type) Value {
	array := t.common().Elem()
	n := array.Len()
	if n > v.Len() {
		panic("reflect: cannot convert slice with length " + itoa(v.Len()) + " to pointer to array with length " + itoa(n))
	}
	src, dst := sliceArrayCallbackSlots(v, array)
	if src != dst {
		panic("reflect: cannot convert slice to array pointer with a different callback layout")
	}
	h := (*unsafeheaderSlice)(v.ptr)
	return Value{t.common(), h.Data, v.flag.ro() | flag(Pointer) | dst}
}

// convertOp: []T -> [N]T
func cvtSliceArray(v Value, t Type) Value {
	n := t.Len()
	if n > v.Len() {
		panic("reflect: cannot convert slice with length " + itoa(v.Len()) + " to array with length " + itoa(n))
	}
	h := (*unsafeheaderSlice)(v.ptr)
	typ := t.common()
	srcSlot, dstSlot := sliceArrayCallbackSlots(v, typ)
	dst := Value{typ, unsafe_New(typ), flag(Array) | flagIndir | v.flag.ro() | dstSlot}
	if srcSlot == flagNarrowCallback || dstSlot == flagNarrowCallback {
		dst.setCallbackArray(Value{typ, h.Data, flag(Array) | flagIndir | srcSlot})
	} else {
		typedmemmove(typ, dst.ptr, h.Data)
	}
	return dst
}

// convertOp: direct copy
func cvtDirect(v Value, typ Type) Value {
	f := v.flag
	t := typ.common()
	ptr := v.ptr
	if f&flagAddr != 0 {
		// indirect, mutable word - make a copy
		c := unsafe_New(t)
		typedmemmove(t, c, ptr)
		ptr = c
		f &^= flagAddr
	}
	return Value{t, ptr, v.flag.ro() | f} // v.flag.ro()|f == f?
}

// MakeFunc can give a closure a native public type. Keep its environment
// when converting the value, including a conversion to its own type.
func cvtFunc(v Value, typ Type) Value {
	v = v.goValue()
	dst := typ.common()
	if v.typ().IsClosure() {
		src := &v.closureFunc().Type
		if dst.HasNativeLayout() && !src.HasNativeLayout() {
			return v.nativeFuncValue("reflect.Value.Convert", dst)
		}
		target := closureOf(dst.FuncType())
		if src != dst && src.PublicFunc() == dst.PublicFunc() {
			return v.adaptFuncFrame(target, dst)
		}
		return cvtDirect(v, toRType(target))
	}
	alias := v.typ().NativeFuncAlias()
	if dst.HasNativeLayout() {
		return cvtDirect(v, typ)
	}
	target := closureOf(dst.FuncType())
	if alias != nil {
		return v.nativeAliasClosure(target, alias)
	}
	return v.adaptFuncFrame(target, dst)
}

// convertOp: concrete -> interface
func cvtT2I(v Value, typ Type) Value {
	target := unsafe_New(typ.common())
	x := valueInterface(v, false)
	if typ.NumMethod() == 0 {
		*(*any)(target) = x
	} else {
		ifaceE2I(typ.common(), x, target)
	}
	return Value{typ.common(), target, v.flag.ro() | flagIndir | flag(Interface)}
}

// convertOp: interface -> interface
func cvtI2I(v Value, typ Type) Value {
	if v.IsNil() {
		ret := Zero(typ)
		ret.flag |= v.flag.ro()
		return ret
	}
	return cvtT2I(v.Elem(), typ)
}

//go:linkname chancap github.com/xgo-dev/llgo/runtime/internal/runtime.ChanCap
func chancap(ch unsafe.Pointer) int

//go:linkname chanlen github.com/xgo-dev/llgo/runtime/internal/runtime.ChanLen
func chanlen(ch unsafe.Pointer) int

//go:linkname makemap github.com/xgo-dev/llgo/runtime/internal/runtime.MakeMap
func makemap(t *abi.Type, cap int) (m unsafe.Pointer)

//go:linkname maplen github.com/xgo-dev/llgo/runtime/internal/runtime.MapLen
func maplen(ch unsafe.Pointer) int

//go:linkname mapaccess github.com/xgo-dev/llgo/runtime/internal/runtime.MapAccess2
func mapaccess(t *abi.Type, m unsafe.Pointer, key unsafe.Pointer) (val unsafe.Pointer, ok bool)

//go:linkname mapassign0 github.com/xgo-dev/llgo/runtime/internal/runtime.MapAssign
func mapassign0(t *abi.Type, m unsafe.Pointer, key unsafe.Pointer) unsafe.Pointer

func mapassign(t *abi.Type, m unsafe.Pointer, key, val unsafe.Pointer) {
	contentEscapes(key)
	contentEscapes(val)
	p := mapassign0(t, m, key)
	runtime.Typedmemmove(t.Elem(), p, val)
}

// //go:noescape
// func mapassign_faststr0(t *abi.Type, m unsafe.Pointer, key string, val unsafe.Pointer)

// func mapassign_faststr(t *abi.Type, m unsafe.Pointer, key string, val unsafe.Pointer) {
// 	contentEscapes((*unsafeheader.String)(unsafe.Pointer(&key)).Data)
// 	contentEscapes(val)
// 	mapassign_faststr0(t, m, key, val)
// }

//go:linkname mapdelete github.com/xgo-dev/llgo/runtime/internal/runtime.MapDelete
func mapdelete(t *abi.Type, m unsafe.Pointer, key unsafe.Pointer)

//go:noescape
// func mapdelete_faststr(t *abi.Type, m unsafe.Pointer, key string)

//go:linkname mapiterinit github.com/xgo-dev/llgo/runtime/internal/runtime.mapiterinit
func mapiterinit(t *abi.Type, m unsafe.Pointer, it *hiter)

func mapiterkey(it *hiter) (key unsafe.Pointer) {
	return it.key
}

func mapiterelem(it *hiter) (elem unsafe.Pointer) {
	return it.elem
}

//go:linkname mapiternext github.com/xgo-dev/llgo/runtime/internal/runtime.mapiternext
func mapiternext(it *hiter)

//go:linkname mapclear github.com/xgo-dev/llgo/runtime/internal/runtime.mapclear
func mapclear(t *abi.Type, m unsafe.Pointer)

//go:linkname typehash github.com/xgo-dev/llgo/runtime/internal/runtime.typehashImpl
func typehash(t *abi.Type, p unsafe.Pointer, h uintptr) uintptr

//go:linkname makechan github.com/xgo-dev/llgo/runtime/internal/runtime.NewChan
func makechan(eltSize, cap int) unsafe.Pointer

// MakeSlice creates a new zero-initialized slice value
// for the specified slice type, length, and capacity.
func MakeSlice(typ Type, len, cap int) Value {
	if typ.Kind() != Slice {
		panic("reflect.MakeSlice of non-slice type")
	}
	if len < 0 {
		panic("reflect.MakeSlice: negative len")
	}
	if cap < 0 {
		panic("reflect.MakeSlice: negative cap")
	}
	if len > cap {
		panic("reflect.MakeSlice: len > cap")
	}

	et := physicalType((*sliceType)(unsafe.Pointer(&typ.(*rtype).t)).Elem)
	s := unsafeheaderSlice{Data: unsafe_NewArray(et, cap), Len: len, Cap: cap}
	return Value{&typ.(*rtype).t, unsafe.Pointer(&s), flagIndir | flag(Slice)}
}

// MakeChan creates a new channel with the specified type and buffer size.
func MakeChan(typ Type, buffer int) Value {
	if typ.Kind() != Chan {
		panic("reflect.MakeChan of non-chan type")
	}
	if buffer < 0 {
		panic("reflect.MakeChan: negative buffer size")
	}
	if typ.ChanDir() != BothDir {
		panic("reflect.MakeChan: unidirectional channel type")
	}
	t := typ.common()
	elem := t.Elem()
	var ch unsafe.Pointer
	if elem.Pointers() {
		ch = unsafe.Pointer(runtime.NewChanAligned(int(elem.Size()), buffer, int(elem.Align_)))
	} else {
		ch = unsafe.Pointer(runtime.NewChanNoScanAligned(int(elem.Size()), buffer, int(elem.Align_)))
	}
	return Value{t, ch, flag(Chan)}
}

// MakeMap creates a new map with the specified type.
func MakeMap(typ Type) Value {
	return MakeMapWithSize(typ, 0)
}

// MakeMapWithSize creates a new map with the specified type
// and initial space for approximately n elements.
func MakeMapWithSize(typ Type, n int) Value {
	if typ.Kind() != Map {
		panic("reflect.MakeMapWithSize of non-map type")
	}
	t := typ.common()
	m := makemap(t, n)
	return Value{t, m, flag(Map)}
}

// Comparable reports whether the value v is comparable.
// If the type of v is an interface, this checks the dynamic type.
// If this reports true then v.Interface() == x will not panic for any x,
// nor will v.Equal(u) for any Value u.
func (v Value) Comparable() bool {
	k := v.Kind()
	switch k {
	case Invalid:
		return false

	case Array:
		switch v.Type().Elem().Kind() {
		case Interface, Array, Struct:
			for i := 0; i < v.Type().Len(); i++ {
				if !v.Index(i).Comparable() {
					return false
				}
			}
			return true
		}
		return v.Type().Comparable()

	case Interface:
		return v.IsNil() || v.Elem().Comparable()

	case Struct:
		for i := 0; i < v.NumField(); i++ {
			if !v.Field(i).Comparable() {
				return false
			}
		}
		return true

	default:
		return v.Type().Comparable()
	}
}

// Clear clears the contents of a map or zeros the contents of a slice.
//
// It panics if v's Kind is not [Map] or [Slice].
func (v Value) Clear() {
	switch v.Kind() {
	case Slice:
		sh := *(*unsafeheaderSlice)(v.ptr)
		if sh.Len == 0 || sh.Data == nil {
			return
		}
		st := (*sliceType)(unsafe.Pointer(v.typ()))
		elem := physicalType(st.Elem)
		step, slot := v.callbackElement(elem)
		if slot == flagNarrowCallback {
			c.Memset(sh.Data, 0, uintptr(sh.Len)*step)
			return
		}
		for i := 0; i < sh.Len; i++ {
			typedmemclr(elem, unsafe.Add(sh.Data, uintptr(i)*step))
		}
	case Map:
		mapclear(v.typ(), v.pointer())
	default:
		panic(&ValueError{"reflect.Value.Clear", v.Kind()})
	}
}

//go:linkname sliceclear github.com/xgo-dev/llgo/runtime/internal/runtime.SliceClear
func sliceclear(t *abi.Type, s unsafeheaderSlice)

//go:linkname ifaceE2I github.com/xgo-dev/llgo/runtime/internal/runtime.IfaceE2I
func ifaceE2I(t *abi.Type, src any, dst unsafe.Pointer)
