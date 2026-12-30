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

package ssa

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"go/token"
	"go/types"

	llabi "github.com/xgo-dev/llgo/internal/abi"
	"github.com/xgo-dev/llgo/internal/optlevel"
	"github.com/xgo-dev/llgo/runtime/abi"
	"github.com/xgo-dev/llvm"
)

// -----------------------------------------------------------------------------

// The FieldAddr instruction yields the address of Field of *struct X.
//
// The field is identified by its index within the field list of the
// struct type of X.
//
// Dynamically, this instruction panics if X evaluates to a nil
// pointer.
//
// Type() returns a (possibly named) *types.Pointer.
//
// Example printed form:
//
//	t1 = &t0.name [#1]
func (b Builder) FieldAddr(x Expr, idx int) Expr {
	dbgInstrf("FieldAddr %v, %d\n", x.impl, idx)
	prog := b.Prog
	b.assertStaticNilDeref(x)
	tstruc := prog.Elem(x.Type)
	telem := prog.Field(tstruc, idx)
	pt := prog.Pointer(telem)
	return Expr{llvm.CreateStructGEP(b.impl, prog.storageType(tstruc), x.impl, idx), pt}
}

// The Field instruction yields the value of Field of struct X.
func (b Builder) Field(x Expr, idx int) Expr {
	dbgInstrf("Field %v, %d\n", x.impl, idx)
	return b.getField(x, idx)
}

func (b Builder) getField(x Expr, idx int) Expr {
	if x.kind == vkSIMD {
		storage := b.Prog.rawType(x.RawType().Underlying())
		return b.getField(Expr{b.simdToStorage(x.impl, x.Type), storage}, idx)
	}
	tfld := b.Prog.Field(x.Type, idx)
	fld := llvm.CreateExtractValue(b.impl, x.impl, idx)
	fld = b.unwrapStructField(x.Type, idx, fld)
	return Expr{fld, tfld}
}

// -----------------------------------------------------------------------------

func (b Builder) Complex(r, i Expr) Expr {
	dbgInstrf("Complex %v, %v\n", r.impl, i.impl)
	prog := b.Prog
	var t Type
	switch kind := r.raw.Type.Underlying().(*types.Basic).Kind(); kind {
	case types.Float64:
		t = prog.Complex128()
	case types.Float32:
		t = prog.Complex64()
	}
	return b.aggregateValue(t, r.impl, i.impl)
}

// MakeString creates a new string from a C string pointer and length.
func (b Builder) MakeString(cstr Expr, n ...Expr) (ret Expr) {
	dbgInstrf("MakeString %v\n", cstr.impl)
	pkg := b.Pkg
	prog := b.Prog
	ret.Type = prog.String()
	if len(n) == 0 {
		ret.impl = b.Call(pkg.rtFunc("StringFromCStr"), cstr).impl
	} else {
		// TODO(xsw): remove Convert
		ret.impl = b.Call(pkg.rtFunc("StringFrom"), cstr, b.Convert(prog.Int(), n[0])).impl
	}
	return
}

// StringData returns the data pointer of a string.
func (b Builder) StringData(x Expr) Expr {
	dbgInstrf("StringData %v\n", x.impl)
	typ := b.Prog.Pointer(b.Prog.Byte())
	ptr := llvm.CreateExtractValue(b.impl, x.impl, 0)
	return Expr{b.fromStorageValue(typ, ptr), typ}
}

// StringLen returns the length of a string.
func (b Builder) StringLen(x Expr) Expr {
	dbgInstrf("StringLen %v\n", x.impl)
	ptr := llvm.CreateExtractValue(b.impl, x.impl, 1)
	return Expr{ptr, b.Prog.Int()}
}

// -----------------------------------------------------------------------------

// SliceData returns the data pointer of a slice.
func (b Builder) SliceData(x Expr) Expr {
	dbgInstrf("SliceData %v\n", x.impl)
	ty := x.Type.RawType()
	tySlice := ty.Underlying().(*types.Slice)
	typ := b.Prog.Pointer(b.Prog.rawType(tySlice.Elem()))
	ptr := llvm.CreateExtractValue(b.impl, x.impl, 0)
	return Expr{b.fromStorageValue(typ, ptr), typ}
}

// SliceLen returns the length of a slice.
func (b Builder) SliceLen(x Expr) Expr {
	dbgInstrf("SliceLen %v\n", x.impl)
	ptr := llvm.CreateExtractValue(b.impl, x.impl, 1)
	return Expr{ptr, b.Prog.Int()}
}

// SliceCap returns the length of a slice cap.
func (b Builder) SliceCap(x Expr) Expr {
	dbgInstrf("SliceCap %v\n", x.impl)
	ptr := llvm.CreateExtractValue(b.impl, x.impl, 2)
	return Expr{ptr, b.Prog.Int()}
}

// -----------------------------------------------------------------------------

// The IndexAddr instruction yields the address of the element at
// index `idx` of collection `x`.  `idx` is an integer expression.
//
// The elements of maps and strings are not addressable; use Lookup (map),
// Index (string), or MapUpdate instead.
//
// Dynamically, this instruction panics if `x` evaluates to a nil *array
// pointer.
//
// Example printed form:
//
//	t2 = &t0[t1]
func (b Builder) IndexAddr(x, idx Expr) Expr {
	dbgInstrf("IndexAddr %v, %v\n", x.impl, idx.impl)
	prog := b.Prog
	telem := prog.Index(x.Type)
	pt := prog.Pointer(telem)
	switch t := x.raw.Type.Underlying().(type) {
	case *types.Slice:
		ptr := b.SliceData(x)
		max := b.SliceLen(x)
		idx = b.checkIndex(idx, max)
		idx = b.physicalPointerIndex(idx)
		indices := []llvm.Value{idx.impl}
		return Expr{llvm.CreateInBoundsGEP(b.impl, prog.storageType(telem), ptr.impl, indices), pt}
	case *types.Pointer:
		ar := t.Elem().Underlying().(*types.Array)
		max := prog.IntVal(uint64(ar.Len()), prog.Int())
		idx = b.checkIndex(idx, max)
		idx = b.physicalPointerIndex(idx)
		if !isKnownNonNilArrayBase(x.impl) {
			b.AssertNilDeref(x)
		}
	}
	indices := []llvm.Value{idx.impl}
	return Expr{llvm.CreateInBoundsGEP(b.impl, prog.storageType(telem), x.impl, indices), pt}
}

func (b Builder) mapLitIndexAddr(x, idx Expr) Expr {
	prog := b.Prog
	telem := prog.Index(x.Type)
	pt := prog.Pointer(telem)
	idx = b.physicalPointerIndex(idx)
	indices := []llvm.Value{idx.impl}
	return Expr{llvm.CreateInBoundsGEP(b.impl, prog.storageType(telem), x.impl, indices), pt}
}

func isKnownNonNilArrayBase(v llvm.Value) bool {
	if !v.IsAGlobalValue().IsNil() || !v.IsAAllocaInst().IsNil() {
		return true
	}
	if call := v.IsACallInst(); !call.IsNil() {
		if fn := call.CalledValue().IsAFunction(); !fn.IsNil() {
			switch fn.Name() {
			case "github.com/xgo-dev/llgo/runtime/internal/runtime.AllocU",
				"github.com/xgo-dev/llgo/runtime/internal/runtime.AllocAtomicU",
				"github.com/xgo-dev/llgo/runtime/internal/runtime.AllocAtomicZ",
				"github.com/xgo-dev/llgo/runtime/internal/runtime.AllocZ":
				return true
			}
		}
	}
	return false
}

func isConstantInt(x Expr) (v int64, ok bool) {
	if rv := x.impl.IsAConstantInt(); !rv.IsNil() {
		v = rv.SExtValue()
		ok = true
	}
	return
}

func isConstantUint(x Expr) (v uint64, ok bool) {
	if rv := x.impl.IsAConstantInt(); !rv.IsNil() {
		v = rv.ZExtValue()
		ok = true
	}
	return
}

// indexNeedsCheck reports whether idx may be outside [0, max).
// Constant indexes proven in range against a constant max need no check.
func indexNeedsCheck(idx Expr, max Expr) bool {
	if idx.kind == vkSigned {
		v, ok := isConstantInt(idx)
		if !ok || v < 0 {
			return true
		}
		m, ok := isConstantInt(max)
		return !ok || v >= m
	}
	v, ok := isConstantUint(idx)
	if !ok {
		return true
	}
	m, ok := isConstantUint(max)
	return !ok || v >= m
}

func (b Builder) boundsArg(idx Expr) (Expr, bool) {
	signed := idx.kind == vkSigned
	typ := b.Prog.Int64()
	if idx.impl.Type() != typ.ll {
		idx.impl = castInt(b, idx.impl, idx.Type, typ)
	}
	idx.Type = typ
	return idx, signed
}

// checkIndex panics if idx is outside [0, max) and converts idx to the native
// word size for GEP. max is a non-negative len/cap, so a single unsigned
// comparison idx >=u max also rejects signed negatives (they become large
// unsigned values). On 32-bit targets a 64-bit index is still compared as i64
// and truncated only after that check.
func (b Builder) checkIndex(idx Expr, max Expr) Expr {
	prog := b.Prog
	// GEP indexes use the native word size. Keep a wider index intact until
	// after its bounds check: truncating first can turn an out-of-range uint64
	// into an apparently valid 32-bit index.
	signed := idx.kind == vkSigned
	var typ Type
	if signed {
		typ = prog.Int()
	} else {
		typ = prog.Uint()
	}
	toNative := func(idx Expr) Expr {
		if prog.SizeOf(idx.Type) != prog.SizeOf(typ) {
			srcType := idx.Type
			idx.Type = typ
			idx.impl = castUintptr(b, idx.impl, srcType, typ)
		}
		return idx
	}
	if prog.disableBoundsChecks {
		return toNative(idx)
	}
	extended := prog.SizeOf(idx.Type) > prog.SizeOf(typ)
	nativeIdx := idx
	if !extended {
		nativeIdx = toNative(idx)
	}
	if indexNeedsCheck(idx, max) {
		checkIdx, checkLimit := nativeIdx, max
		if extended {
			checkIdx, _ = b.boundsArg(idx)
			checkLimit, _ = b.boundsArg(max)
		}
		check := Expr{llvm.CreateICmp(b.impl, llvm.IntUGE, checkIdx.impl, checkLimit.impl), prog.Bool()}
		blks := b.Func.MakeBlocks(2)
		b.If(check, blks[0], blks[1])
		b.SetBlockEx(blks[0], AtEnd, false)
		if extended {
			panicIndex := "PanicExtendIndexU"
			if signed {
				panicIndex = "PanicExtendIndex"
			}
			fn := b.Pkg.rtFunc(RuntimeSymbol(panicIndex, "PanicIndex", "PanicIndexU", "PanicExtendIndex", "PanicExtendIndexU"))
			checkBytes := prog.SizeOf(checkIdx.Type)
			wordBytes := prog.SizeOf(prog.Uint())
			if checkBytes != 8 || wordBytes != 4 {
				panic(fmt.Sprintf("ssa: extended index split requires 64-bit index and 32-bit word, got %d-bit index and %d-bit word", checkBytes*8, wordBytes*8))
			}
			lo := Expr{castInt(b, checkIdx.impl, checkIdx.Type, prog.Uint()), prog.Uint()}
			hi64 := llvm.CreateLShr(b.impl, checkIdx.impl, llvm.ConstInt(checkIdx.ll, uint64(wordBytes*8), false))
			hiType := prog.Uint()
			if signed {
				hiType = prog.Int()
			}
			hi := Expr{castInt(b, hi64, prog.Uint64(), hiType), hiType}
			b.InlineCall(fn, hi, lo, max)
			b.Jump(blks[0])
		} else if b.Pkg.hasRuntimeFunc("PanicIndexSite") {
			// Non-extended emit, with the continuation block's address as a
			// third argument: the runtime prints it verbatim, which pins
			// the exact bounds check without any traceback support.
			siteFn := b.Pkg.rtFunc(RuntimeSymbol("PanicIndexSite", "PanicIndexSite"))
			// BlockAddress constant, resolved by LLVM after layout: reading
			// blks[1].first here would yield 0 for fail blocks that get laid
			// out after this call site.
			pcExpr := Expr{llvm.CreatePtrToInt(b.impl, blks[1].Addr().impl, prog.Uint().ll), prog.Uint()}
			b.InlineCall(siteFn, nativeIdx, max, pcExpr)
			// The site call never returns (it panics), so the fail block
			// ends in unreachable instead of the post-call self jump the
			// noreturn-free original shape needed.
			b.impl.CreateUnreachable()
		} else {
			// Older runtimes (for example a hosted LLGO_ROOT from another
			// checkout) do not provide the optional site-capture entry.
			// Keep the bounds check correct and fall back to the standard
			// panic entry; the site address is diagnostic-only.
			panicIndex := "PanicIndexU"
			if signed {
				panicIndex = "PanicIndex"
			}
			fn := b.Pkg.rtFunc(RuntimeSymbol(panicIndex, "PanicIndex", "PanicIndexU", "PanicExtendIndex", "PanicExtendIndexU"))
			b.InlineCall(fn, nativeIdx, max)
			b.Jump(blks[0])
		}
		b.SetBlockEx(blks[1], AtEnd, false)
		b.blk.last = blks[1].last
	}
	if extended {
		nativeIdx = toNative(idx)
	}
	return nativeIdx
}

// The Index instruction yields element Index of collection X, an array,
// string or type parameter containing an array, a string, a pointer to an,
// array or a slice.
//
// Example printed form:
//
//	t2 = t0[t1]
func (b Builder) Index(x, idx Expr, takeAddr func() (addr Expr, zero bool)) Expr {
	dbgInstrf("Index %v, %v\n", x.impl, idx.impl)
	prog := b.Prog
	var telem Type
	var ptr Expr
	var max Expr
	var zero bool
	switch t := x.raw.Type.Underlying().(type) {
	case *types.Basic:
		if t.Kind() != types.String {
			panic(fmt.Errorf("invalid operation: cannot index %v", t))
		}
		telem = prog.rawType(types.Typ[types.Byte])
		ptr = b.StringData(x)
		max = b.StringLen(x)
	case *types.Array:
		telem = prog.Index(x.Type)
		ptr, zero = takeAddr()
		max = prog.IntVal(uint64(t.Len()), prog.Int())
	}
	idx = b.checkIndex(idx, max)
	idx = b.physicalPointerIndex(idx)
	if zero {
		return prog.Zero(telem)
	}
	if ptr.IsNil() {
		ptr = b.Alloc(x.Type, false)
		b.impl.CreateStore(x.impl, ptr.impl)
	}
	pt := prog.Pointer(telem)
	indices := []llvm.Value{idx.impl}
	buf := Expr{llvm.CreateInBoundsGEP(b.impl, prog.storageType(telem), ptr.impl, indices), pt}
	return b.Load(buf)
}

// -----------------------------------------------------------------------------

// The Slice instruction yields a slice of an existing string, slice
// or *array X between optional integer bounds Low and High.
//
// Dynamically, this instruction panics if X evaluates to a nil *array
// pointer.
//
// Type() returns string if the type of X was string, otherwise a
// *types.Slice with the same element type as X.
//
// Example printed form:
//
//	t1 = slice t0[1:]
func (b Builder) Slice(x, low, high, max Expr) (ret Expr) {
	dbgInstrf("Slice %v, %v, %v\n", x.impl, low.impl, high.impl)
	prog := b.Prog
	// Check the original widths before FitIntSize can truncate a wide index.
	nativeIndices := (low.IsNil() || prog.SizeOf(low.Type) <= prog.SizeOf(prog.Int())) &&
		(high.IsNil() || prog.SizeOf(high.Type) <= prog.SizeOf(prog.Int()))
	var nCap Expr
	var nEltSize Expr
	var base Expr
	var lowIsNil = low.IsNil()
	var lowArg Expr
	var highArg Expr
	var maxArg Expr
	var lowSigned = true
	var highSigned = true
	var maxSigned = true
	var upperIsLen bool
	if lowIsNil {
		low = prog.IntVal(0, prog.Int())
		lowArg = prog.IntVal(0, prog.Int64())
	} else {
		lowArg, lowSigned = b.boundsArg(low)
		low = b.FitIntSize(low)
	}
	if !high.IsNil() {
		highArg, highSigned = b.boundsArg(high)
		high = b.FitIntSize(high)
	}
	if !max.IsNil() {
		maxArg, maxSigned = b.boundsArg(max)
		max = b.FitIntSize(max)
	}
	switch t := x.raw.Type.Underlying().(type) {
	case *types.Basic:
		if t.Kind() != types.String {
			panic(fmt.Errorf("invalid operation: cannot slice %v", t))
		}
		if high.IsNil() {
			high = b.StringLen(x)
			highArg, highSigned = b.boundsArg(high)
		}
		ret.Type = x.Type
		if prog.disableBoundsChecks {
			ret.impl = b.stringSliceUnchecked(x, low, high).impl
		} else if nativeIndices && lowSigned && highSigned {
			// StringSlice takes signed native ints. StringSlice2 preserves wider
			// or unsigned bounds for bounds checks and panic messages.
			ret.impl = b.InlineCall(b.Pkg.rtFunc("StringSlice"), x, low, high).impl
		} else {
			ret.impl = b.InlineCall(b.Pkg.rtFunc("StringSlice2"), x, lowArg, highArg, prog.BoolVal(lowSigned), prog.BoolVal(highSigned)).impl
		}
		return
	case *types.Slice:
		nEltSize = SizeOf(prog, prog.Index(x.Type))
		nCap = b.SliceCap(x)
		if !prog.disableBoundsChecks && lowIsNil && !high.IsNil() && max.IsNil() && nativeIndices {
			// s[:high] keeps its data pointer and capacity. A single unsigned
			// comparison also rejects negative indices, even when len < cap.
			invalid := llvm.CreateICmp(b.impl, llvm.IntUGT, high.impl, nCap.impl)
			invalid = b.impl.CreateIntrinsic(prog.Bool().ll, llvm.LookupIntrinsicID("llvm.expect"), []llvm.Value{
				invalid, prog.BoolVal(false).impl,
			}, "")
			blocks := b.Func.MakeBlocks(2)
			failure, success := blocks[0], blocks[1]
			b.If(Expr{invalid, prog.Bool()}, failure, success)
			b.SetBlockEx(failure, AtEnd, false)
			if b.PanicSite != nil {
				b.PanicSite(b)
			}
			b.Call(b.Pkg.rtFunc("NewSlice2"), b.SliceData(x), nEltSize, nCap, lowArg, highArg,
				prog.BoolVal(true), prog.BoolVal(highSigned), prog.BoolVal(false))
			b.endPanicBlock(failure)
			b.ContinueAt(success)
			return Expr{b.impl.CreateInsertValue(x.impl, high.impl, 1, ""), x.Type}
		}
		if high.IsNil() {
			high = b.SliceLen(x)
			highArg, highSigned = b.boundsArg(high)
		}
		ret.Type = x.Type
		base = b.SliceData(x)
	case *types.Pointer:
		telem := t.Elem()
		switch te := telem.Underlying().(type) {
		case *types.Array:
			// Array slicing dereferences its operand even for p[:0] and *[0]T.
			// Keep the check before the full-array fast path as well as bounds
			// lowering: constructing a slice need not access any array memory.
			if !isKnownNonNilArrayBase(x.impl) {
				b.AssertNilDeref(x)
			}
			elem := prog.rawType(te.Elem())
			ret.Type = prog.Slice(elem)
			nEltSize = SizeOf(prog, elem)
			nCap = prog.IntVal(uint64(te.Len()), prog.Int())
			upperIsLen = true
			if high.IsNil() {
				if lowIsNil && max.IsNil() && !prog.disableBoundsChecks {
					ret.impl = b.unsafeSlice(x, nCap.impl, nCap.impl).impl
					return
				}
				high = nCap
				highArg, highSigned = b.boundsArg(high)
			}
			base = x
		}
	}
	if prog.disableBoundsChecks {
		upper := nCap
		if !max.IsNil() {
			upper = max
		}
		ret.impl = b.sliceUnchecked(ret.Type, base, low, high, upper).impl
		return
	}
	if max.IsNil() {
		newSlice := func() Expr {
			return b.InlineCall(b.Pkg.rtFunc("NewSlice2"), base, nEltSize, nCap, lowArg, highArg,
				prog.BoolVal(lowSigned), prog.BoolVal(highSigned), prog.BoolVal(upperIsLen))
		}
		level := prog.Target().effectiveOptLevel()
		if x.kind == vkSlice && (level == optlevel.O2 || level == optlevel.O3) {
			// Keep these full-width comparisons in sync with runtime.NewSlice2.
			// Every input on the failure edge must panic in that helper.
			limit, _ := b.boundsArg(nCap)
			highBad := llvm.CreateICmp(b.impl, llvm.IntUGT, highArg.impl, limit.impl)
			lowBad := llvm.CreateICmp(b.impl, llvm.IntUGT, lowArg.impl, highArg.impl)
			failed := Expr{b.impl.CreateOr(highBad, lowBad, ""), prog.Bool()}
			blocks := b.Func.MakeBlocks(2)
			b.If(failed, blocks[0], blocks[1])
			b.SetBlockEx(blocks[0], AtEnd, false)
			if b.PanicSite != nil {
				b.PanicSite(b)
			}
			newSlice() // runtime preserves the priority and signedness of the failing bound
			b.endPanicBlock(blocks[0])
			b.ContinueAt(blocks[1])
			return b.sliceUnchecked(ret.Type, base, low, high, nCap)
		}
		ret.impl = newSlice().impl
		return
	}
	ret.impl = b.InlineCall(
		b.Pkg.rtFunc("NewSlice3Bounds"),
		base,
		nEltSize,
		nCap,
		lowArg,
		highArg,
		maxArg,
		prog.BoolVal(lowSigned),
		prog.BoolVal(highSigned),
		prog.BoolVal(maxSigned),
		prog.BoolVal(upperIsLen),
	).impl
	return
}

func (b Builder) stringSliceUnchecked(x, low, high Expr) Expr {
	data := b.StringData(x)
	advanced := b.Advance(data, low)
	beforeEnd := llvm.CreateICmp(b.impl, llvm.IntSLT, low.impl, b.StringLen(x).impl)
	data.impl = llvm.CreateSelect(b.impl, beforeEnd, advanced.impl, data.impl)
	length := b.impl.CreateSub(high.impl, low.impl, "")
	return b.unsafeString(data.impl, length)
}

func (b Builder) sliceUnchecked(t Type, base, low, high, upper Expr) Expr {
	length := b.impl.CreateSub(high.impl, low.impl, "")
	capacity := b.impl.CreateSub(upper.impl, low.impl, "")
	advanced := b.Advance(base, low)
	zero := llvm.ConstInt(capacity.Type(), 0, false)
	hasCapacity := llvm.CreateICmp(b.impl, llvm.IntSGT, capacity, zero)
	if !b.Prog.disableBoundsChecks {
		// After the bounds check, a nonempty result always has remaining capacity.
		empty := llvm.CreateICmp(b.impl, llvm.IntEQ, length, zero)
		valid := b.impl.CreateOr(empty, hasCapacity, "")
		b.impl.CreateIntrinsic(b.Prog.Void().ll, llvm.LookupIntrinsicID("llvm.assume"), []llvm.Value{valid}, "")
	}
	base.impl = llvm.CreateSelect(b.impl, hasCapacity, advanced.impl, base.impl)
	ret := b.unsafeSlice(base, length, capacity)
	ret.Type = t
	return ret
}

// SliceLit creates a new slice with the specified elements.
func (b Builder) SliceLit(t Type, elts ...Expr) Expr {
	prog := b.Prog
	telem := prog.Index(t)
	ptr := b.AllocU(telem, int64(len(elts)))
	for i, elt := range elts {
		b.Store(b.Advance(ptr, prog.Val(i)), elt)
	}
	size := llvm.ConstInt(prog.tyInt(), uint64(len(elts)), false)
	return b.unsafeSlice(ptr, size, size)
}

// The MakeSlice instruction yields a slice of length Len backed by a
// newly allocated array of length Cap.
//
// Both Len and Cap must be non-nil Values of integer type.
//
// (Alloc(types.Array) followed by Slice will not suffice because
// Alloc can only create arrays of constant length.)
//
// Type() returns a (possibly named) *types.Slice.
//
// Example printed form:
//
//	t1 = make []string 1:int t0
//	t1 = make StringSlice 1:int t0
func (b Builder) MakeSlice(t Type, len, cap Expr) (ret Expr) {
	return b.MakeSliceEx(t, len, cap, true)
}

func (b Builder) MakeSliceEx(t Type, len, cap Expr, heap bool) (ret Expr) {
	return b.makeSlice(t, len, cap, heap, -1)
}

// MakeSliceRounded allocates backing storage for append([]T(nil), make([]T, n)...),
// rounding capacity up to the allocator's size class on the common natural-alignment
// path while falling back to standard MakeSlice for 64-on-32 lengths, over-aligned
// elements, or zero-sized elements.
func (b Builder) MakeSliceRounded(t Type, length Expr) (ret Expr) {
	prog := b.Prog
	telem := prog.Index(t)
	if prog.SizeOf(length.Type) > prog.SizeOf(prog.Int()) ||
		prog.AlignOf(telem) > uint64(prog.GoWordSize()) ||
		prog.SizeOf(telem) == 0 {
		return b.makeSlice(t, length, length, true, -1)
	}
	length = b.FitIntSize(length)
	ret = b.InlineCall(b.Pkg.rtFunc("MakeSliceRounded"),
		length,
		prog.IntVal(prog.SizeOf(telem), prog.Int()),
		prog.BoolVal(prog.abi.HasPointers(telem.raw.Type)))
	ret.Type = t
	return
}

// MakeSliceStackCapacity preserves runtime length checks while using a
// statically bounded backing array whose lifetime was proved by the frontend.
func (b Builder) MakeSliceStackCapacity(t Type, len, cap Expr, capacity int64) Expr {
	return b.makeSlice(t, len, cap, false, capacity)
}

// stackVarBudget bounds one stack-resident variable or make backing array.
// Backends with fixed-size goroutine stacks (the baremetal fiber scheduler
// receives the target default-stack-size through SetPthreadStackSize) cannot
// absorb the hosted limits: an oversized alloca walks straight off the fiber
// stack, and the swap-point guard only runs at cooperative yields, so the
// corruption would stay silent. Fixed stacks therefore cap the budget at the
// configured size minus the fiber overhead — a budget-exact array would
// otherwise consume the whole stack before the guard margin, the entry chain
// and the frame's fixed prologue fit — and overflow the eligibility check to
// the heap helpers. Hosted and wasm targets keep each gate's historical limit.
func (p Program) stackVarBudget(legacy uint64) uint64 {
	stack := p.pthreadStackSize
	if stack == 0 || stack >= legacy {
		return legacy
	}
	if stack <= llabi.FiberStackOverhead {
		// Nothing fits safely above the overhead; everything goes to the heap.
		return 0
	}
	return stack - llabi.FiberStackOverhead
}

func (b Builder) makeSlice(t Type, len, cap Expr, heap bool, capacity int64) (ret Expr) {
	dbgInstrf("MakeSlice %v, %v, %v\n", t.RawType(), len.impl, cap.impl)
	prog := b.Prog
	telem := prog.Index(t)
	fn := "MakeSlice"
	if prog.SizeOf(len.Type) > prog.SizeOf(prog.Int()) || prog.SizeOf(cap.Type) > prog.SizeOf(prog.Int()) {
		fn = "MakeSlice64"
		len = b.fitInt64(len)
		cap = b.fitInt64(cap)
	} else {
		len = b.FitIntSize(len)
		cap = b.FitIntSize(cap)
	}
	args := []Expr{len, cap, prog.IntVal(prog.SizeOf(telem), prog.Int())}
	if !heap && prog.SizeOf(telem) != 0 {
		if capacity < 0 {
			capacity = int64(llabi.SmallStackBufferSize / prog.SizeOf(telem))
		}
	}
	if !heap && capacity > 0 && prog.SizeOf(telem) <= prog.stackVarBudget(llabi.MaxImplicitStackVarSize)/uint64(capacity) {
		buffer := b.uninitializedStackSlot(prog.Type(types.NewArray(telem.RawType(), capacity), GoDecl))
		args = append(args, prog.IntVal(prog.AlignOf(telem), prog.Int()), b.Convert(prog.VoidPtr(), buffer), prog.IntVal(uint64(capacity), prog.Int()), prog.BoolVal(prog.abi.HasPointers(telem.raw.Type)))
		fn += "Buffer"
		ret = b.InlineCall(b.Pkg.rtFunc(RuntimeSymbol(fn, "MakeSliceBuffer", "MakeSlice64Buffer")), args...)
		ret.Type = t
		return
	}
	if alignment := prog.AlignOf(telem); alignment > uint64(prog.GoWordSize()) {
		fn += "Aligned"
		args = append(args, prog.IntVal(alignment, prog.Int()))
	}
	args = append(args, prog.BoolVal(prog.abi.HasPointers(telem.raw.Type)))
	ret = b.InlineCall(b.Pkg.rtFunc(RuntimeSymbol(fn,
		"MakeSlice", "MakeSlice64", "MakeSliceAligned", "MakeSlice64Aligned")), args...)
	ret.Type = t
	return
}

// fit size to int
func (b Builder) FitIntSize(n Expr) Expr {
	prog := b.Prog
	typ := prog.Int()
	if prog.SizeOf(n.Type) != prog.SizeOf(typ) {
		srcType := n.Type
		n.impl = castInt(b, n.impl, srcType, typ)
	}
	n.Type = typ
	return n
}

// fitInt64 applies the conversion used for runtime's 64-bit make helpers.
// Equal-width signed and unsigned inputs have the same i64 representation.
func (b Builder) fitInt64(n Expr) Expr {
	typ := b.Prog.Int64()
	if n.impl.Type() != typ.ll {
		n.impl = castInt(b, n.impl, n.Type, typ)
	}
	n.Type = typ
	return n
}

// -----------------------------------------------------------------------------

// The MakeMap instruction creates a new hash-table-based map object
// and yields a value of kind map.
//
// t is a (possibly named) *types.Map.
//
// Example printed form:
//
//	t1 = make map[string]int t0
//	t1 = make StringIntMap t0
func (b Builder) MakeMap(t Type, nReserve Expr) (ret Expr) {
	return b.MakeMapEx(t, nReserve, true)
}

func (b Builder) MakeMapEx(t Type, nReserve Expr, heap bool) (ret Expr) {
	dbgInstrf("MakeMap %v, %v\n", t.RawType(), nReserve.impl)
	if nReserve.IsNil() {
		nReserve = b.Prog.Val(0)
	}
	nReserve = b.FitIntSize(nReserve)
	typ := b.abiType(t.raw.Type)
	if !heap {
		ht, bt := b.Prog.MapStackStorage(t)
		header := b.uninitializedStackSlot(ht)
		bucket := b.Prog.Zero(b.Prog.VoidPtr())
		if bt != nil {
			bucket = b.Convert(b.Prog.VoidPtr(), b.uninitializedStackSlot(bt))
		}
		ret = b.InlineCall(b.Pkg.rtFunc("MakeMapBuffer"), typ, nReserve, header, bucket)
		ret.Type = t
		return
	}
	ret = b.InlineCall(b.Pkg.rtFunc("MakeMap"), typ, nReserve)
	ret.Type = t
	return
}

// MapStackStorage shares the exact header/bucket layout and eligibility policy
// between escape-analysis reservation and allocation lowering.
func (p Program) MapStackStorage(t Type) (header, bucket Type) {
	header = p.rtType("Map")
	mt := t.RawType().Underlying().(*types.Map)
	if p.AlignOf(p.rawType(mt.Key())) <= uint64(p.GoWordSize()) && p.AlignOf(p.rawType(mt.Elem())) <= uint64(p.GoWordSize()) {
		bt := p.Type(p.abi.MapBucket(mt), GoDecl)
		// The bucket is a caller-owned stack slot like a make backing array;
		// keep it under the fixed-stack budget so a large-key/value map on a
		// fiber target cannot reserve an alloca bigger than the stack.
		if p.SizeOf(bt) <= p.stackVarBudget(llabi.MaxImplicitStackVarSize) {
			bucket = bt
		}
	}
	return
}

// The Lookup instruction yields element Index of collection map X.
// Index is the appropriate key type.
//
// If CommaOk, the result is a 2-tuple of the value above and a
// boolean indicating the result of a map membership test for the key.
// The components of the tuple are accessed using Extract.
//
// Example printed form:
//
//	t2 = t0[t1]
//	t5 = t3[t4],ok
func (b Builder) Lookup(x, key Expr, commaOk bool) (ret Expr) {
	dbgInstrf("Lookup %v, %v, %v\n", x.impl, key.impl, commaOk)
	prog := b.Prog
	typ := b.abiType(x.raw.Type)
	vtyp := prog.Elem(x.Type)
	vsize := prog.SizeOf(vtyp)
	kind := mapKeyFastKind(prog, x.raw.Type)
	arg := b.mapKeyAccessArg(x, key, kind)
	name := kind.accessName(commaOk)
	args := []Expr{typ, x, arg}
	// A miss must supply enough zero bytes at the alignment used by the load.
	valign := prog.AlignOf(vtyp)
	if vsize > abi.ZeroValSize || valign > abi.MapMaxInlineAlign {
		if commaOk {
			name = "MapAccess2Fat"
		} else {
			name = "MapAccess1Fat"
		}
		args = append(args, b.Pkg.mapZeroAddr(vsize, int(valign)))
	}
	fn := b.Pkg.rtFunc(RuntimeSymbol(name,
		"MapAccess1", "MapAccess2", "MapAccess1Fat", "MapAccess2Fat", "MapAccess1Fast32",
		"MapAccess2Fast32", "MapAccess1Fast64", "MapAccess2Fast64", "MapAccess1FastStr",
		"MapAccess2FastStr",
	))
	if commaOk {
		vals := b.Call(fn, args...)
		valuePtr := b.getField(vals, 0)
		valuePtr.Type = prog.Pointer(vtyp)
		val := b.Load(valuePtr)
		ok := b.getField(vals, 1).impl
		t := prog.Struct(vtyp, prog.Bool())
		return b.aggregateValue(t, val.impl, ok)
	} else {
		val := b.Call(fn, args...)
		val.Type = prog.Pointer(vtyp)
		ret = b.Load(val)
	}
	return
}

// The MapUpdate instruction updates the association of Map[Key] to
// Value.
//
// Pos() returns the ast.KeyValueExpr.Colon or ast.IndexExpr.Lbrack,
// if explicit in the source.
//
// Example printed form:
//
//	t0[t1] = t2
func (b Builder) MapUpdate(m, k, v Expr) {
	// Convert function declarations to proper closure form when stored in maps.
	// This ensures function values are correctly wrapped as closures, similar to
	// interface assignment (see MakeInterface).
	if v.kind == vkFuncDecl {
		typ := b.Prog.Type(v.raw.Type, GoDecl)
		v = checkExpr(v, typ.raw.Type, b)
	}
	dbgInstrf("MapUpdate %v[%v] = %v\n", m.impl, k.impl, v.impl)
	typ := b.abiType(m.raw.Type)
	kind := mapKeyFastKind(b.Prog, m.raw.Type)
	arg := b.mapKeyAssignArg(m, k, kind)
	ret := b.Call(b.Pkg.rtFunc(RuntimeSymbol(kind.assignName(),
		"MapAssign", "MapAssignFast32", "MapAssignFast64", "MapAssignFast32Ptr", "MapAssignFast64Ptr",
		"MapAssignFastStr",
	)), typ, m, arg)
	ret.Type = b.Prog.Pointer(v.Type)
	b.Store(ret, v)
}

func llvmConstant(v Expr) bool {
	return !v.impl.IsNil() && !v.impl.IsAConstant().IsNil()
}

func (b Builder) mapLitArray(suffix string, elems []Expr) Expr {
	n := len(elems)
	if n == 0 {
		panic("mapLitArray: empty elements")
	}
	prog := b.Prog
	arrTy := prog.Type(types.NewArray(elems[0].raw.Type, int64(n)), GoDecl)
	ok := true
	for _, e := range elems {
		if !llvmConstant(e) {
			ok = false
			break
		}
	}
	if ok {
		h := sha256.New()
		h.Write([]byte(elems[0].raw.Type.String()))
		h.Write([]byte{0})
		h.Write([]byte(suffix))
		for _, e := range elems {
			h.Write([]byte{0})
			h.Write([]byte(e.impl.String()))
		}
		name := "_llgo_maplit$" + base64.RawURLEncoding.EncodeToString(h.Sum(nil))
		g := b.Pkg.NewVarEx(name, prog.Pointer(arrTy))
		g.Init(prog.ConstArray(arrTy, elems))
		if !g.impl.IsNil() {
			g.impl.SetLinkage(llvm.PrivateLinkage)
			g.impl.SetGlobalConstant(true)
			g.impl.SetUnnamedAddr(true)
		}
		return g.Expr
	}
	ptr := b.AllocaT(arrTy)
	intTy := prog.Int()
	for i, e := range elems {
		b.Store(b.mapLitIndexAddr(ptr, prog.IntVal(uint64(i), intTy)), e)
	}
	return ptr
}

func (b Builder) StructLit(typ Type, fields []Expr) Expr {
	vals := make([]llvm.Value, len(fields))
	for i, f := range fields {
		vals[i] = f.impl
	}
	return b.aggregateValue(typ, vals...)
}

func (b Builder) MapLitLoop(m Expr, keys, vals []Expr) {
	n := len(keys)
	if n == 0 || n != len(vals) {
		panic("MapLitLoop: mismatched keys and values")
	}
	prog := b.Prog
	intTy := prog.Int()
	nVal := prog.IntVal(uint64(n), intTy)
	one := prog.IntVal(1, intTy)
	zero := prog.IntVal(0, intTy)
	keyArr := b.mapLitArray("k", keys)
	valArr := b.mapLitArray("v", vals)
	iPtr := b.AllocaT(intTy)
	b.Store(iPtr, zero)
	blks := b.Func.MakeBlocks(3)
	condBlk, bodyBlk, doneBlk := blks[0], blks[1], blks[2]
	b.Jump(condBlk)
	b.SetBlockEx(condBlk, AtEnd, false)
	i := b.Load(iPtr)
	b.If(b.BinOp(token.LSS, i, nVal), bodyBlk, doneBlk)
	b.SetBlockEx(bodyBlk, AtEnd, false)
	b.MapUpdate(m, b.Load(b.mapLitIndexAddr(keyArr, i)), b.Load(b.mapLitIndexAddr(valArr, i)))
	b.Store(iPtr, b.BinOp(token.ADD, i, one))
	b.Jump(condBlk)
	b.SetBlockEx(doneBlk, AtEnd, false)
	b.blk.last = doneBlk.last
}

type mapFastKind uint8

const (
	mapFastNone mapFastKind = iota
	mapFast32
	mapFast64
	mapFast32Ptr
	mapFast64Ptr
	mapFastStr
)

func mapKeyFastKind(prog Program, mapType types.Type) mapFastKind {
	m, ok := types.Unalias(mapType).Underlying().(*types.Map)
	if !ok {
		return mapFastNone
	}
	// The specialized runtime operations require values stored inline in the bucket.
	elem := prog.rawType(m.Elem())
	if abi.MapIndirectElem(prog.SizeOf(elem), prog.AlignOf(elem)) {
		return mapFastNone
	}
	ptrSize := prog.GoWordSize()
	key := types.Unalias(m.Key()).Underlying()
	switch key := key.(type) {
	case *types.Basic:
		switch key.Kind() {
		case types.Int32, types.Uint32:
			return mapFast32
		case types.Int64, types.Uint64:
			return mapFast64
		case types.Int, types.Uint, types.Uintptr:
			if ptrSize == 4 {
				return mapFast32
			} else if ptrSize == 8 {
				return mapFast64
			}
		case types.String:
			return mapFastStr
		case types.UnsafePointer:
			if ptrSize == 4 {
				return mapFast32Ptr
			} else if ptrSize == 8 {
				return mapFast64Ptr
			}
		}
	case *types.Pointer, *types.Chan:
		if ptrSize == 4 {
			return mapFast32Ptr
		} else if ptrSize == 8 {
			return mapFast64Ptr
		}
	}
	return mapFastNone
}

func (k mapFastKind) accessName(commaOK bool) string {
	suffix := "1"
	if commaOK {
		suffix = "2"
	}
	switch k {
	case mapFast32, mapFast32Ptr:
		return "MapAccess" + suffix + "Fast32"
	case mapFast64, mapFast64Ptr:
		return "MapAccess" + suffix + "Fast64"
	case mapFastStr:
		return "MapAccess" + suffix + "FastStr"
	default:
		return "MapAccess" + suffix
	}
}

func (k mapFastKind) assignName() string {
	switch k {
	case mapFast32:
		return "MapAssignFast32"
	case mapFast64:
		return "MapAssignFast64"
	case mapFast32Ptr:
		return "MapAssignFast32Ptr"
	case mapFast64Ptr:
		return "MapAssignFast64Ptr"
	case mapFastStr:
		return "MapAssignFastStr"
	default:
		return "MapAssign"
	}
}

func (k mapFastKind) deleteName() string {
	switch k {
	case mapFast32, mapFast32Ptr:
		return "MapDeleteFast32"
	case mapFast64, mapFast64Ptr:
		return "MapDeleteFast64"
	case mapFastStr:
		return "MapDeleteFastStr"
	default:
		return "MapDelete"
	}
}

func (b Builder) mapKeyAccessArg(m, key Expr, kind mapFastKind) Expr {
	switch kind {
	case mapFast32:
		if key.Type == b.Prog.Uint32() {
			return key
		}
		return b.Convert(b.Prog.Uint32(), key)
	case mapFast64:
		if key.Type == b.Prog.Uint64() {
			return key
		}
		return b.Convert(b.Prog.Uint64(), key)
	case mapFast32Ptr:
		return Expr{llvm.CreatePtrToInt(b.impl, key.impl, b.Prog.Uint32().ll), b.Prog.Uint32()}
	case mapFast64Ptr:
		return Expr{llvm.CreatePtrToInt(b.impl, key.impl, b.Prog.Uint64().ll), b.Prog.Uint64()}
	case mapFastStr:
		return key
	default:
		return b.mapKeyPtr(m, key)
	}
}

func (b Builder) mapKeyAssignArg(m, key Expr, kind mapFastKind) Expr {
	switch kind {
	case mapFast32Ptr, mapFast64Ptr:
		return Expr{castPtr(b.impl, key.impl, b.Prog.VoidPtr().ll), b.Prog.VoidPtr()}
	default:
		return b.mapKeyAccessArg(m, key, kind)
	}
}

// mapKeyPtr allocates a temporary key value and returns it as unsafe.Pointer.
// Use the map's declared key type for the allocation; in an instantiated
// generic function, the expression may still use a type-parameter representation
// with a different physical size.
func (b Builder) mapKeyPtr(m, x Expr) Expr {
	mapType, ok := m.raw.Type.Underlying().(*types.Map)
	if !ok {
		panic("mapKeyPtr called with non-map value")
	}
	typ := b.Prog.Type(mapType.Key(), GoDecl)
	// Generic map bodies can expose either the instantiated key type or the
	// type-parameter representation at this point. Keep the larger physical
	// representation so runtime mapassign never reads past the temporary key.
	if b.Prog.SizeOf(x.Type) > b.Prog.SizeOf(typ) {
		typ = x.Type
	}
	vtyp := b.Prog.VoidPtr()
	// Map helpers borrow the key address only for this call. Even indirect
	// keys are copied into map-owned storage before MapAssign returns.
	// Reserve one entry slot per operation, including in loops, and charge
	// typed field roots against the same budget as other lowering helpers.
	var vptr Expr
	if b.Func.reserveEscapeStack(typ) {
		vptr = b.uninitializedStackSlot(typ)
	} else {
		vptr = b.AllocU(typ)
	}
	if !types.Identical(typ.RawType(), x.RawType()) {
		x = b.ChangeType(typ, x)
	}
	b.Store(vptr, x)
	return Expr{vptr.impl, vtyp}
}

// -----------------------------------------------------------------------------

// The Range instruction yields an iterator over the domain and range
// of X, which must be a string or map.
//
// Elements are accessed via Next.
//
// Type() returns an opaque and degenerate "rangeIter" type.
//
// Pos() returns the ast.RangeStmt.For.
//
// Example printed form:
//
//	t0 = range "hello":string
func (b Builder) Range(x Expr) Expr {
	switch x.kind {
	case vkString:
		return b.InlineCall(b.Pkg.rtFunc("NewStringIter"), x)
	case vkMap:
		typ := b.abiType(x.raw.Type)
		return b.InlineCall(b.Pkg.rtFunc("NewMapIter"), typ, x)
	}
	panic("unsupport range for " + x.raw.Type.String())
}

// RangeBorrowed keeps its iterator in this invocation when the shared stack
// budget permits. The iterator must not outlive the function's frame.
func (b Builder) RangeBorrowed(x Expr) Expr {
	switch x.kind {
	case vkString:
		typ := b.Prog.rtType("StringIter")
		if b.Func.reserveEscapeStack(typ) {
			return b.InlineCall(b.Pkg.rtFunc("NewStringIterBuffer"), x, b.uninitializedStackSlot(typ))
		}
	case vkMap:
		typ := b.Prog.rtType("llgoMapIter")
		if b.Func.reserveEscapeStack(typ) {
			return b.InlineCall(b.Pkg.rtFunc("NewMapIterBuffer"), b.abiType(x.raw.Type), x, b.uninitializedStackSlot(typ))
		}
	}
	return b.Range(x)
}

// The Next instruction reads and advances the (map or string)
// iterator Iter and returns a 3-tuple value (ok, k, v).  If the
// iterator is not exhausted, ok is true and k and v are the next
// elements of the domain and range, respectively.  Otherwise ok is
// false and k and v are undefined.
//
// Components of the tuple are accessed using Extract.
//
// The IsString field distinguishes iterators over strings from those
// over maps, as the Type() alone is insufficient: consider
// map[int]rune.
//
// Type() returns a *types.Tuple for the triple (ok, k, v).
// The types of k and/or v may be types.Invalid.
//
// Example printed form:
//
//	t1 = next t0
func (b Builder) Next(typ Type, iter Expr, isString bool) Expr {
	if isString {
		return b.InlineCall(b.Pkg.rtFunc("StringIterNext"), iter)
	}
	prog := b.Prog
	ktyp := prog.Type(typ.raw.Type.Underlying().(*types.Map).Key(), GoDecl)
	vtyp := prog.Type(typ.raw.Type.Underlying().(*types.Map).Elem(), GoDecl)
	rets := b.InlineCall(b.Pkg.rtFunc("MapIterNext"), iter)
	ok := b.getField(rets, 0).impl
	t := prog.Struct(prog.Bool(), ktyp, vtyp)
	blks := b.Func.MakeBlocks(3)
	b.If(Expr{ok, prog.Bool()}, blks[0], blks[1])
	b.SetBlockEx(blks[2], AtEnd, false)
	phi := b.Phi(t)
	phi.AddIncoming(b, blks[:2], func(i int, blk BasicBlock) Expr {
		b.SetBlockEx(blk, AtEnd, false)
		if i == 0 {
			k := b.getField(rets, 1).impl
			v := b.getField(rets, 2).impl
			valTrue := b.aggregateValue(t, prog.BoolVal(true).impl,
				b.Load(Expr{k, prog.Pointer(ktyp)}).impl,
				b.Load(Expr{v, prog.Pointer(vtyp)}).impl)
			b.Jump(blks[2])
			return valTrue
		}
		valFalse := b.aggregateValue(t, prog.BoolVal(false).impl,
			prog.Zero(ktyp).impl,
			prog.Zero(vtyp).impl)
		b.Jump(blks[2])
		return valFalse
	})
	b.SetBlockEx(blks[2], AtEnd, false)
	b.blk.last = blks[2].last
	return phi.Expr
}

// The MakeChan instruction creates a new channel object and yields a
// value of kind chan.
//
// Type() returns a (possibly named) *types.Chan.
//
// Pos() returns the ast.CallExpr.Lparen for the make(chan) that
// created it.
//
// Example printed form:
//
//	t0 = make chan int 0
//	t0 = make IntChan 0
//
//	type MakeChan struct {
//		register
//		Size Value // int; size of buffer; zero => synchronous.
//	}
func (b Builder) MakeChan(t Type, size Expr) (ret Expr) {
	dbgInstrf("MakeChan %v, %v\n", t.RawType(), size.impl)
	prog := b.Prog
	eltSize := prog.IntVal(prog.SizeOf(prog.Elem(t)), prog.Int())
	fn := "NewChan"
	if prog.SizeOf(size.Type) > prog.SizeOf(prog.Int()) {
		fn = "NewChan64"
		size = b.fitInt64(size)
	} else {
		size = b.FitIntSize(size)
	}
	ret.Type = t
	args := []Expr{eltSize, size}
	if alignment := prog.AlignOf(prog.Elem(t)); alignment > uint64(prog.GoWordSize()) {
		fn += "Aligned"
		args = append(args, prog.IntVal(alignment, prog.Int()))
	}
	ret.impl = b.InlineCall(b.Pkg.rtFunc(RuntimeSymbol(fn,
		"NewChan", "NewChan64", "NewChanAligned", "NewChan64Aligned")), args...).impl
	return
}

// The Send instruction sends X on channel Chan.
//
// Pos() returns the ast.SendStmt.Arrow, if explicit in the source.
//
// Example printed form:
//
//	send t0 <- t1
func (b Builder) Send(ch Expr, x Expr) (ret Expr) {
	dbgInstrf("Send %v, %v\n", ch.impl, x.impl)
	prog := b.Prog
	eltSize := prog.IntVal(prog.SizeOf(prog.Elem(ch.Type)), prog.Int())
	sp := b.StackSave()
	ret = b.InlineCall(b.Pkg.rtFunc("ChanSend"), ch, b.toPtr(x), eltSize)
	b.StackRestore(sp)
	return
}

func (b Builder) toPtr(x Expr) Expr {
	typ := x.Type
	vtyp := b.Prog.VoidPtr()
	vptr := b.Alloc(typ, false)
	b.Store(vptr, x)
	return Expr{vptr.impl, vtyp}
}

func (b Builder) Recv(ch Expr, commaOk bool) (ret Expr) {
	dbgInstrf("Recv %v, %v\n", ch.impl, commaOk)
	prog := b.Prog
	eltSize := prog.IntVal(prog.SizeOf(prog.Elem(ch.Type)), prog.Int())
	etyp := prog.Elem(ch.Type)
	sp := b.StackSave()
	ptr := b.Alloc(etyp, false)
	ok := b.InlineCall(b.Pkg.rtFunc("ChanRecv"), ch, ptr, eltSize)
	// Receive buffers use function-entry slots and remain valid across
	// StackRestore. Keep result materialization before restore as a conservative,
	// consistent ordering for channel receives.
	val := b.Load(ptr)
	if prog.SizeOf(etyp) != 0 { // Zero-sized Load returns a constant, not an instruction.
		val.SetVolatile(true)
	}
	b.StackRestore(sp)
	if commaOk {
		t := prog.Struct(etyp, prog.Bool())
		return b.aggregateValue(t, val.impl, ok.impl)
	} else {
		return val
	}
}

type SelectState struct {
	Chan  Expr // channel to use (for send or receive)
	Value Expr // value to send (for send)
	Send  bool // direction of case (SendOnly or RecvOnly)
}

// The Select instruction tests whether (or blocks until) one
// of the specified sent or received states is entered.
//
// Let n be the number of States for which Dir==RECV and T_i (0<=i<n)
// be the element type of each such state's Chan.
// Select returns an n+2-tuple
//
//	(index int, recvOk bool, r_0 T_0, ... r_n-1 T_n-1)
//
// The tuple's components, described below, must be accessed via the
// Extract instruction.
//
// If Blocking, select waits until exactly one state holds, i.e. a
// channel becomes ready for the designated operation of sending or
// receiving; select chooses one among the ready states
// pseudorandomly, performs the send or receive operation, and sets
// 'index' to the index of the chosen channel.
//
// If !Blocking, select doesn't block if no states hold; instead it
// returns immediately with index equal to -1.
//
// If the chosen channel was used for a receive, the r_i component is
// set to the received value, where i is the index of that state among
// all n receive states; otherwise r_i has the zero value of type T_i.
// Note that the receive index i is not the same as the state
// index index.
//
// The second component of the triple, recvOk, is a boolean whose value
// is true iff the selected operation was a receive and the receive
// successfully yielded a value.
//
// Pos() returns the ast.SelectStmt.Select.
//
// Example printed form:
//
//	t3 = select nonblocking [<-t0, t1<-t2]
//	t4 = select blocking []
func (b Builder) Select(states []*SelectState, blocking bool) (ret Expr) {
	sp := b.StackSave()
	prog := b.Prog
	ops := make([]Expr, len(states))
	for i, s := range states {
		ops[i] = b.chanOp(s)
	}
	ret = b.callSelect(states, ops, blocking)
	chosen := b.getField(ret, 0).impl
	recvOK := b.getField(ret, 1).impl
	if !blocking {
		// Non-blocking selects return (isel, recvOK, tryOK). tryOK reports
		// whether a case was selected, including receives from a closed channel.
		tryOK := b.getField(ret, 2).impl
		chosen = llvm.CreateSelect(b.impl, tryOK, chosen, prog.Val(-1).impl)
	}
	results := []llvm.Value{chosen, recvOK}
	typs := []Type{prog.Int(), prog.Bool()}
	for i, s := range states {
		if !s.Send {
			etyp := b.Prog.Elem(s.Chan.Type)
			// Receive buffers use function-entry slots and remain valid across
			// StackRestore. Keep result materialization before restore as a
			// conservative, consistent ordering for channel receives.
			typs = append(typs, etyp)
			valuePtr := b.getField(ops[i], 1)
			valuePtr.Type = prog.Pointer(etyp)
			r := b.Load(valuePtr)
			if prog.SizeOf(etyp) != 0 { // Zero-sized Load returns a constant.
				r.SetVolatile(true)
			}
			results = append(results, r.impl)
		}
	}
	b.StackRestore(sp)
	return b.aggregateValue(b.Prog.Struct(typs...), results...)
}

func (b Builder) callSelect(states []*SelectState, ops []Expr, blocking bool) Expr {
	prog := b.Prog
	telem := prog.rtType("ChanOp")
	size := SizeOf(prog, telem, int64(len(ops)))
	opPtr := Expr{b.Alloca(size).impl, prog.Pointer(telem)}
	for i, op := range ops {
		b.Store(b.Advance(opPtr, prog.Val(i)), op)
	}
	n := llvm.ConstInt(prog.tyInt(), uint64(len(ops)), false)
	cases := b.unsafeSlice(opPtr, n, n)
	if len(ops) > abi.SelectInlineCases {
		// Include the existing send/receive slots and operation table when
		// deciding whether the additional order array fits on this stack.
		slots := make([]Type, len(states), len(states)+2)
		for i, s := range states {
			slots[i] = prog.Elem(s.Chan.Type)
		}
		table := prog.Type(types.NewArray(telem.RawType(), int64(len(ops))), GoDecl)
		order := prog.Type(types.NewArray(types.Typ[types.Int], 2*int64(len(ops))), GoDecl)
		if b.Func.reserveCallerStack(append(slots, table, order)...) {
			buf := b.Slice(b.AllocaT(order), Nil, Nil, Nil)
			return b.Call(b.Pkg.rtFunc("SelectWithBuffer"), cases, prog.BoolVal(blocking), buf)
		}
	}
	if blocking {
		return b.Call(b.Pkg.rtFunc("Select"), cases)
	}
	return b.Call(b.Pkg.rtFunc("TrySelect"), cases)
}

func (b Builder) chanOp(s *SelectState) Expr {
	prog := b.Prog
	var val Expr
	var size Expr
	if s.Send {
		val = b.toPtr(s.Value)
		size = prog.IntVal(prog.SizeOf(s.Value.Type), prog.Int32())
	} else {
		etyp := prog.Elem(s.Chan.Type)
		val = b.Alloc(etyp, false)
		size = prog.IntVal(prog.SizeOf(etyp), prog.Int32())
	}
	send := prog.BoolVal(s.Send)
	typ := b.Prog.rtType("ChanOp")
	return b.aggregateValue(typ, s.Chan.impl, val.impl, size.impl, send.impl)
}

// -----------------------------------------------------------------------------

// AppendFreshSliceToNil forwards a fresh, exclusively used slice (preserving
// its capacity, which may exceed length when allocated via MakeSliceRounded).
// The caller must give its backing array result lifetime.
// An empty append preserves nil, unlike make of a zero-length slice.
func (b Builder) AppendFreshSliceToNil(t Type, fresh Expr) Expr {
	length := b.SliceLen(fresh)
	capacity := b.SliceCap(fresh)
	data := b.SliceData(fresh)
	empty := llvm.CreateICmp(b.impl, llvm.IntEQ, length.impl, b.Prog.Zero(length.Type).impl)
	data.impl = llvm.CreateSelect(b.impl, empty, b.Prog.Nil(data.Type).impl, data.impl)
	capVal := llvm.CreateSelect(b.impl, empty, b.Prog.Zero(capacity.Type).impl, capacity.impl)
	ret := b.unsafeSlice(data, length.impl, capVal)
	ret.Type = t
	return ret
}

// A copy onto itself keeps the original storage, including any native padding.
func (b Builder) clearWasmCopiedHeaders(elem llvm.Type, dst, src, count llvm.Value) {
	distinct := llvm.CreateICmp(b.impl, llvm.IntNE, dst, src)
	count = llvm.CreateSelect(b.impl, distinct, count, llvm.ConstNull(count.Type()))
	b.clearWasmHeaderRange(elem, dst, count)
}

func (b Builder) copySlice(dst, src Expr) Expr {
	elem := b.Prog.Elem(dst.Type)
	size := b.Prog.Val(int(b.Prog.SizeOf(elem)))
	if src.kind == vkString {
		return b.InlineCall(b.Pkg.rtFunc("SliceCopy"), dst, b.StringData(src), b.StringLen(src), size)
	}
	data := b.SliceData(src)
	copied := b.InlineCall(b.Pkg.rtFunc("SliceCopy"), dst, data, b.SliceLen(src), size)
	if b.Prog.hasWasmABIPadding(elem.ll) {
		b.clearWasmCopiedHeaders(elem.ll, b.SliceData(dst).impl, data.impl, copied.impl)
	}
	return copied
}

// AppendSlice appends src to dst. When dst is not statically zero-capacity, it
// lowers the spare-capacity path inline with llvm.memmove and calls onGrow
// (when non-nil) immediately before falling back to runtime.SliceAppend on
// growth or overflow.
func (b Builder) AppendSlice(dst, src Expr, onGrow func(Builder)) Expr {
	switch src.kind {
	case vkSlice:
		return b.appendSlice(dst, b.SliceData(src), b.SliceLen(src), b.Prog.SizeOf(b.Prog.Elem(src.Type)), onGrow)
	case vkString:
		return b.appendSlice(dst, b.StringData(src), b.StringLen(src), b.Prog.SizeOf(b.Prog.Byte()), onGrow)
	default:
		return b.appendSlice(dst, src, b.Prog.Val(1), b.Prog.SizeOf(src.Type), onGrow)
	}
}

func hasZeroConstantCap(src Expr) bool {
	if src.impl.IsNull() {
		return true
	}
	if !src.impl.IsAConstantStruct().IsNil() && src.impl.OperandsCount() == 3 {
		capVal := src.impl.Operand(2)
		return !capVal.IsAConstantInt().IsNil() && capVal.ZExtValue() == 0
	}
	return false
}

func (b Builder) appendSliceCall(src, data, count Expr, size uint64, onGrow func(Builder)) Expr {
	if onGrow != nil {
		onGrow(b)
	}
	elem := b.Prog.Elem(src.Type)
	args := []Expr{src, data, count, b.Prog.Val(int(size))}
	fn := "SliceAppend"
	if alignment := b.Prog.AlignOf(elem); alignment > uint64(b.Prog.GoWordSize()) {
		fn += "Aligned"
		args = append(args, b.Prog.IntVal(alignment, b.Prog.Int()))
	}
	args = append(args, b.Prog.BoolVal(b.Prog.abi.HasPointers(elem.raw.Type)))
	result := b.InlineCall(b.Pkg.rtFunc(RuntimeSymbol(fn, "SliceAppend", "SliceAppendAligned")), args...)
	result.Type = src.Type
	return result
}

// appendSlice emits a general spare-capacity fast path using llvm.memmove and
// falls back to runtime.SliceAppend[Aligned] on growth or overflow.
func (b Builder) appendSlice(src, data, count Expr, size uint64, onGrow func(Builder)) Expr {
	prog := b.Prog
	elem := prog.Elem(src.Type)
	var result Expr
	if !count.impl.IsAConstantInt().IsNil() && count.impl.ZExtValue() == 0 {
		result = src
	} else if hasZeroConstantCap(src) {
		result = b.appendSliceCall(src, data, count, size, onGrow)
	} else {
		length, capacity := b.SliceLen(src), b.SliceCap(src)
		room := b.BinOp(token.SUB, capacity, length)
		// Unsigned comparison proves both count >= 0 and length+count <= capacity
		// without signed overflow (valid slices satisfy 0 <= length <= capacity).
		fits := llvm.CreateICmp(b.impl, llvm.IntULE, count.impl, room.impl)
		fits = b.impl.CreateIntrinsic(prog.Bool().ll, llvm.LookupIntrinsicID("llvm.expect"), []llvm.Value{
			fits, prog.BoolVal(true).impl,
		}, "")
		cur := b.impl.GetInsertBlock()
		blocks := b.Func.MakeBlocks(3)
		blocks[0].first.MoveAfter(cur)
		blocks[1].first.MoveAfter(blocks[0].first)
		blocks[2].first.MoveAfter(blocks[1].first)
		b.If(Expr{fits, prog.Bool()}, blocks[0], blocks[1])

		b.SetBlockEx(blocks[2], AtEnd, false)
		phi := b.Phi(src.Type)
		phi.AddIncoming(b, blocks[:2], func(i int, block BasicBlock) Expr {
			b.SetBlockEx(block, AtEnd, false)
			if i == 1 {
				grown := b.appendSliceCall(src, data, count, size, onGrow)
				b.Jump(blocks[2])
				return grown
			}
			if size > 0 {
				base := b.SliceData(src)
				byteCount := count
				if size != 1 {
					byteCount = b.BinOp(token.MUL, count, prog.IntVal(size, prog.Int()))
				}
				b.memmove(b.Advance(base, length), data, b.physicalPointerIndex(byteCount), prog.BoolVal(false))
			}
			next := b.BinOp(token.ADD, length, count)
			out := Expr{b.impl.CreateInsertValue(src.impl, next.impl, 1, ""), src.Type}
			b.Jump(blocks[2])
			return out
		})
		b.SetBlockEx(blocks[2], AtEnd, false)
		b.blk.last = blocks[2].last
		result = phi.Expr
	}
	if prog.hasWasmABIPadding(elem.ll) {
		// Growth copies the old prefix too. With spare capacity only the
		// appended elements were written, and the prefix may still alias C.
		length, out := b.SliceLen(result).impl, b.SliceData(result).impl
		relocated := llvm.CreateICmp(b.impl, llvm.IntNE, out, b.SliceData(src).impl)
		start := llvm.CreateSelect(b.impl, relocated, llvm.ConstNull(length.Type()), b.SliceLen(src).impl)
		index := llvm.CreateTrunc(b.impl, start, prog.tyInt32())
		addr := llvm.CreateInBoundsGEP(b.impl, elem.ll, out, []llvm.Value{index})
		written := b.impl.CreateSub(length, start, "")
		b.clearWasmCopiedHeaders(elem.ll, addr, data.impl, written)
	}
	return result
}
