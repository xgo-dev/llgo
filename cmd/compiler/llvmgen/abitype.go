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

package llvmgen

import (
	"crypto/sha256"
	"encoding/binary"
	"github.com/xgo-dev/llgo/types"
	"go/ast"
	"go/token"
	"sort"
	"strconv"

	"github.com/xgo-dev/llgo/cmd/compiler/genmethod"
	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen/abi"
	rabi "github.com/xgo-dev/llgo/runtime/abi"
	"github.com/xgo-dev/llvm"
)

// -----------------------------------------------------------------------------

/*
type Type struct {
	Size_       uintptr
	PtrBytes    uintptr // number of (prefix) bytes in the type that can contain pointers
	Hash        uint32  // hash of type; avoids computation in hash tables
	TFlag       TFlag   // extra type information flags
	Align_      uint8   // alignment of variable with this type
	FieldAlign_ uint8   // alignment of struct field with this type
	Kind_       uint8   // enumeration for C
	// function for comparing objects of this type
	// (ptr to object A, ptr to object B) -> ==?
	Equal func(unsafe.Pointer, unsafe.Pointer) bool
	// GCData stores the GC type data for the garbage collector.
	// If the KindGCProg bit is set in kind, GCData is a GC program.
	// Otherwise it is a ptrmask bitmap. See mbitmap.go for details.
	GCData     *byte
	Str_       string // string form
	PtrToThis_ *Type  // type for pointer to this type, may be nil
}
*/

var (
	// func(unsafe.Pointer, unsafe.Pointer) bool
	equalFunc = types.NewSignature(nil, types.NewTuple(types.NewVar(token.NoPos, nil, "", types.Typ[types.UnsafePointer]),
		types.NewVar(token.NoPos, nil, "", types.Typ[types.UnsafePointer])),
		types.NewTuple(types.NewVar(token.NoPos, nil, "", types.Typ[types.Bool])), false)
	// func(p unsafe.Pointer, h uintptr) uintptr
	hashFunc = types.NewSignature(nil, types.NewTuple(types.NewVar(token.NoPos, nil, "", types.Typ[types.UnsafePointer]),
		types.NewVar(token.NoPos, nil, "", types.Typ[types.Uintptr])),
		types.NewTuple(types.NewVar(token.NoPos, nil, "", types.Typ[types.Uintptr])), false)
)

func (p Program) directIfaceType(t types.Type, publicFunc bool) bool {
	if p.abi.IsClosureType(t, publicFunc) {
		return false
	}
	switch t := types.Unalias(t).(type) {
	case *types.Named:
		return p.directIfaceType(t.Underlying(), true)
	case *types.Pointer:
		return true
	case *types.Chan, *types.Map, *types.Signature:
		return true
	case *types.Basic:
		return t.Kind() == types.UnsafePointer
	case *types.Array:
		return t.Len() == 1 && p.directIfaceType(t.Elem(), false)
	case *types.Struct:
		return t.NumFields() == 1 && p.directIfaceType(t.Field(0).Type(), false)
	}
	return false
}

// staticPtrToThis reports whether *T must have a statically generated type
// descriptor. Runtime reflection can synthesize descriptors for methodless
// pointer types, but it cannot synthesize their method metadata.
func staticPtrToThis(t types.Type) (types.Type, bool) {
	if _, ok := types.Unalias(t).(*types.Pointer); ok {
		return nil, false
	}
	ptr := types.NewPointer(t)
	return ptr, types.NewMethodSet(ptr).Len() != 0
}

func (b Builder) abiCommonFields(t types.Type, name string, hasUncommon bool, publicSig *types.Signature, publicFunc bool, global llvm.Value) []llvm.Value {
	return b.abiCommonFieldsFor(t, nil, name, hasUncommon, publicSig, publicFunc, global)
}

func (b Builder) abiCommonFieldsFor(t, closure types.Type, name string, hasUncommon bool, publicSig *types.Signature, publicFunc bool, global llvm.Value) (fields []llvm.Value) {
	prog := b.Prog
	ab := prog.abi
	// Size uintptr
	fields = append(fields, prog.IntVal(uint64(ab.SizeEx(t, publicFunc)), prog.Uintptr()).impl)
	// PtrBytes uintptr
	fields = append(fields, prog.IntVal(uint64(ab.PtrBytesEx(t, publicFunc)), prog.Uintptr()).impl)
	// Hash uint32
	h := sha256.Sum256([]byte(name))
	hash := binary.LittleEndian.Uint32(h[:4])
	fields = append(fields, prog.IntVal(uint64(hash), prog.Uint32()).impl)
	// TFlag uint8
	display := t
	tflag := ab.TFlagEx(t, publicFunc)
	if closure != nil {
		display = closure
		tflag |= rabi.TFlagNamed | rabi.TFlagClosureFunc
	}
	if hasUncommon {
		tflag |= abi.TFlagUncommon
	}
	if prog.hasLegacyNativeTypeLayout(t) || prog.hasNativeTypeDirective(t) {
		tflag |= abi.TFlagNative
		if prog.canCallGoEntry(t) {
			tflag |= abi.TFlagDirectGoCallback
		}
	}
	fields = append(fields, prog.IntVal(uint64(tflag), prog.Byte()).impl)
	// Align uint8
	align := prog.IntVal(uint64(ab.Align(t)), prog.Byte()).impl
	fields = append(fields, align)
	// FieldAlign uint8
	fieldAlign := prog.IntVal(uint64(ab.FieldAlign(t)), prog.Byte()).impl
	fields = append(fields, fieldAlign)
	// Kind uint8
	kind := uint8(ab.KindEx(t, publicFunc))
	if prog.directIfaceType(t, publicFunc) {
		kind |= uint8(abi.KindDirectIface)
	}
	if prog.isStdcallType(t) {
		kind |= uint8(abi.KindStdcall)
	} else if publicSig != nil && tflag&abi.TFlagNative == 0 {
		kind |= uint8(abi.KindFuncPublic)
	}
	fields = append(fields, prog.IntVal(uint64(kind), prog.Byte()).impl)
	// Equal func(unsafe.Pointer, unsafe.Pointer) bool
	var equal Expr
	switch name := ab.EqualName(t); name {
	case "":
		equal = prog.Nil(prog.Type(equalFunc, GoDecl))
	case "structequal", "arrayequal":
		if prog.target.effectiveGOARCH() == "wasm" && ab.IsRegularMemory(t) {
			// Regular-memory values have no padding or special equality rules.
			// A fixed-size helper avoids retaining field metadata for comparison.
			equal = b.Pkg.regularMemoryEqual(uint64(ab.Size(t)))
			b.Pkg.recordAbiTypeFakeUse(global, equal.impl)
			typ := prog.Type(equal.raw.Type, GoDecl)
			equal = checkExpr(equal, typ.raw.Type, b)
		} else if prog.useScalarStructAlgorithm(t) {
			typeName, _ := ab.TypeName(t)
			equal = b.Pkg.scalarStructEqual(t, typeName)
			b.Pkg.recordAbiTypeFakeUse(global, equal.impl)
			equal = checkExpr(equal, prog.Type(equalFunc, GoDecl).raw.Type, b)
		} else {
			equal = b.Pkg.rtEnvFunc(RuntimeSymbol(name, "structequal", "arrayequal"))
			b.Pkg.recordAbiTypeFakeUse(global, equal.impl)
			env := b.abiType(t)
			equal = b.aggregateValue(prog.Type(equalFunc, GoDecl), equal.impl, env.impl)
		}
	default:
		equal = b.Pkg.rtFunc(RuntimeSymbol(name,
			"memequal0", "memequal8", "memequal16", "memequal32", "memequal64", "memequalptr", "f32equal",
			"f64equal", "c64equal", "c128equal", "strequal", "nilinterequal", "interequal",
		))
		b.Pkg.recordAbiTypeFakeUse(global, equal.impl)
		typ := b.Prog.Type(equal.raw.Type, GoDecl)
		equal = checkExpr(equal, typ.raw.Type, b)
	}
	fields = append(fields, equal.impl)
	// GCData     *byte
	fields = append(fields, prog.Nil(prog.Pointer(prog.Byte())).impl)
	// Str_       string
	fields = append(fields, b.Str(ab.Str(display)).impl)
	// PtrToThis_ *Type
	ptr, static := staticPtrToThis(t)
	if !static {
		fields = append(fields, prog.Nil(prog.AbiTypePtr()).impl)
	} else {
		fields = append(fields, b.abiType(ptr).impl)
	}
	return
}

// Share one metadata-independent equality function per size, including arrays.
func (p Package) regularMemoryEqual(size uint64) Expr {
	switch size {
	case 0, 1, 2, 4, 8, 16:
		return p.rtFunc(RuntimeSymbol("memequal"+strconv.FormatUint(size*8, 10),
			"memequal0", "memequal8", "memequal16", "memequal32", "memequal64", "memequal128"))
	}
	name := "_llgo_memequal." + strconv.FormatUint(size, 10)
	fn := p.FuncOf(name)
	if fn == nil {
		fn = p.NewFunc(name, equalFunc, GoDecl)
		fn.impl.SetLinkage(llvm.WeakODRLinkage)
		builder := fn.MakeBody(1)
		defer builder.Dispose()
		builder.Return(builder.Call(p.rtFunc("memequal"), fn.Param(0), fn.Param(1), p.Prog.IntVal(size, p.Prog.Uintptr())))
		builder.EndBuild()
	}
	return fn.Expr
}

// Match typehashImpl exactly, including its distinct 4/8-byte algorithms.
func (p Package) regularMemoryHash(size uint64) Expr {
	// Omit size 0: typehashImpl calls memhash(p, seed, 0), whereas memhash0
	// returns the seed unchanged. Zero-sized keys need the wrapper below.
	switch size {
	case 1, 2, 4, 8, 16:
		return p.rtFunc(RuntimeSymbol("memhash"+strconv.FormatUint(size*8, 10),
			"memhash8", "memhash16", "memhash32", "memhash64", "memhash128"))
	}
	name := "_llgo_memhash." + strconv.FormatUint(size, 10)
	fn := p.FuncOf(name)
	if fn == nil {
		fn = p.NewFunc(name, hashFunc, GoDecl)
		fn.impl.SetLinkage(llvm.WeakODRLinkage)
		builder := fn.MakeBody(1)
		defer builder.Dispose()
		builder.Return(builder.Call(p.rtFunc("memhash"), fn.Param(0), fn.Param(1), p.Prog.IntVal(size, p.Prog.Uintptr())))
		builder.EndBuild()
	}
	return fn.Expr
}

// useScalarStructAlgorithm selects small non-regular-memory structs with Go
// layout on 64-bit non-Wasm targets. Named fields must be integers or pointers.
// The generated code ignores padding and blank fields.
func (p Program) useScalarStructAlgorithm(t types.Type) bool {
	strct, ok := t.Underlying().(*types.Struct)
	if !ok || p.target.effectiveGOARCH() == "wasm" || p.GoWordSize() != 8 ||
		strct.NumFields() < 2 || !CanInlineStructEqual(strct, uint64(p.abi.Size(t)), p.GoWordSize()) ||
		p.abi.IsRegularMemory(t) || p.hasLegacyNativeTypeLayout(t) || p.hasNativeTypeDirective(t) {
		return false
	}
	for i := 0; i < strct.NumFields(); i++ {
		field := strct.Field(i)
		if field.Name() == "_" {
			continue
		}
		switch typ := field.Type().Underlying().(type) {
		case *types.Pointer:
		case *types.Basic:
			if typ.Info()&types.IsInteger == 0 && typ.Kind() != types.UnsafePointer {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (p Package) scalarStructEqual(t types.Type, typeName string) Expr {
	name := "_llgo_equal." + typeName
	fn := p.FuncOf(name)
	if fn == nil {
		fn = p.NewFunc(name, equalFunc, GoDecl)
		p.setODRLinkage(fn.impl, llvm.WeakODRLinkage)
		b := fn.MakeBody(1)
		defer b.Dispose()
		ptr := p.Prog.Pointer(p.Prog.Type(t, GoDecl))
		left, right := b.PtrCast(ptr, fn.Param(0)), b.PtrCast(ptr, fn.Param(1))
		result := p.Prog.BoolVal(true)
		strct := t.Underlying().(*types.Struct)
		for i := range strct.NumFields() {
			field := strct.Field(i)
			if field.Name() != "_" {
				x, y := b.Load(b.FieldAddr(left, i)), b.Load(b.FieldAddr(right, i))
				result = b.BinOp(token.AND, result, b.BinOp(token.EQL, x, y))
			}
		}
		b.Return(result)
		b.EndBuild()
	}
	return fn.Expr
}

func (p Package) scalarStructHash(t types.Type, typeName string) Expr {
	name := "_llgo_hash." + typeName
	fn := p.FuncOf(name)
	if fn == nil {
		fn = p.NewFunc(name, hashFunc, GoDecl)
		p.setODRLinkage(fn.impl, llvm.WeakODRLinkage)
		b := fn.MakeBody(1)
		defer b.Dispose()
		ptr := b.PtrCast(p.Prog.Pointer(p.Prog.Type(t, GoDecl)), fn.Param(0))
		result := fn.Param(1)
		strct := t.Underlying().(*types.Struct)
		for i := range strct.NumFields() {
			field := strct.Field(i)
			if field.Name() != "_" {
				// Match the generic hash used for this key through reflection.
				hash := p.regularMemoryHash(uint64(p.Prog.abi.Size(field.Type())))
				result = b.Call(hash, b.PtrCast(p.Prog.VoidPtr(), b.FieldAddr(ptr, i)), result)
			}
		}
		b.Return(result)
		b.EndBuild()
	}
	return fn.Expr
}

func (b Builder) abiMapHasher(key types.Type, global llvm.Value) Expr {
	prog, pkg := b.Prog, b.Pkg
	var hash Expr
	if prog.target.effectiveGOARCH() == "wasm" {
		if prog.abi.IsRegularMemory(key) {
			hash = pkg.regularMemoryHash(uint64(prog.abi.Size(key)))
		} else if basic, ok := key.Underlying().(*types.Basic); ok {
			var name string
			switch basic.Kind() {
			case types.String:
				name = "strhash"
			case types.Float32:
				name = "f32hash"
			case types.Float64:
				name = "f64hash"
			case types.Complex64:
				name = "c64hash"
			case types.Complex128:
				name = "c128hash"
			}
			if name != "" {
				hash = pkg.rtFunc(RuntimeSymbol(name, "strhash", "f32hash", "f64hash", "c64hash", "c128hash"))
			}
		}
	} else if prog.useScalarStructAlgorithm(key) {
		name, _ := prog.abi.TypeName(key)
		hash = pkg.scalarStructHash(key, name)
	}
	if !hash.IsNil() {
		pkg.recordAbiTypeFakeUse(global, hash.impl)
		return checkExpr(hash, prog.Type(hashFunc, GoDecl).raw.Type, b)
	}
	hash = pkg.rtEnvFunc("typehash")
	pkg.recordAbiTypeFakeUse(global, hash.impl)
	return b.aggregateValue(prog.Type(hashFunc, GoDecl), hash.impl, b.abiType(key).impl)
}

func (b Builder) abiMapBucket(t *types.Map, bucket types.Type) Expr {
	prog, pkg := b.Prog, b.Pkg
	if prog.target.effectiveGOARCH() != "wasm" {
		return b.abiType(bucket)
	}
	// Buckets are allocator records, not source Go values. Like reflect.bucketOf,
	// retain their physical layout without comparison algorithms or fields.
	// A separate symbol prevents sharing the stripped descriptor with any Go
	// struct of the same layout, and keeps it out of the reflection type list.
	name, _ := prog.abi.TypeName(t)
	name += "$bucket"
	g := pkg.VarOf(name)
	if g == nil {
		ab := prog.abi
		typ := prog.AbiType()
		g = pkg.doNewVar(name, prog.AbiTypePtr())
		fields := []llvm.Value{
			prog.IntVal(uint64(ab.Size(bucket)), prog.Uintptr()).impl,
			prog.IntVal(uint64(ab.PtrBytes(bucket)), prog.Uintptr()).impl,
			prog.IntVal(0, prog.Uint32()).impl, // Hash
			prog.IntVal(0, prog.Byte()).impl,   // TFlag
			prog.IntVal(uint64(ab.Align(bucket)), prog.Byte()).impl,
			prog.IntVal(uint64(ab.FieldAlign(bucket)), prog.Byte()).impl,
			prog.IntVal(uint64(ab.Kind(bucket)), prog.Byte()).impl,
			prog.Nil(prog.Type(equalFunc, GoDecl)).impl,
			prog.Nil(prog.Pointer(prog.Byte())).impl, // GCData, as for other static types
			b.Str("bucket").impl,
			prog.Nil(prog.AbiTypePtr()).impl,
		}
		g.impl.SetInitializer(prog.constStructValue(typ, fields))
		g.impl.SetGlobalConstant(true)
		pkg.setODRLinkage(g.impl, llvm.WeakODRLinkage)
	}
	return Expr{g.impl, prog.AbiTypePtr()}
}

func (b Builder) abiStructFields(t *types.Struct, name string) llvm.Value {
	prog := b.Prog
	n := t.NumFields()
	if n == 0 {
		return prog.Nil(prog.rtType("Slice")).impl
	}
	g := b.Pkg.VarOf(name)
	if g == nil {
		ft := prog.rtType("structfield")
		offsets := b.abiStructFieldOffsets(t)
		fields := make([]llvm.Value, n)
		for i := 0; i < n; i++ {
			f := t.Field(i)
			var values []llvm.Value
			encoded := rabi.EncodeStructFieldName(f.Name(), t.Tag(i), f.Exported(), f.Embedded())
			values = append(values, b.Pkg.createGlobalStr(encoded))
			// Keep the storage descriptor for Go closures. Reflect exposes the
			// signature when the field's public type is requested.
			values = append(values, b.abiType(f.Type()).impl)
			values = append(values, prog.IntVal(uint64(offsets[i]), prog.Uintptr()).impl)
			fields[i] = prog.constStructValue(ft, values)
		}
		atyp := prog.rawType(types.NewArray(ft.RawType(), int64(n)))
		data := Expr{llvm.ConstArray(ft.ll, fields), atyp}
		g = b.Pkg.doNewVar(name, prog.Pointer(atyp))
		g.Init(data)
		g.impl.SetGlobalConstant(true)
		b.Pkg.setODRLinkage(g.impl, llvm.WeakODRLinkage)
	}
	size := uint64(n)
	return prog.constStructValue(prog.rtType("Slice"), []llvm.Value{
		g.impl,
		prog.IntVal(size, prog.Int()).impl,
		prog.IntVal(size, prog.Int()).impl,
	})
}

func (b Builder) abiClosureFields(sig *types.Signature, name string) llvm.Value {
	prog := b.Prog
	g := b.Pkg.VarOf(name)
	if g == nil {
		ft := prog.rtType("structfield")
		fields := []llvm.Value{
			prog.constStructValue(ft, []llvm.Value{
				b.Pkg.createGlobalStr(rabi.EncodeStructFieldName("$f", "", false, false)),
				b.abiPublicType(sig).impl,
				prog.IntVal(0, prog.Uintptr()).impl,
			}),
			prog.constStructValue(ft, []llvm.Value{
				b.Pkg.createGlobalStr(rabi.EncodeStructFieldName("$data", "", false, false)),
				b.abiType(types.Typ[types.UnsafePointer]).impl,
				prog.IntVal(uint64(prog.abi.PtrSize), prog.Uintptr()).impl,
			}),
		}
		atyp := prog.rawType(types.NewArray(ft.RawType(), 2))
		data := Expr{llvm.ConstArray(ft.ll, fields), atyp}
		g = b.Pkg.doNewVar(name, prog.Pointer(atyp))
		g.Init(data)
		g.impl.SetGlobalConstant(true)
		b.Pkg.setODRLinkage(g.impl, llvm.WeakODRLinkage)
	}
	return prog.constStructValue(prog.rtType("Slice"), []llvm.Value{
		g.impl,
		prog.IntVal(2, prog.Int()).impl,
		prog.IntVal(2, prog.Int()).impl,
	})
}

func (b Builder) abiStructFieldOffsets(t *types.Struct) []int64 {
	fields := make([]*types.Var, t.NumFields())
	for i := range fields {
		fields[i] = t.Field(i)
	}
	return b.Prog.abi.Sizes.Offsetsof(fields)
}

/*
type InterfaceType struct {
	Type
	PkgPath_ string    // import path
	Methods  []Imethod // sorted by hash
}

type Imethod struct {
	Name_ string    // name of method
	Typ_  *FuncType // .(*FuncType) underneath
}
*/

func (b Builder) abiInterfaceImethods(t *types.Interface, name string) llvm.Value {
	prog := b.Prog
	n := t.NumMethods()
	if n == 0 {
		return prog.Nil(prog.rtType("Slice")).impl
	}
	g := b.Pkg.VarOf(name)
	if g == nil {
		ft := prog.rtType("Imethod")
		fields := make([]llvm.Value, n)
		for i := 0; i < n; i++ {
			f := t.Method(i)
			var values []llvm.Value
			name := f.Name()
			if !token.IsExported(name) {
				name = abi.FullName(f.Pkg(), name)
			}
			values = append(values, b.Str(name).impl)
			values = append(values, b.abiPublicType(f.Type()).impl)
			fields[i] = prog.constStructValue(ft, values)
		}
		atyp := prog.rawType(types.NewArray(ft.RawType(), int64(n)))
		data := Expr{llvm.ConstArray(ft.ll, fields), atyp}
		g = b.Pkg.doNewVar(name, prog.Pointer(atyp))
		g.Init(data)
		g.impl.SetGlobalConstant(true)
		b.Pkg.setODRLinkage(g.impl, llvm.WeakODRLinkage)
	}
	size := uint64(n)
	return prog.constStructValue(prog.rtType("Slice"), []llvm.Value{
		g.impl,
		prog.IntVal(size, prog.Int()).impl,
		prog.IntVal(size, prog.Int()).impl,
	})
}

func (b Builder) abiSignatureTypes(t *types.Signature, name string) llvm.Value {
	prog := b.Prog
	in, out := t.Params(), t.Results()
	n := in.Len() + out.Len()
	if n == 0 {
		return llvm.ConstNull(prog.AbiTypePtr().ll)
	}
	g := b.Pkg.VarOf(name)
	if g == nil {
		ft := prog.AbiTypePtr()
		fields := make([]llvm.Value, n)
		index := 0
		for _, tuple := range []*types.Tuple{in, out} {
			for i := 0; i < tuple.Len(); i++ {
				field := b.abiPublicType(tuple.At(i).Type()).impl
				fields[index] = prog.toStorageConstant(ft, field)
				index++
			}
		}
		atyp := prog.rawType(types.NewArray(ft.RawType(), int64(n)))
		data := Expr{llvm.ConstArray(prog.storageType(ft), fields), atyp}
		g = b.Pkg.doNewVar(name, prog.Pointer(atyp))
		g.Init(data)
		g.impl.SetGlobalConstant(true)
		b.Pkg.setODRLinkage(g.impl, llvm.WeakODRLinkage)
	}
	return g.impl
}

func (b Builder) abiExtendedFields(t types.Type, name string, publicFunc bool, global llvm.Value) (fields []llvm.Value) {
	prog := b.Prog
	pkg := b.Pkg
	if prog.abi.IsClosureType(t, publicFunc) {
		sig := types.Unalias(t).Underlying().(*types.Signature)
		name, _ = prog.abi.TypeNameEx(t, publicFunc)
		return []llvm.Value{
			b.Str("").impl,
			b.abiClosureFields(sig, name+"$fields"),
		}
	}
	switch t := types.Unalias(t).(type) {
	case *types.Basic:
	case *types.Pointer:
		fields = []llvm.Value{
			b.abiPublicType(t.Elem()).impl,
		}
	case *types.Chan:
		dir, _ := abi.ChanDir(t.Dir())
		fields = []llvm.Value{
			b.abiPublicType(t.Elem()).impl,
			prog.IntVal(uint64(dir), prog.Int()).impl,
		}
	case *types.Slice:
		fields = []llvm.Value{
			b.abiPublicType(t.Elem()).impl,
		}
	case *types.Array:
		elem := t.Elem()
		fields = []llvm.Value{
			b.abiPublicType(elem).impl,
			b.abiType(types.NewSlice(elem)).impl,
			prog.IntVal(uint64(t.Len()), prog.Uintptr()).impl,
		}
	case *types.Map:
		bucket := prog.abi.MapBucket(t)
		flags := prog.abi.MapFlags(t)
		keySize := prog.abi.Size(t.Key())
		if flags&1 != 0 {
			keySize = prog.abi.PtrSize
		}
		elemSize := prog.abi.Size(t.Elem())
		if flags&2 != 0 {
			elemSize = prog.abi.PtrSize
		}
		hasher := b.abiMapHasher(t.Key(), global)
		fields = []llvm.Value{
			b.abiPublicType(t.Key()).impl,
			// Map operations use Elem for physical copies during bucket
			// evacuation. Keep LLGo's two-word closure representation here;
			// reflect converts it back to the public function type in Elem.
			b.abiType(t.Elem()).impl,
			b.abiMapBucket(t, bucket).impl,
			hasher.impl,
			prog.IntVal(uint64(keySize), prog.Byte()).impl,
			prog.IntVal(uint64(elemSize), prog.Byte()).impl,
			prog.IntVal(uint64(prog.abi.Size(bucket)), prog.Uint16()).impl,
			prog.IntVal(uint64(flags), prog.Uint32()).impl,
		}
	case *types.Signature:
		name, _ := prog.abi.TypeNameEx(t, true)
		fields = []llvm.Value{
			b.abiSignatureTypes(t, name+"$params"),
			prog.IntVal(uint64(t.Params().Len()), prog.Int()).impl,
			prog.IntVal(uint64(t.Results().Len()), prog.Int()).impl,
		}
		if prog.target.usesWasmReflectBridges() {
			bridges := pkg.wasmReflectBridge(t)
			fields = append(fields, bridges.call.impl, bridges.make.impl)
		}
	case *types.Struct:
		name, _ = prog.abi.TypeName(t)
		var pkgPath string
		n := t.NumFields()
		for i := 0; i < n; i++ {
			if f := t.Field(i); !f.Exported() {
				if pkg := f.Pkg(); pkg != nil {
					pkgPath = reflectPkgPath(pkg)
					break
				}
			}
		}
		fields = []llvm.Value{
			b.Str(pkgPath).impl,
			b.abiStructFields(t, name+"$fields"),
		}
	case *types.Interface:
		name, _ = prog.abi.TypeName(t)
		fields = []llvm.Value{
			b.Str(pkg.Path()).impl,
			b.abiInterfaceImethods(t, name+"$imethods"),
		}
	case *types.Named:
		return b.abiExtendedFields(t.Underlying(), name, publicFunc, global)
	}
	return
}

type abiTypeChild struct {
	typ        types.Type
	publicFunc bool
}

func (b Builder) recordTypeChildren(parentName string, t types.Type, publicFunc bool) {
	mb := b.Pkg.metaBuilder
	if mb == nil {
		return
	}
	parent := mb.Sym(parentName)
	for _, child := range b.directTypeChildren(t, publicFunc) {
		childName, _ := b.Prog.abi.TypeNameEx(child.typ, child.publicFunc)
		mb.AddTypeChild(parent, mb.Sym(childName))
	}
}

func (b Builder) directTypeChildren(t types.Type, publicFunc bool) []abiTypeChild {
	children := b.structuralTypeChildren(t, publicFunc)
	// Runtime reflection can lazily derive methodless *T descriptors. Keep the
	// type-child edge only when the static descriptor carries method metadata.
	if ptr, static := staticPtrToThis(t); static {
		children = append(children, abiTypeChild{typ: ptr})
	}
	return children
}

func (b Builder) structuralTypeChildren(t types.Type, publicFunc bool) []abiTypeChild {
	if b.Prog.abi.IsClosureType(t, publicFunc) {
		sig := types.Unalias(t).Underlying().(*types.Signature)
		return []abiTypeChild{
			{typ: sig, publicFunc: true},
			{typ: types.Typ[types.UnsafePointer]},
		}
	}
	switch t := types.Unalias(t).(type) {
	case *types.Basic:
		return nil
	case *types.Pointer:
		return []abiTypeChild{{typ: t.Elem(), publicFunc: true}}
	case *types.Chan:
		return []abiTypeChild{{typ: t.Elem(), publicFunc: true}}
	case *types.Slice:
		return []abiTypeChild{{typ: t.Elem(), publicFunc: true}}
	case *types.Array:
		return []abiTypeChild{{typ: t.Elem(), publicFunc: true}}
	case *types.Map:
		return []abiTypeChild{
			{typ: t.Key(), publicFunc: true},
			{typ: t.Elem()},
		}
	case *types.Signature:
		var children []abiTypeChild
		children = appendTupleTypeChildren(children, t.Params())
		children = appendTupleTypeChildren(children, t.Results())
		return children
	case *types.Struct:
		children := make([]abiTypeChild, 0, t.NumFields())
		for i := 0; i < t.NumFields(); i++ {
			children = append(children, abiTypeChild{typ: t.Field(i).Type()})
		}
		return children
	case *types.Named:
		if basic, ok := t.Underlying().(*types.Basic); ok && basic.Info()&(types.IsFloat|types.IsComplex) != 0 {
			// Panic printing can inspect a named floating-point kind without
			// converting it to the corresponding basic interface type.
			return []abiTypeChild{{typ: basic}}
		}
		return b.structuralTypeChildren(t.Underlying(), publicFunc)
	}
	return nil
}

func appendTupleTypeChildren(children []abiTypeChild, tuple *types.Tuple) []abiTypeChild {
	if tuple == nil {
		return children
	}
	for i := 0; i < tuple.Len(); i++ {
		children = append(children, abiTypeChild{typ: tuple.At(i).Type(), publicFunc: true})
	}
	return children
}

func (b Builder) abiUncommonPkg(t types.Type) (*types.Package, string) {
retry:
	switch typ := types.Unalias(t).(type) {
	case *types.Pointer:
		t = typ.Elem()
		goto retry
	case *types.Named:
		pkg := typ.Obj().Pkg()
		return pkg, reflectPkgPath(pkg)
	}
	return nil, b.Pkg.Path()
}

func reflectPkgPath(pkg *types.Package) string {
	if pkg == nil {
		return ""
	}
	if pkg.Path() == "command-line-arguments" && pkg.Name() != "" {
		return pkg.Name()
	}
	return abi.PathOf(pkg)
}

// A named type needs an uncommon descriptor even when its method set is empty.
func abiUncommonMethodSet(t types.Type) *types.MethodSet {
	switch t := types.Unalias(t).(type) {
	case *types.Named:
		if _, isInterface := t.Underlying().(*types.Interface); isInterface {
			return &types.MethodSet{}
		}
		return types.NewMethodSet(t)
	case *types.Struct, *types.Pointer:
		if mset := types.NewMethodSet(t); mset.Len() != 0 {
			return mset
		}
	}
	return nil
}

/*
type UncommonType struct {
	PkgPath_ string // import path; empty for built-in types like int, string
	Mcount   uint16 // number of methods
	Xcount   uint16 // number of exported methods
	Moff     uint32 // offset from this uncommontype to [mcount]Method
}
*/

func (b Builder) abiUncommonType(t types.Type, methods []*types.Selection) llvm.Value {
	prog := b.Prog
	ft := prog.rtType("uncommonType")
	var fields []llvm.Value
	_, pkgPath := b.abiUncommonPkg(t)
	fields = append(fields, b.Str(pkgPath).impl)
	mcount := len(methods)
	var xcount int
	for i := 0; i < mcount; i++ {
		if ast.IsExported(methods[i].Obj().Name()) {
			xcount++
		}
	}
	moff := prog.SizeOf(ft)
	fields = append(fields, prog.IntVal(uint64(mcount), prog.Uint16()).impl)
	fields = append(fields, prog.IntVal(uint64(xcount), prog.Uint16()).impl)
	fields = append(fields, prog.IntVal(moff, prog.Uint32()).impl)
	return prog.constStructValue(ft, fields)
}

/*
type Method struct {
	Name_ string    // name of method
	Mtyp_ *FuncType // method type (without receiver)
	Ifn_  Text      // fn used in interface call (one-word receiver)
	Tfn_  Text      // fn used for normal method call
}
*/

func (b Builder) abiUncommonMethods(t types.Type, methods []*types.Selection) llvm.Value {
	prog := b.Prog
	ft := prog.rtType("Method")
	n := len(methods)
	fields := make([]llvm.Value, n)
	typeName, _ := prog.abi.TypeName(t)
	for i := 0; i < n; i++ {
		m := methods[i]
		obj := m.Obj().(*types.Func)
		fullName := abiMethodName(obj)
		name := b.Str(fullName).impl
		ifn, tfn := b.abiMethodFuncs(t, m)
		var values []llvm.Value
		values = append(values, name)
		msig := m.Type().(*types.Signature)
		ftyp := types.NewSignatureType(nil, nil, nil, msig.Params(), msig.Results(), msig.Variadic())
		values = append(values, b.abiPublicType(ftyp).impl)
		values = append(values, ifn)
		values = append(values, tfn)
		fields[i] = prog.constStructValue(ft, values)
		if prog.target.usesWasmReflectBridges() {
			// Type.Method constructs a method-expression signature at runtime.
			// Retain that descriptor with the method wrapper only when reflection
			// can expose it.
			expression := methodExprSignature(msig)
			b.abiPublicType(expression)
			if mb := b.Pkg.metaBuilder; mb != nil {
				expressionName, _ := prog.abi.TypeNameEx(expression, true)
				mb.AddOrdinaryEdge(mb.Sym(tfn.Name()), mb.Sym(expressionName))
			}
		}
		if mb := b.Pkg.metaBuilder; mb != nil {
			mtypeName, _ := prog.abi.TypeNameEx(ftyp, true)
			mb.AddMethodSlot(mb.Sym(typeName), fullName, mb.Sym(mtypeName), mb.Sym(ifn.Name()), mb.Sym(tfn.Name()))
		}
	}
	return llvm.ConstArray(ft.ll, fields)
}

// abiMethodFuncs returns the interface-call and method-expression entry points
// stored in a concrete type's method metadata. Keep this shared with static
// itab construction so both representations select exactly the same wrapper.
func (b Builder) abiMethodFuncs(t types.Type, m *types.Selection) (ifn, tfn llvm.Value) {
	pkg, _ := b.abiUncommonPkg(t)
	anonymous := pkg == nil
	if anonymous {
		pkg = types.NewPackage(b.Pkg.Path(), "")
	}
	obj := m.Obj().(*types.Func)
	mSig := m.Type().(*types.Signature)
	// funcName uses this same receiver package for the emitted wrapper
	// definition; MethodSymbolName must see identical inputs here.
	mSymbolName := MethodSymbolName(pkg, obj, obj.Name())
	tfnFn := b.abiMethodFunc(anonymous, pkg, mSymbolName, mSig)
	// Tfn is used as a method-expression funcval. Its explicit receiver is
	// already part of that semantic signature, so it is a no-env entry.
	tfn = tfnFn.impl
	ifn = tfn
	if _, ok := m.Recv().Underlying().(*types.Pointer); !ok {
		pRecv := types.NewVar(token.NoPos, pkg, "", types.NewPointer(mSig.Recv().Type()))
		pSig := types.NewSignature(pRecv, mSig.Params(), mSig.Results(), mSig.Variadic())
		ifn = b.abiMethodFunc(anonymous, pkg, mSymbolName, pSig).impl
	}
	return
}

func (b Builder) abiInterfaceMethods(mset *types.MethodSet) []*types.Selection {
	if mset == nil {
		return nil
	}
	n := mset.Len()
	methods := make([]*types.Selection, 0, n)
	for i := 0; i < n; i++ {
		m := mset.At(i)
		if genmethod.SupportsGenericMethods && genmethod.IsGenericMethod(m.Type()) {
			continue
		}
		fn, _ := m.Obj().(*types.Func)
		if b.Prog.isNoInterfaceMethod(fn) {
			continue
		}
		methods = append(methods, m)
	}
	return methods
}

func abiMethodName(obj types.Object) string {
	name := obj.Name()
	if token.IsExported(name) {
		return name
	}
	return abi.FullName(obj.Pkg(), name)
}

func methodExprSignature(sig *types.Signature) *types.Signature {
	recv := sig.Recv()
	if recv == nil {
		return sig
	}
	params := sig.Params()
	n := params.Len()
	vars := make([]*types.Var, n+1)
	vars[0] = types.NewVar(recv.Pos(), recv.Pkg(), recv.Name(), recv.Type())
	for i := 0; i < n; i++ {
		vars[i+1] = params.At(i)
	}
	return types.NewSignatureType(nil, nil, nil, types.NewTuple(vars...), sig.Results(), sig.Variadic())
}

func (b Builder) abiMethodFunc(anonymous bool, mPkg *types.Package, mName string, mSig *types.Signature) Function {
	var fullName string
	if anonymous {
		fullName = b.Pkg.Path() + "." + types.TypeString(mSig.Recv().Type(), abi.PathOf) + "." + mName
	} else {
		fullName = FuncName(mPkg, mName, mSig.Recv(), false)
	}
	if b.Pkg.fnlink != nil {
		fullName = b.Pkg.fnlink(fullName)
	}
	return b.Pkg.NewFunc(fullName, mSig, GoDecl) // TODO(xsw): use rawType to speed up
}

/*
	struct Type {
		CommonType (_type)
		Extended
	}

	struct {
		Type
		UncommonType
		[N]Method
	}
*/
func (b Builder) abiType(t types.Type) Expr {
	return b.abiTypeEx(t, false)
}

func (b Builder) abiPublicType(t types.Type) Expr {
	return b.abiTypeEx(t, true)
}

func (b Builder) abiTypeEx(t types.Type, publicFunc bool) Expr {
	prog := b.Prog
	pkg := b.Pkg
	name, _ := prog.abi.TypeNameEx(t, publicFunc)
	g := pkg.VarOf(name)
	if g == nil {
		if prog.patchType != nil {
			t = prog.patchType(t)
		}
		b.recordTypeChildren(name, t, publicFunc)
		mset := abiUncommonMethodSet(t)
		if mset != nil && mset.Len() != 0 && prog.compileMethods != nil {
			prog.compileMethods(pkg, types.Unalias(t))
		}
		methods := b.abiInterfaceMethods(mset)
		rt := prog.rtNamedABIEx(t, publicFunc)
		publicSig := prog.publicReflectFuncEx(t, publicFunc)
		typ := prog.abiDescriptorType(rt, publicSig, mset != nil, len(methods))
		g = pkg.doNewVar(name, prog.Type(types.NewPointer(typ), GoDecl))
		commonFields := b.abiCommonFields(t, name, mset != nil, publicSig, publicFunc, g.impl)
		extendedFields := b.abiExtendedFields(t, name, publicFunc, g.impl)
		fields := commonFields
		if len(extendedFields) != 0 {
			fields = append([]llvm.Value{
				prog.constStructValue(prog.AbiType(), fields),
			}, extendedFields...)
		}
		if sig := prog.namedClosureSignature(t); sig != nil {
			st := prog.rtType("structtype")
			fields = []llvm.Value{
				prog.constStructValue(st, fields),
				b.abiClosureFuncType(t, sig, name, g.impl),
			}
		}
		if publicSig != nil {
			public := b.abiPublicType(publicSig)
			entry := llvm.ConstNull(prog.tyVoidPtr())
			if alias, ok := t.(*types.Alias); ok && prog.nativeFuncAliasABI(alias) != "" {
				sig := types.Unalias(alias).(*types.Signature)
				fn := Expr{entry, prog.rawType(alias)}
				cc, spelling := llvm.CCallConv, "c"
				if prog.isStdcallType(alias) {
					cc, spelling = prog.stdcallCallConv(), "stdcall"
				}
				if !HasNameValist(sig) && (cc != llvm.CCallConv || b.needsNativeFuncval(fn)) {
					goSig := sig
					if goSig.CallConv() != types.Go {
						goSig = goSig.WithCallConv(types.Go)
					}
					entry = b.funcvalAdapterFor(fn, goSig, cc, spelling).impl
					pkg.recordAbiTypeFakeUse(g.impl, entry)
				}
			}
			fields = []llvm.Value{prog.constStructValue(prog.Type(rt, GoDecl), fields), public.impl, entry}
			if mb := pkg.metaBuilder; mb != nil {
				publicName, _ := prog.abi.TypeNameEx(publicSig, true)
				mb.AddTypeChild(mb.Sym(name), mb.Sym(publicName))
			}
		}
		if mset != nil {
			fields = []llvm.Value{
				prog.constStructValue(prog.Type(rt, GoDecl), fields),
				b.abiUncommonType(t, methods),
				b.abiUncommonMethods(t, methods),
			}
			if pkg.metaBuilder != nil {
				pkg.abiTypeWithUncommon[g.impl] = struct{}{}
			}
		}
		g.impl.SetInitializer(prog.constStructValueAs(prog.Type(typ, GoDecl), g.impl.GlobalValueType(), fields))
		g.impl.SetGlobalConstant(true)
		b.Pkg.setODRLinkage(g.impl, llvm.WeakODRLinkage)
		if prog.enableGoGlobalDCE {
			prog.addMethodTypeMetadata(g.impl, prog.Type(typ, GoDecl), methods)
		}
		prog.abiSymbol[name] = &AbiSymbol{Name: name, PkgPath: pkg.Path(), Raw: t, PublicFunc: publicFunc, Typ: g.Type, MSet: mset}
	}
	ret := Expr{llvm.ConstGEP(g.impl.GlobalValueType(), g.impl, []llvm.Value{
		llvm.ConstInt(prog.Int32().ll, 0, false),
		llvm.ConstInt(prog.Int32().ll, 0, false),
	}), prog.AbiTypePtr()}
	if prog.enableGoGlobalDCE {
		b.recordAbiTypeFakeUses(g.impl)
	}
	return ret
}

// The public function descriptor links straight back to its storage type,
// which owns the method table and the pointer-to-type metadata.
func (b Builder) abiClosureFuncType(t types.Type, sig *types.Signature, name string, closure llvm.Value) llvm.Value {
	prog, pkg := b.Prog, b.Pkg
	name += "$reflectfunc"
	wrapper := prog.rtType("closurefunctype")
	g := pkg.doNewVar(name, prog.Pointer(wrapper))
	common := b.abiCommonFieldsFor(sig, t, name, true, nil, true, g.impl)
	fields := append([]llvm.Value{prog.constStructValue(prog.AbiType(), common)},
		b.abiExtendedFields(sig, name, true, g.impl)...)
	g.impl.SetInitializer(prog.constStructValueAs(wrapper, g.impl.GlobalValueType(), []llvm.Value{
		prog.constStructValue(prog.rtType("functype"), fields),
		closure,
	}))
	g.impl.SetGlobalConstant(true)
	pkg.setODRLinkage(g.impl, llvm.WeakODRLinkage)
	return g.impl
}

// AbiTypes snapshots the runtime type descriptors materialized by this
// Program without retaining any LLVM-owned values.
func (p Program) AbiTypes() []AbiTypeInfo {
	if len(p.abiSymbol) == 0 {
		return nil
	}
	names := make([]string, 0, len(p.abiSymbol))
	for name := range p.abiSymbol {
		names = append(names, name)
	}
	sort.Strings(names)
	ret := make([]AbiTypeInfo, 0, len(names))
	for _, name := range names {
		sym := p.abiSymbol[name]
		ret = append(ret, AbiTypeInfo{Name: name, Raw: sym.Raw, PublicFunc: sym.PublicFunc})
	}
	return ret
}

// RegisterAbiTypes declares runtime type descriptors owned by other Programs.
// It records only Go type identity and target-local LLVM types; descriptor
// definitions remain in the package modules that materialized them.
func (p Package) RegisterAbiTypes(infos []AbiTypeInfo) {
	builder := &aBuilder{Prog: p.Prog, Pkg: p}
	for _, info := range infos {
		if info.Raw == nil {
			continue
		}
		if _, ok := p.Prog.abiSymbol[info.Name]; ok {
			continue
		}

		t := info.Raw
		mset := abiUncommonMethodSet(t)
		methods := builder.abiInterfaceMethods(mset)
		rt := p.Prog.rtNamedABIEx(t, info.PublicFunc)
		typ := p.Prog.abiDescriptorType(rt, p.Prog.publicReflectFuncEx(t, info.PublicFunc), mset != nil, len(methods))
		p.Prog.abiSymbol[info.Name] = &AbiSymbol{
			Name:       info.Name,
			PkgPath:    p.Path(),
			Raw:        t,
			PublicFunc: info.PublicFunc,
			Typ:        p.Prog.Type(types.NewPointer(typ), GoDecl),
			MSet:       mset,
		}
	}
}

func (p Package) getAbiTypesFor(name string, filter func(sym *AbiSymbol) bool) Expr {
	prog := p.Prog
	var names []string
	if filter == nil {
		names = make([]string, 0, len(prog.abiSymbol))
		for k := range prog.abiSymbol {
			names = append(names, k)
		}
	} else {
		names = make([]string, 0, len(prog.abiSymbol))
		for k, sym := range prog.abiSymbol {
			if filter(sym) {
				names = append(names, k)
			}
		}
	}
	sort.Strings(names)
	fields := make([]llvm.Value, len(names))
	for i, name := range names {
		g := p.doNewVar(name, prog.abiSymbol[name].Typ)
		g.impl.SetLinkage(llvm.ExternalLinkage)
		g.impl.SetGlobalConstant(true)
		ptr := Expr{llvm.ConstGEP(g.impl.GlobalValueType(), g.impl, []llvm.Value{
			llvm.ConstInt(prog.Int32().ll, 0, false),
			llvm.ConstInt(prog.Int32().ll, 0, false),
		}), prog.AbiTypePtr()}
		fields[i] = ptr.impl
	}
	ft := prog.AbiTypePtr()
	atyp := prog.rawType(types.NewArray(ft.RawType(), int64(len(names))))
	for i, field := range fields {
		fields[i] = prog.toStorageConstant(ft, field)
	}
	data := Expr{llvm.ConstArray(prog.storageType(ft), fields), atyp}
	array := p.doNewVar(name+"$array", prog.Pointer(atyp))
	array.Init(data)
	array.impl.SetGlobalConstant(true)
	size := uint64(len(names))
	typ := prog.Slice(prog.AbiTypePtr())
	g := p.doNewVar(name+"$slice", prog.Pointer(typ))
	g.impl.SetInitializer(prog.constStructValueAs(typ, g.impl.GlobalValueType(), []llvm.Value{
		array.impl,
		prog.IntVal(size, prog.Int()).impl,
		prog.IntVal(size, prog.Int()).impl,
	}))
	g.impl.SetGlobalConstant(true)
	return g.Expr
}

func (p Package) getAbiTypes(name string) Expr {
	return p.getAbiTypesFor(name, nil)
}

func (p Package) InitAbiTypesFor(fname string, filter func(sym *AbiSymbol) bool) Function {
	if len(p.Prog.abiSymbol) == 0 {
		return nil
	}
	prog := p.Prog
	initFn := p.NewFunc(fname, NoArgsNoRet, CDecl)
	b := initFn.MakeBody(1)
	g := p.NewVarEx(PkgRuntime+".typelist", prog.Pointer(prog.Slice(prog.AbiTypePtr())))
	b.Store(g.Expr, b.Load(p.getAbiTypesFor(fname, filter)))
	b.Return()
	return initFn
}

func (p Package) InitAbiTypes(fname string) Function {
	return p.InitAbiTypesFor(fname, nil)
}

// -----------------------------------------------------------------------------

// Keep the descriptor selector and its audited literal domain in one place.
func (p Program) rtNamedABI(t types.Type) *types.Named {
	return p.rtNamedABIEx(t, false)
}

func (p Program) rtNamedABIEx(t types.Type, publicFunc bool) *types.Named {
	if p.namedClosureSignature(t) != nil {
		return p.rtNamed("namedclosuretype")
	}
	return p.rtNamed(RuntimeSymbol(p.abi.RuntimeNameEx(t, publicFunc),
		"_type", "ptrtype", "slicetype", "functype", "interfacetype", "structtype",
		"maptype", "arraytype", "chantype",
	))
}

func (p Program) namedClosureSignature(t types.Type) *types.Signature {
	named, ok := types.Unalias(t).(*types.Named)
	if ok {
		if sig, ok := named.Underlying().(*types.Signature); ok && p.abi.IsClosureType(named, false) {
			return sig
		}
	}
	return nil
}

// abiDescriptorType selects the runtime layout shared by definitions and imported declarations.
func (p Program) abiDescriptorType(rt *types.Named, public *types.Signature, hasUncommon bool, methodCount int) types.Type {
	if hasUncommon {
		return types.NewStruct([]*types.Var{
			types.NewVar(token.NoPos, nil, "T", rt),
			types.NewVar(token.NoPos, nil, "U", p.rtNamed("uncommonType")),
			types.NewVar(token.NoPos, nil, "M", types.NewArray(p.rtNamed("Method"), int64(methodCount))),
		}, nil)
	}
	if public != nil {
		return p.rtNamed("qualifiedFuncType")
	}
	return rt
}

// publicReflectFunc returns a source signature only when its ABI descriptor
// differs from the signature obtained by expanding Go function aliases.
func (p Program) publicReflectFunc(t types.Type) *types.Signature {
	return p.publicReflectFuncEx(t, true)
}

func (p Program) publicReflectFuncEx(t types.Type, publicFunc bool) *types.Signature {
	if p.abi.IsClosureType(t, publicFunc) {
		return nil
	}
	sig, ok := types.Unalias(t).(*types.Signature)
	if !ok {
		return nil
	}
	public := p.publicReflectSignature(sig)
	if public != sig {
		return public
	}
	if alias, ok := t.(*types.Alias); ok && p.nativeFuncAliasABI(alias) != "" {
		if public.CallConv() != types.Go {
			return public.WithCallConv(types.Go)
		}
		return public
	}
	return nil
}

func (p Program) publicReflectSignature(sig *types.Signature) *types.Signature {
	if !p.typeCtx.HasNativeMetadata() {
		return sig
	}
	project := func(t *types.Tuple) *types.Tuple {
		var vars []*types.Var
		for i := 0; i < t.Len(); i++ {
			v := t.At(i)
			if public := p.publicReflectFunc(v.Type()); public != nil {
				if vars == nil {
					vars = make([]*types.Var, t.Len())
					for j := range vars {
						vars[j] = t.At(j)
					}
				}
				vars[i] = types.NewParam(v.Pos(), v.Pkg(), v.Name(), public)
			}
		}
		if vars != nil {
			return types.NewTuple(vars...)
		}
		return t
	}
	in, out := project(sig.Params()), project(sig.Results())
	if in == sig.Params() && out == sig.Results() {
		return sig
	}
	return types.NewSignatureType(nil, nil, nil, in, out, sig.Variadic())
}
