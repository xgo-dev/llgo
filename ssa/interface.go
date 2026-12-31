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
	"go/token"
	"go/types"
	"math"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/meta"
	rtabi "github.com/xgo-dev/llgo/runtime/abi"
	"github.com/xgo-dev/llgo/ssa/abi"
	"github.com/xgo-dev/llvm"
)

// -----------------------------------------------------------------------------

// InterfaceIndirect reports whether an interface data word points at a copy
// of t. Frontend lifetime analysis must use the same representation as lowering,
// including LLGo's two-word Go closures and one-word native callbacks.
func (p Program) InterfaceIndirect(t Type) bool {
	if !directIfaceType(t.raw.Type) {
		return true
	}
	kind, _, _ := abi.DataKindOf(t.raw.Type, 0, p.is32Bits)
	return kind == abi.Indirect
}

// unsafeEface(t *abi.Type, data unsafe.Pointer) Eface
func (b Builder) unsafeEface(t, data llvm.Value) llvm.Value {
	return b.aggregateValue(b.Prog.rtType("Eface"), t, data).impl
}

// unsafeIface(itab *runtime.Itab, data unsafe.Pointer) Eface
func (b Builder) unsafeIface(itab, data llvm.Value) llvm.Value {
	return b.aggregateValue(b.Prog.rtType("Iface"), itab, data).impl
}

// func NewItab(tintf *InterfaceType, typ *Type) *runtime.Itab
func (b Builder) newItab(tintf, typ Expr) Expr {
	return b.Call(b.Pkg.rtFunc("NewItab"), tintf, typ)
}

type staticItabKey struct {
	intf     *types.Interface
	concrete types.Type
}

func (b Builder) staticItab(rawIntf *types.Interface, concrete types.Type, tintf, typ Expr) (Expr, bool) {
	prog := b.Prog
	if rawIntf.NumMethods() == 0 || concrete == nil {
		return Expr{}, false
	}
	// Deadcode-drop treats Fun[] as live uses. Skip the static vtable and let
	// T2I call NewItab, matching LTO method-drop.
	if !prog.useRuntimeStaticItab() && !prog.enableLTOPluginMarker {
		return Expr{}, false
	}
	rawIntf = rawIntf.Complete()
	key := staticItabKey{rawIntf, concrete}
	if itab, ok := b.Pkg.staticItabByType[key]; ok {
		return itab, true
	}
	intfName, _ := prog.abi.TypeName(rawIntf)
	typeName, _ := prog.abi.TypeName(concrete)
	sum := sha256.Sum256([]byte(intfName + "\x00" + typeName))
	name := "_llgo_itab$" + base64.RawURLEncoding.EncodeToString(sum[:])
	itabTy := prog.Pointer(prog.rtType("Itab"))
	if global := b.Pkg.VarOf(name); global != nil {
		itab := Expr{global.impl, itabTy}
		b.Pkg.cacheStaticItab(key, itab)
		return itab, true
	}
	if !types.AssignableTo(concrete, rawIntf) {
		return Expr{}, false
	}
	mset := types.NewMethodSet(concrete)
	methods := make([]*types.Selection, rawIntf.NumMethods())
	for i := range methods {
		im := rawIntf.Method(i)
		method := mset.Lookup(im.Pkg(), im.Name())
		if method == nil || prog.isNoInterfaceMethod(method.Obj().(*types.Func)) {
			return Expr{}, false
		}
		methods[i] = method
	}

	ptr := prog.VoidPtr()
	funArray := prog.rawType(types.NewArray(ptr.RawType(), int64(len(methods))))
	staticType := prog.rawType(types.NewStruct([]*types.Var{
		types.NewVar(token.NoPos, nil, "inter", ptr.RawType()),
		types.NewVar(token.NoPos, nil, "typ", ptr.RawType()),
		types.NewVar(token.NoPos, nil, "hash", types.Typ[types.Uint32]),
		types.NewVar(token.NoPos, nil, "fun", funArray.RawType()),
	}, nil))
	funcs := make([]llvm.Value, len(methods))
	for i, method := range methods {
		ifn, tfn := b.abiMethodFuncs(concrete, method)
		if ifn.IsNil() {
			return Expr{}, false
		}
		funcs[i] = b.itabFunEntry(concrete, method, ifn, tfn)
	}
	// abiType returns a pointer derived from the descriptor global, so the
	// descriptor's nested layout is not available here. Use the same stable
	// type-name hash that runtime.NewItab uses when it initializes Type.Hash.
	hashBytes := sha256.Sum256([]byte(typeName))
	hash := uint32(hashBytes[0]) | uint32(hashBytes[1])<<8 |
		uint32(hashBytes[2])<<16 | uint32(hashBytes[3])<<24
	global := b.Pkg.NewVarEx(name, prog.Pointer(staticType))
	global.impl.SetInitializer(prog.constStructValue(staticType, []llvm.Value{
		tintf.impl,
		typ.impl,
		prog.IntVal(uint64(hash), prog.Uint32()).impl,
		llvm.ConstArray(prog.storageType(ptr), func() []llvm.Value {
			stored := make([]llvm.Value, len(funcs))
			for i, fn := range funcs {
				stored[i] = prog.toStorageConstant(ptr, fn)
			}
			return stored
		}()),
	}))
	global.impl.SetGlobalConstant(true)
	b.Pkg.setODRLinkage(global.impl, llvm.WeakODRLinkage)
	// The T2I site is the only reference so --gc-sections/-dead_strip can
	// drop itabs that belong to dead functions.

	if prog.enableLTOPluginMarker {
		slotKind := prog.ctx.MDKindID("llgo.static.itab.slot")
		funOffset := uint64(prog.td.ElementOffset(staticType.ll, 3))
		stride := uint64(prog.td.TypeAllocSize(prog.storageType(ptr)))
		interfaceTypeID := prog.interfaceCapabilityKey(rawIntf)
		for i := range methods {
			offset := funOffset + uint64(i)*stride
			typeID := interfaceMethodCapabilityKeyFromID(interfaceTypeID, i)
			node := prog.ctx.MDNode([]llvm.Metadata{
				llvm.ConstInt(prog.Int64().ll, offset, false).ConstantAsMetadata(),
				prog.ctx.MDString(typeID),
			})
			global.impl.AddMetadata(slotKind, node)
		}
		// Keep the template until the LTO plugin consumes it. Runtime T2I
		// still uses NewItab so GlobalDCE can drop unused itab methods.
		b.Pkg.markLLVMUsed(global.impl)
	}
	itab := Expr{global.impl, itabTy}
	b.Pkg.cacheStaticItab(key, itab)
	return itab, true
}

func (p Package) cacheStaticItab(key staticItabKey, itab Expr) {
	if p.staticItabByType == nil {
		p.staticItabByType = make(map[staticItabKey]Expr)
	}
	p.staticItabByType[key] = itab
}

// itabFunEntry returns the itab fun-slot entry for (concrete, method) under
// the data-word calling convention: the entry receives the raw interface data
// word as its first argument instead of a pointer to an addressable copy. It
// mirrors runtime.NewItab's DirectIfaceData(typ) ? Tfn : Ifn selection (the
// final branch below) so static and dynamic itabs expose one ABI to callers
// and to reflection. The two pointer-receiver guards above are ssa-only: the
// dynamic side folds them into DirectIfaceData's non-pointer rule.
func (b Builder) itabFunEntry(concrete types.Type, m *types.Selection, ifn, tfn llvm.Value) llvm.Value {
	if _, ok := types.Unalias(m.Recv().Underlying()).(*types.Pointer); ok {
		// Selected from a pointer method set: the entry is the deref wrapper,
		// whose nil check stays live because the data word may box a nil
		// pointer.
		return ifn
	}
	if directIfaceType(concrete) && b.Prog.abi.Kind(concrete) != rtabi.Pointer {
		// Direct non-pointer named types (e.g. [1]*T, struct{*T}, named chan
		// or unsafe.Pointer): the data word is a pointer-class value that
		// fills the method's single receiver slot, so the method itself is the
		// entry. Such leaves are never floats, so no hard-float register
		// class can mismatch between call site and entry.
		return tfn
	}
	if HasNameValist(m.Type().(*types.Signature)) {
		// A C-variadic method's valist slot is not a forwardable value: the
		// boxed-receiver $dfn cannot re-emit it (newFunc drops it from the
		// logical parameter list). Keep the pointer-receiver entry, whose
		// shape the boxed data word satisfies; whether that forwarding is
		// supported at all is the cvariadic wrapper validation's verdict.
		return ifn
	}
	target := b.Prog.Target().LLVMTarget
	if (target == "xtensa" || strings.HasPrefix(target, "riscv32")) && b.Prog.SizeOf(b.Prog.Type(concrete, GoDecl)) == 0 {
		// On Xtensa and RV32 a zero-sized receiver is passed as a plain
		// register pointer (see TypeInfoEsp32/TypeInfoRiscv32), so the
		// method's own ABI already matches the interface data-word entry.
		// Skip the $dfn adapter.
		return tfn
	}
	// Boxed concrete values: MakeInterface always allocates the box, so a
	// dedicated entry may load through the data word without a nil check and
	// keep its hot path a tail call.
	return b.itabDataFunc(concrete, m, tfn)
}

// itabDataFunc synthesizes the boxed-receiver itab entry. It takes the raw
// data word (the box pointer), loads the concrete value and forwards to the
// method. Unlike the shared (*T) wrapper it performs no nil check — the box
// exists for every boxed interface value — so its hot path stays a tail call.
func (b Builder) itabDataFunc(concrete types.Type, m *types.Selection, tfn llvm.Value) llvm.Value {
	mSig := m.Type().(*types.Signature)
	pkg, _ := b.abiUncommonPkg(concrete)
	anonymous := pkg == nil
	if anonymous {
		pkg = types.NewPackage(b.Pkg.Path(), "")
	}
	obj := m.Obj().(*types.Func)
	fullBase := FuncName(pkg, MethodSymbolName(pkg, obj, obj.Name()), mSig.Recv(), false)
	if b.Pkg.fnlink != nil {
		fullBase = b.Pkg.fnlink(fullBase)
	}
	fullName := fullBase + "$dfn"
	if fn := b.Pkg.FuncOf(fullName); fn != nil {
		return fn.impl
	}
	// The entry signature carries the data word as its first parameter; the
	// call site (vkIfaceMethod) builds exactly this shape.
	n := mSig.Params().Len()
	params := make([]*types.Var, n+1)
	params[0] = types.NewVar(token.NoPos, nil, "$data", types.Typ[types.UnsafePointer])
	for i := 0; i < n; i++ {
		params[i+1] = mSig.Params().At(i)
	}
	entrySig := types.NewSignatureType(nil, nil, nil, types.NewTuple(params...), mSig.Results(), mSig.Variadic())
	fn := b.Pkg.NewFunc(fullName, entrySig, GoDecl)
	// Internal linkage: llgo compiles the whole program into one module, so
	// same-named adapters in different packages cannot collide and LLVM is
	// free to emit a direct tail jump instead of an auipc/jr pair.
	fn.impl.SetLinkage(llvm.InternalLinkage)
	body := fn.MakeBody(1)
	var args []Expr
	recvT := b.Prog.Type(mSig.Recv().Type(), GoDecl)
	if b.Prog.SizeOf(recvT) != 0 {
		dataPtr := Expr{body.Param(0).impl, b.Prog.Pointer(recvT)}
		args = append(args, body.Load(dataPtr))
	} else {
		// Zero-sized values occupy a (register-free) parameter slot in the
		// method's declaration type; keep the arity without a load.
		args = append(args, b.Prog.Zero(recvT))
	}
	for i := 0; i < n; i++ {
		args = append(args, body.Param(i+1))
	}
	target := Expr{tfn, b.Prog.FuncDecl(mSig, GoDecl)}
	ret := body.Call(target, args...)
	switch rn := mSig.Results().Len(); rn {
	case 0:
		body.Return()
	case 1:
		body.Return(ret)
	default:
		results := make([]Expr, rn)
		for i := range results {
			results[i] = body.Extract(ret, i)
		}
		body.Return(results...)
	}
	return fn.impl
}

// staticIfaceBox puts a compile-time constant in a read-only global and
// returns its address, matching cmd/compile's static temps / staticuint64s
// for non-direct interface data. Integers and bools stay IfaceIndir (data is
// a pointer to the copy), so reflect and equality keep Go's layout.
func (b Builder) staticIfaceBox(typ Type, x Expr) (llvm.Value, bool) {
	if x.impl.IsNil() || x.impl.IsAConstant().IsNil() || !isSafeStaticIfaceConstant(x.impl, nil) || !b.Pkg.hasStaticIfaceIdentity(x.impl) {
		return llvm.Value{}, false
	}
	if box, ok := b.Pkg.ifaceBoxByValue[x.impl]; ok {
		return box, true
	}
	prog := b.Prog
	// Zero-sized values alias the shared module sentinel. Mutating that
	// global's const/linkage would affect every zero-sized alloc in the package.
	if prog.td.TypeAllocSize(prog.storageType(typ)) == 0 {
		return llvm.Value{}, false
	}
	typeName, _ := prog.abi.TypeName(typ.raw.Type)
	// Hash the constant's bits, not LLVM's printed form. Value.String() uses
	// module-local names like @0, so same-length strings in different
	// packages collided under Windows COMDAT any and mixed panic payloads.
	sum := sha256.Sum256([]byte(typeName + "\x00" + b.Pkg.constantFingerprint(x.impl)))
	name := "_llgo_ifacebox$" + base64.RawURLEncoding.EncodeToString(sum[:])
	if g := b.Pkg.VarOf(name); g != nil {
		b.Pkg.cacheIfaceBox(x.impl, g.impl)
		return g.impl, true
	}
	g := b.Pkg.NewVarEx(name, prog.Pointer(typ))
	if g.isZeroSizedAlias || g.impl.IsNil() {
		return llvm.Value{}, false
	}
	g.Init(x)
	g.impl.SetGlobalConstant(true)
	g.impl.SetUnnamedAddr(true)
	b.Pkg.setODRLinkage(g.impl, llvm.WeakODRLinkage)
	b.Pkg.cacheIfaceBox(x.impl, g.impl)
	return g.impl, true
}

func (p Package) cacheIfaceBox(val, box llvm.Value) {
	if p.ifaceBoxByValue == nil {
		p.ifaceBoxByValue = make(map[llvm.Value]llvm.Value)
	}
	p.ifaceBoxByValue[val] = box
}

func isSafeStaticIfaceConstant(v llvm.Value, seen map[llvm.Value]bool) bool {
	if v.IsNil() || v.IsAConstant().IsNil() {
		return false
	}
	if seen == nil {
		seen = make(map[llvm.Value]bool)
	}
	if seen[v] {
		return false
	}
	seen[v] = true
	defer delete(seen, v)
	if !v.IsAConstantFP().IsNil() {
		value, _ := v.DoubleValue()
		return !math.IsNaN(value)
	}
	if !v.IsAGlobalVariable().IsNil() {
		init := v.Initializer()
		return init.IsNil() || isSafeStaticIfaceConstant(init, seen)
	}
	if v.OperandsCount() == 0 {
		return !v.IsAConstantInt().IsNil() || !v.IsAConstantPointerNull().IsNil() ||
			!v.IsAConstantAggregateZero().IsNil() || !v.IsAFunction().IsNil() || v.IsConstantString()
	}
	for i := 0; i < v.OperandsCount(); i++ {
		if !isSafeStaticIfaceConstant(v.Operand(i), seen) {
			return false
		}
	}
	return true
}

// hasStaticIfaceIdentity excludes values whose identity the fingerprint cannot
// represent. The safety check must run first to reject cyclic constant graphs.
func (p Package) hasStaticIfaceIdentity(v llvm.Value) bool {
	if !v.IsAConstantExpr().IsNil() {
		// Operands alone omit opcodes and semantic types such as GEP's
		// source element type. Use runtime boxing for these expressions.
		return false
	}
	if !v.IsAGlobalVariable().IsNil() || !v.IsAFunction().IsNil() {
		return p.isStaticStringBacking(v) ||
			(v.Name() != "" && v.Linkage() != llvm.PrivateLinkage &&
				v.Linkage() != llvm.InternalLinkage && v.Linkage() != llvm.LinkOnceAnyLinkage)
	}
	for i := 0; i < v.OperandsCount(); i++ {
		if !p.hasStaticIfaceIdentity(v.Operand(i)) {
			return false
		}
	}
	return true
}

func constantStringFingerprint(s string) string {
	return "b:" + strconv.Itoa(len(s)) + ":" + s
}

func constantAggregateZeroFingerprint(v llvm.Value) string {
	if ty := v.Type(); ty.TypeKind() == llvm.ArrayTypeKind {
		return "z:" + strconv.FormatUint(uint64(ty.ArrayLength()), 10)
	}
	return "z"
}

func (p Package) isStaticStringBacking(v llvm.Value) bool {
	_, ok := p.staticStringBacking[v]
	return ok
}

func (p Package) constantFingerprint(v llvm.Value) string {
	if v.IsNil() {
		return "-"
	}
	if !v.IsAConstantInt().IsNil() {
		return "i" + strconv.FormatUint(v.ZExtValue(), 16)
	}
	if !v.IsAConstantFP().IsNil() {
		value, _ := v.DoubleValue()
		switch v.Type().TypeKind() {
		case llvm.FloatTypeKind:
			return "f32:" + strconv.FormatUint(uint64(math.Float32bits(float32(value))), 16)
		case llvm.DoubleTypeKind:
			return "f64:" + strconv.FormatUint(math.Float64bits(value), 16)
		}
	}
	if !v.IsAConstantPointerNull().IsNil() {
		return "n"
	}
	if !v.IsAConstantAggregateZero().IsNil() {
		return constantAggregateZeroFingerprint(v)
	}
	if !v.IsAFunction().IsNil() {
		return "f:" + v.Name()
	}
	if !v.IsAGlobalVariable().IsNil() {
		if init := v.Initializer(); p.isStaticStringBacking(v) && !init.IsNil() && init.IsConstantString() {
			if !init.IsAConstantAggregateZero().IsNil() {
				return constantAggregateZeroFingerprint(init)
			}
			return constantStringFingerprint(init.ConstGetAsString())
		}
		// A global pointer retains the identity of its storage even when its
		// initializer matches another global. Keep its symbol in the box key.
		return "g:" + v.Name()
	}
	n := v.OperandsCount()
	if n == 0 {
		if v.IsConstantString() {
			return constantStringFingerprint(v.ConstGetAsString())
		}
		return "?"
	}
	parts := make([]string, n)
	for i := 0; i < n; i++ {
		parts[i] = p.constantFingerprint(v.Operand(i))
	}
	return "(" + strings.Join(parts, ",") + ")"
}

func (b Builder) unsafeInterface(rawIntf *types.Interface, concrete types.Type, t Expr, data llvm.Value) llvm.Value {
	if rawIntf.Empty() {
		return b.unsafeEface(t.impl, data)
	}
	tintf := b.abiType(rawIntf)
	itab, ok := b.staticItab(rawIntf, concrete, tintf, t)
	if ok && b.Prog.useRuntimeStaticItab() {
		return b.unsafeIface(itab.impl, data)
	}
	dyn := b.newItab(tintf, t)
	return b.unsafeIface(dyn.impl, data)
}

func iMethodOf(rawIntf *types.Interface, method *types.Func) int {
	id := types.Id(method.Pkg(), method.Name())
	n := rawIntf.NumMethods()
	for i := 0; i < n; i++ {
		m := rawIntf.Method(i)
		if types.Id(m.Pkg(), m.Name()) == id {
			return i
		}
	}
	return -1
}

// Imethod returns closure of an interface method.
func (b Builder) Imethod(intf Expr, method *types.Func) Expr {
	return b.imethod(intf, method, false, false)
}

// ImethodWithRecoverToken returns an interface method invocation whose code
// pointer may also be used as recover-frame bookkeeping data.
func (b Builder) ImethodWithRecoverToken(intf Expr, method *types.Func) Expr {
	return b.imethod(intf, method, true, false)
}

// ImethodBorrowed mirrors the historical borrowed-receiver-word entry point.
// itab fun entries now take the raw data word, so no caller-owned receiver
// storage exists; the signature is kept for call-site compatibility.
func (b Builder) ImethodBorrowed(intf Expr, method *types.Func, recoverToken bool) Expr {
	return b.imethod(intf, method, recoverToken, false)
}

func (b Builder) imethod(intf Expr, method *types.Func, recoverToken, borrowed bool) Expr {
	prog := b.Prog
	intfType := types.Unalias(intf.raw.Type)
	patchedIntfType := prog.patch(intfType)
	rawIntf := patchedIntfType.Underlying().(*types.Interface)
	sig := method.Type().(*types.Signature)
	if sig.Recv() == nil && sig.Params().Len() > 0 {
		pt := types.Unalias(sig.Params().At(0).Type())
		if types.Identical(pt, rawIntf) {
			n := sig.Params().Len()
			vars := make([]*types.Var, n-1)
			for i := 1; i < n; i++ {
				vars[i-1] = sig.Params().At(i)
			}
			sig = types.NewSignatureType(nil, nil, nil, types.NewTuple(vars...), sig.Results(), sig.Variadic())
		}
	}
	tclosure := prog.Type(sig, GoDecl)
	i := iMethodOf(rawIntf, method)
	b.recordUseIfaceMethod(rawIntf, i)
	impl := intf.impl
	itab := Expr{b.faceItab(impl), prog.VoidPtrPtr()}
	// itab fun entries take the raw data word as their receiver argument, so no
	// runtime kind dispatch is needed here. Nil interfaces must still panic:
	// some targets map low addresses to readable memory, so the fun load below
	// cannot rely on a fault.
	b.AssertNilDeref(itab)
	data := b.faceData(impl)
	pfn := b.Advance(itab, prog.IntVal(uint64(i+3), prog.Int()))
	var fn Expr
	if prog.enableGoGlobalDCE && !recoverToken {
		fnType := prog.Elem(pfn.Type)
		fn = Expr{
			prog.interfaceMethodCheckedLoad(b.impl, pfn.impl, rawIntf, i),
			fnType,
		}
	} else {
		fn = b.Load(pfn)
		if prog.enableGoGlobalDCE {
			// A type.checked.load result is a virtual-call capability, not a
			// general-purpose pointer. Recover bookkeeping needs the same code
			// address as ordinary data, so retain the capability check while
			// carrying the raw itab load into the transient invocation pair.
			prog.interfaceMethodCheckedLoad(b.impl, pfn.impl, rawIntf, i)
		}
	}
	// This is a transient interface invocation pair, not a first-class
	// funcval. The method receiver remains an ordinary ABI parameter.
	tmethod := &aType{tclosure.ll, tclosure.raw, vkIfaceMethod}
	ret := b.aggregateValue(tmethod, fn.impl, data)
	return ret
}

// -----------------------------------------------------------------------------

// MakeInterface constructs an instance of an interface type from a
// value of a concrete type.
//
// Use Program.MethodSets.MethodSet(X.Type()) to find the method-set
// of X, and Program.MethodValue(m) to find the implementation of a method.
//
// To construct the zero value of an interface type T, use:
//
//	NewConst(constant.MakeNil(), T, pos)
//
// Example printed form:
//
//	t1 = make interface{} <- int (42:int)
//	t2 = make Stringer <- t0
func (b Builder) MakeInterface(tinter Type, x Expr) (ret Expr) {
	return b.MakeInterfaceEx(tinter, x, true)
}

// MakeInterfaceEx constructs an interface with a heap or stack box. A stack
// box requires the caller to prove that its address cannot outlive this call.
func (b Builder) MakeInterfaceEx(tinter Type, x Expr, heap bool) Expr {
	return b.makeInterface(tinter, x, true, heap)
}

// MakeInterfaceDataOnly boxes an argument for a statically checked runtime
// call. Its type word is unobservable and remains nil; the ordinary interface
// data word and GC-root layout retain the argument across allocating calls.
func (b Builder) MakeInterfaceDataOnly(tinter Type, x Expr) Expr {
	return b.MakeInterfaceDataOnlyEx(tinter, x, true)
}

// MakeInterfaceDataOnlyEx omits unobservable type metadata and uses the heap
// decision supplied by escape analysis. Stack boxes obey the same ownership,
// target GC policy and per-function budget as ordinary interface boxes.
func (b Builder) MakeInterfaceDataOnlyEx(tinter Type, x Expr, heap bool) Expr {
	if tinter.raw.Type.Underlying().(*types.Interface).NumMethods() != 0 {
		panic("data-only interface must be empty")
	}
	return b.makeInterface(tinter, x, false, heap)
}

func (b Builder) makeInterface(tinter Type, x Expr, observable, heap bool) (ret Expr) {
	rawIntf := tinter.raw.Type.Underlying().(*types.Interface)
	dbgInstrf("MakeInterface %v, %v\n", rawIntf, x.impl)
	if x.kind == vkFuncDecl {
		typ := b.Prog.Type(x.raw.Type, GoDecl)
		x = checkExpr(x, typ.raw.Type, b)
	}
	prog := b.Prog
	typ := x.Type
	tabi := prog.Nil(prog.AbiTypePtr())
	if observable {
		b.recordUseIface(typ)
		tabi = b.abiType(typ.raw.Type)
	}
	if !directIfaceType(typ.raw.Type) {
		if box, ok := b.staticIfaceBox(typ, x); ok {
			return Expr{b.unsafeInterface(rawIntf, typ.raw.Type, tabi, box), tinter}
		}
		vptr := b.allocInterfaceBox(typ, heap)
		b.Store(vptr, x)
		return Expr{b.unsafeInterface(rawIntf, typ.raw.Type, tabi, vptr.impl), tinter}
	}
	kind, _, lvl := abi.DataKindOf(typ.raw.Type, 0, prog.is32Bits)
	switch kind {
	case abi.Indirect:
		if box, ok := b.staticIfaceBox(typ, x); ok {
			return Expr{b.unsafeInterface(rawIntf, typ.raw.Type, tabi, box), tinter}
		}
		vptr := b.allocInterfaceBox(typ, heap)
		b.Store(vptr, x)
		return Expr{b.unsafeInterface(rawIntf, typ.raw.Type, tabi, vptr.impl), tinter}
	}
	value := x
	if lvl > 0 {
		for range lvl {
			switch value.raw.Type.Underlying().(type) {
			case *types.Struct:
				value = b.getField(value, 0)
			case *types.Array:
				telem := prog.Index(value.Type)
				impl := llvm.CreateExtractValue(b.impl, value.impl, 0)
				value = Expr{b.fromStorageValue(telem, impl), telem}
			default:
				panic("direct interface wrapper is not a singleton aggregate")
			}
		}
	}
	ximpl := value.impl
	var u llvm.Value
	switch kind {
	case abi.Pointer:
		return Expr{b.unsafeInterface(rawIntf, typ.raw.Type, tabi, ximpl), tinter}
	case abi.Integer:
		tu := prog.Uintptr()
		u = llvm.CreateIntCast(b.impl, ximpl, tu.ll)
	case abi.BitCast:
		tu := prog.Uintptr()
		if b.Prog.td.TypeAllocSize(typ.ll) < b.Prog.td.TypeAllocSize(tu.ll) {
			u = llvm.CreateBitCast(b.impl, ximpl, prog.Uint32().ll)
		} else {
			u = llvm.CreateBitCast(b.impl, ximpl, tu.ll)
		}
	default:
		panic("todo")
	}
	data := llvm.CreateIntToPtr(b.impl, u, prog.tyVoidPtr())
	return Expr{b.unsafeInterface(rawIntf, typ.raw.Type, tabi, data), tinter}
}

func (b Builder) allocInterfaceBox(typ Type, heap bool) Expr {
	if heap {
		return b.AllocU(typ)
	}
	return b.Alloc(typ, false)
}

func (b Builder) MakeInterfaceFromPtr(tinter Type, ptr Expr) (ret Expr) {
	rawIntf := tinter.raw.Type.Underlying().(*types.Interface)
	prog := b.Prog
	b.AssertNilDeref(ptr)

	typ := prog.Elem(ptr.Type)
	tabi := b.abiType(typ.raw.Type)
	if kind, _, _ := abi.DataKindOf(typ.raw.Type, 0, prog.is32Bits); kind != abi.Indirect {
		return b.MakeInterface(tinter, b.Load(ptr))
	}

	b.recordUseIface(typ)
	vptr := b.AllocU(typ)
	dst := b.Convert(prog.VoidPtr(), vptr)
	src := b.Convert(prog.VoidPtr(), ptr)
	b.Call(b.Pkg.rtFunc("Typedmemmove"), tabi, dst, src)
	return Expr{b.unsafeInterface(rawIntf, typ.raw.Type, tabi, vptr.impl), tinter}
}

func (b Builder) recordUseIface(typ Type) {
	if mb := b.Pkg.metaBuilder; mb != nil {
		if _, ok := types.Unalias(typ.raw.Type).Underlying().(*types.Interface); !ok {
			typeName, _ := b.Prog.abi.TypeName(typ.raw.Type)
			mb.AddIfaceUse(mb.Sym(b.Func.Name()), mb.Sym(typeName))
		}
	}
}

func (b Builder) recordUseIfaceMethod(rawIntf *types.Interface, methodIndex int) {
	if mb := b.Pkg.metaBuilder; mb != nil {
		intfSymName, _ := b.Prog.abi.TypeName(rawIntf)
		intfSym := mb.Sym(intfSymName)
		b.recordInterfaceInfo(rawIntf, intfSymName)
		mb.AddIfaceMethodUse(mb.Sym(b.Func.Name()), intfSym, uint32(methodIndex))
	}
}

func (b Builder) recordInterfaceInfo(t *types.Interface, typeName string) {
	mb := b.Pkg.metaBuilder
	if mb == nil {
		return
	}
	prog := b.Prog
	intfSym := mb.Sym(typeName)
	for i := 0; i < t.NumMethods(); i++ {
		f := t.Method(i)
		ftypName, _ := prog.abi.TypeName(funcType(prog, f.Type()))
		mb.AddIfaceMethod(intfSym, abiMethodName(f), mb.Sym(ftypName))
	}
}

func (b Builder) valFromData(typ Type, data llvm.Value) Expr {
	prog := b.Prog
	if !directIfaceType(typ.raw.Type) {
		stored := llvm.CreateLoad(b.impl, prog.storageType(typ), data)
		return Expr{b.fromStorageValue(typ, stored), typ}
	}
	kind, real, lvl := abi.DataKindOf(typ.raw.Type, 0, prog.is32Bits)
	switch kind {
	case abi.Indirect:
		stored := llvm.CreateLoad(b.impl, prog.storageType(typ), data)
		return Expr{b.fromStorageValue(typ, stored), typ}
	}
	t := typ
	if lvl > 0 {
		t = prog.rawType(real)
	}
	switch kind {
	case abi.Pointer:
		return b.buildVal(typ, data, lvl)
	case abi.Integer:
		x := castUintptr(b, data, prog.VoidPtr(), prog.Uintptr())
		return b.buildVal(typ, castInt(b, x, prog.Uintptr(), t), lvl)
	case abi.BitCast:
		x := castUintptr(b, data, prog.VoidPtr(), prog.Uintptr())
		if int(prog.SizeOf(t)) != prog.GoWordSize() {
			x = castInt(b, x, prog.Uintptr(), prog.Int32())
		}
		return b.buildVal(typ, llvm.CreateBitCast(b.impl, x, t.ll), lvl)
	}
	panic("todo")
}

func (b Builder) buildVal(typ Type, val llvm.Value, lvl int) Expr {
	if lvl == 0 {
		return Expr{val, typ}
	}
	switch t := typ.raw.Type.Underlying().(type) {
	case *types.Struct:
		telem := b.Prog.rawType(t.Field(0).Type())
		elem := b.buildVal(telem, val, lvl-1)
		return b.aggregateValue(typ, elem.impl)
	case *types.Array:
		telem := b.Prog.rawType(t.Elem())
		elem := b.buildVal(telem, val, lvl-1)
		return b.aggregateValue(typ, elem.impl)
	}
	panic("todo")
}

// The TypeAssert instruction tests whether interface value X has type
// AssertedType.
//
// If !CommaOk, on success it returns v, the result of the conversion
// (defined below); on failure it panics.
//
// If CommaOk: on success it returns a pair (v, true) where v is the
// result of the conversion; on failure it returns (z, false) where z
// is AssertedType's zero value.  The components of the pair must be
// accessed using the Extract instruction.
//
// If Underlying: tests whether interface value X has the underlying
// type AssertedType.
//
// If AssertedType is a concrete type, TypeAssert checks whether the
// dynamic type in interface X is equal to it, and if so, the result
// of the conversion is a copy of the value in the interface.
//
// If AssertedType is an interface, TypeAssert checks whether the
// dynamic type of the interface is assignable to it, and if so, the
// result of the conversion is a copy of the interface value X.
// If AssertedType is a superinterface of X.Type(), the operation will
// fail iff the operand is nil.  (Contrast with ChangeInterface, which
// performs no nil-check.)
//
// Type() reflects the actual type of the result, possibly a
// 2-types.Tuple; AssertedType is the asserted type.
//
// Depending on the TypeAssert's purpose, Pos may return:
//   - the ast.CallExpr.Lparen of an explicit T(e) conversion;
//   - the ast.TypeAssertExpr.Lparen of an explicit e.(T) operation;
//   - the ast.CaseClause.Case of a case of a type-switch statement;
//   - the Ident(m).NamePos of an interface method value i.m
//     (for which TypeAssert may be used to effect the nil check).
//
// Example printed form:
//
//	t1 = typeassert t0.(int)
//	t3 = typeassert,ok t2.(T)
func (b Builder) TypeAssert(x Expr, assertedTyp Type, commaOk bool) Expr {
	dbgInstrf("TypeAssert %v, %v, %v\n", x.impl, assertedTyp.raw.Type, commaOk)
	tx := b.faceAbiType(x)
	tabi := b.abiType(assertedTyp.raw.Type)
	var eq Expr
	var val func() Expr
	if x.RawType() == assertedTyp.RawType() {
		eq = b.BinOp(token.NEQ, tx, b.Prog.Zero(b.Prog.AbiTypePtr()))
		val = func() Expr { return x }
	} else {
		if rawIntf, ok := assertedTyp.raw.Type.Underlying().(*types.Interface); ok {
			if rawIntf.Empty() {
				eq = b.BinOp(token.NEQ, tx, b.Prog.Zero(b.Prog.AbiTypePtr()))
			} else {
				eq = b.InlineCall(b.Pkg.rtFunc("Implements"), tabi, tx)
			}
			val = func() Expr { return Expr{b.unsafeInterface(rawIntf, nil, tx, b.faceData(x.impl)), assertedTyp} }
		} else if assertedTyp.kind == vkClosure {
			eq = b.InlineCall(b.Pkg.rtFunc("MatchesClosure"), tabi, tx)
			val = func() Expr { return b.valFromData(assertedTyp, b.faceData(x.impl)) }
		} else {
			eq = b.BinOp(token.EQL, tx, tabi)
			// Reflection can synthesize new composite types (including an empty
			// struct) without a static conversion to that exact interface type.
			basicType, basic := types.Unalias(assertedTyp.raw.Type).(*types.Basic)
			if basic && b.Prog.enableDeadcodeDrop && b.Prog.target.effectiveGOARCH() == "wasm" {
				live := b.InterfaceBasicTypeUsed(basicType)
				eq.impl = llvm.CreateAnd(b.impl, eq.impl, live.impl)
			}
			val = func() Expr { return b.valFromData(assertedTyp, b.faceData(x.impl)) }
		}
	}

	if commaOk {
		prog := b.Prog
		t := prog.Struct(assertedTyp, prog.Bool())
		blks := b.Func.MakeBlocks(3)
		b.If(eq, blks[0], blks[1])

		b.SetBlockEx(blks[2], AtEnd, false)
		phi := b.Phi(t)
		phi.AddIncoming(b, blks[:2], func(i int, blk BasicBlock) Expr {
			b.SetBlockEx(blk, AtEnd, false)
			if i == 0 {
				valTrue := b.aggregateValue(t, val().impl, prog.BoolVal(true).impl)
				b.Jump(blks[2])
				return valTrue
			}
			zero := prog.Zero(assertedTyp)
			valFalse := b.aggregateValue(t, zero.impl, prog.BoolVal(false).impl)
			b.Jump(blks[2])
			return valFalse
		})
		b.SetBlockEx(blks[2], AtEnd, false)
		b.blk.last = blks[2].last
		return phi.Expr
	}
	blks := b.Func.MakeBlocks(2)
	b.If(eq, blks[0], blks[1])
	b.SetBlockEx(blks[1], AtEnd, false)
	var source Expr
	if rawIntf, ok := x.RawType().Underlying().(*types.Interface); ok && rawIntf.NumMethods() > 0 {
		source = b.abiType(x.RawType())
	} else {
		source = b.Prog.Nil(b.Prog.AbiTypePtr())
	}
	b.Call(b.Pkg.rtFunc("PanicTypeAssert"), source, tx, tabi)
	b.Unreachable()
	b.SetBlockEx(blks[0], AtEnd, false)
	b.blk.last = blks[0].last
	return val()
}

// ChangeInterface constructs a value of one interface type from a
// value of another interface type known to be assignable to it.
// This operation cannot fail.
//
// Pos() returns the ast.CallExpr.Lparen if the instruction arose from
// an explicit T(e) conversion; the ast.TypeAssertExpr.Lparen if the
// instruction arose from an explicit e.(T) operation; or token.NoPos
// otherwise.
//
// Example printed form:
//
//	t1 = change interface interface{} <- I (t0)
func (b Builder) ChangeInterface(typ Type, x Expr) (ret Expr) {
	rawIntf := typ.raw.Type.Underlying().(*types.Interface)
	tabi := b.faceAbiType(x)
	data := b.faceData(x.impl)
	return Expr{b.unsafeInterface(rawIntf, nil, tabi, data), typ}
}

// -----------------------------------------------------------------------------

// InterfaceData returns the data pointer of an interface.
func (b Builder) InterfaceData(x Expr) Expr {
	dbgInstrf("InterfaceData %v\n", x.impl)
	return Expr{b.faceData(x.impl), b.Prog.VoidPtr()}
}

func (b Builder) faceData(x llvm.Value) llvm.Value {
	stored := llvm.CreateExtractValue(b.impl, x, 1)
	return b.fromStorageValue(b.Prog.VoidPtr(), stored)
}

func (b Builder) faceItab(x llvm.Value) llvm.Value {
	stored := llvm.CreateExtractValue(b.impl, x, 0)
	return b.fromStorageValue(b.Prog.VoidPtrPtr(), stored)
}

func (b Builder) faceAbiType(x Expr) Expr {
	if x.kind == vkIface {
		return b.InlineCall(b.Pkg.rtFunc("IfaceType"), x)
	}
	typ := b.Prog.AbiTypePtr()
	stored := llvm.CreateExtractValue(b.impl, x.impl, 0)
	return Expr{b.fromStorageValue(typ, stored), typ}
}

// -----------------------------------------------------------------------------

// InterfaceBasicTypeUsed reports link-time visibility of a basic type. Floating-
// point domains also include named types with that underlying kind. It defaults
// to true outside a closed Wasm executable using the development dead-code pass.
func (b Builder) InterfaceBasicTypeUsed(t *types.Basic) Expr {
	if !b.Prog.enableDeadcodeDrop || b.Prog.target.effectiveGOARCH() != "wasm" {
		return b.Prog.BoolVal(true)
	}
	name, _ := b.Prog.abi.TypeName(t)
	result := types.NewTuple(types.NewVar(token.NoPos, nil, "", types.Typ[types.Bool]))
	sig := types.NewSignatureType(nil, nil, nil, nil, result, false)
	predicate := b.Pkg.NewFunc(meta.InterfaceUsePrefix+name, sig, CDecl)
	return b.Call(predicate.Expr)
}
