/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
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

package exportdata_test

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/exportdata"
	"github.com/xgo-dev/llgo/types"
)

func TestExportDataV3RoundTripLLGoMetadata(t *testing.T) {
	const src = `package extpkg

const LLGoPackage = "py.numpy"

//llgo:skip SkipA SkipB
type marker int

//llgo:link CAdd C.add
//go:noinline
//go:noescape
//go:uintptrescapes
//go:nosplit
func CAdd(a, b int32) int32

//go:wasmimport env host_log
func HostLog(ptr, n int32)

//go:wasmexport exported_step
func Step() {}

//llgo:env
func EnvFunc() {}

//export my_c_export
func my_c_export() {}

type Handle struct{}

//go:nointerface
//llgo:link (*Handle).Close C.handle_close
//llgo:env
func (*Handle) Close()

//llgointernal:tls
//llgo:link GlobalSlot C.global_slot
var GlobalSlot uintptr

//llgointernal:gls
var RoutineSlot uintptr
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "extpkg.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	pkg, err := (&types.Config{}).Check("example.com/extpkg", fset, []*ast.File{file}, nil)
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	pkg.SetSkipAll(true)

	var buf bytes.Buffer
	if err := exportdata.Write(&buf, fset, pkg); err != nil {
		t.Fatalf("Write: %v", err)
	}

	imports := make(map[string]*types.Package)
	got, err := exportdata.Read(bytes.NewReader(buf.Bytes()), token.NewFileSet(), imports, pkg.Path())
	if err != nil {
		t.Fatalf("Read: %v", err)
	}

	if got.Kind() != directive.PkgPyModule || got.KindParam() != "numpy" || !got.SkipAll() {
		t.Fatalf("pkg metadata = (Kind=%v, Param=%q, SkipAll=%v)", got.Kind(), got.KindParam(), got.SkipAll())
	}
	if !got.Skipped("SkipA") || !got.Skipped("SkipB") || got.Skipped("Other") {
		t.Fatalf("pkg skips = %v", got.SkipNames())
	}

	cAdd := got.Scope().Lookup("CAdd").(*types.Func)
	if cAdd.LinkName() != "C.add" || !cAdd.NoInline() || !cAdd.NoEscape() || !cAdd.UintptrEscapes() || !cAdd.NoSplit() {
		t.Fatalf("CAdd = (LinkName=%q NoInline=%v NoEscape=%v UintptrEscapes=%v NoSplit=%v)",
			cAdd.LinkName(), cAdd.NoInline(), cAdd.NoEscape(), cAdd.UintptrEscapes(), cAdd.NoSplit())
	}

	hostLog := got.Scope().Lookup("HostLog").(*types.Func)
	if wi := hostLog.WasmImport(); wi == nil || wi.Module != "env" || wi.Name != "host_log" {
		t.Fatalf("HostLog.WasmImport() = %+v", wi)
	}

	step := got.Scope().Lookup("Step").(*types.Func)
	if step.WasmExport() != "exported_step" {
		t.Fatalf("Step.WasmExport() = %q", step.WasmExport())
	}

	envFn := got.Scope().Lookup("EnvFunc").(*types.Func)
	if !envFn.HasClosureEnv() {
		t.Fatal("EnvFunc.HasClosureEnv() = false after round-trip")
	}

	expFn := got.Scope().Lookup("my_c_export").(*types.Func)
	if expFn.ExportName() != "my_c_export" || expFn.LinkName() != "my_c_export" {
		t.Fatalf("my_c_export = (Export=%q Link=%q)", expFn.ExportName(), expFn.LinkName())
	}

	handle := got.Scope().Lookup("Handle").(*types.TypeName).Type().(*types.Named)
	if handle.NumMethods() != 1 {
		t.Fatalf("Handle.NumMethods() = %d, want 1", handle.NumMethods())
	}
	closeM := handle.Method(0)
	if !closeM.NoInterface() || closeM.LinkName() != "C.handle_close" || !closeM.HasClosureEnv() {
		t.Fatalf("Handle.Close = (NoInterface=%v Link=%q HasClosureEnv=%v)",
			closeM.NoInterface(), closeM.LinkName(), closeM.HasClosureEnv())
	}

	gSlot := got.Scope().Lookup("GlobalSlot").(*types.Var)
	if gSlot.Locality() != directive.LocalityThread || gSlot.LinkName() != "C.global_slot" {
		t.Fatalf("GlobalSlot = (Locality=%v Link=%q)", gSlot.Locality(), gSlot.LinkName())
	}
	rSlot := got.Scope().Lookup("RoutineSlot").(*types.Var)
	if rSlot.Locality() != directive.LocalityGoroutine {
		t.Fatalf("RoutineSlot.Locality() = %v", rSlot.Locality())
	}
}

func TestExportDataRejectsLegacyVersions(t *testing.T) {
	// Real header format: 6-byte magic "LLGOEX" + 1-byte kind (1=package) +
	// 4-byte little-endian uint32 version + minimal string table count (0).
	for _, ver := range []byte{2, 3} {
		payload := []byte{'L', 'L', 'G', 'O', 'E', 'X', 1, ver, 0, 0, 0, 0}
		if _, err := exportdata.Read(bytes.NewReader(payload), token.NewFileSet(), map[string]*types.Package{}, "p"); err == nil {
			t.Fatalf("expected legacy v%d payload to be rejected", ver)
		}
	}
}

func TestExportDataV3RoundTripSIMDAndNativeTypes(t *testing.T) {
	pkg := types.NewPackage("example.com/native", "native")

	// SIMD vector and mask types.
	vecT := types.NewSIMDVec(types.Typ[types.Float32], 4, false)
	maskT := types.NewSIMDVec(types.Typ[types.Int32], 4, true)
	pkg.Scope().Insert(types.NewVar(token.NoPos, pkg, "Vec", vecT))
	pkg.Scope().Insert(types.NewVar(token.NoPos, pkg, "Mask", maskT))

	// //llgo:cdecl named struct with nativeLayout=true.
	cbSig := types.NewSignatureWithCallConv(nil, nil, nil, false, types.CDecl)
	st := types.NewStruct([]*types.Var{
		types.NewField(token.NoPos, pkg, "cb", cbSig, false),
	}, nil)
	st.SetNativeLayout(true)
	cStructName := types.NewTypeName(token.NoPos, pkg, "CStruct", nil)
	cStruct := types.NewNamed(cStructName, st, nil)
	cStruct.SetCallConv(types.CDecl)
	pkg.Scope().Insert(cStructName)

	// //llgo:cdecl alias.
	aliasName := types.NewTypeName(token.NoPos, pkg, "CCallback", nil)
	cAlias := types.NewAlias(aliasName, types.NewSignatureType(nil, nil, nil, nil, nil, false))
	cAlias.SetCallConv(types.CDecl)
	pkg.Scope().Insert(aliasName)
	pkg.MarkComplete()

	var buf bytes.Buffer
	if err := exportdata.Write(&buf, token.NewFileSet(), pkg); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got, err := exportdata.Read(bytes.NewReader(buf.Bytes()), token.NewFileSet(), map[string]*types.Package{}, pkg.Path())
	if err != nil {
		t.Fatalf("Read: %v", err)
	}

	gotVec, ok := got.Scope().Lookup("Vec").Type().(*types.SIMDVec)
	if !ok || gotVec.IsMask() || gotVec.Len() != 4 || gotVec.Elem().Kind() != types.Float32 {
		t.Fatalf("Vec = %T (%v), want non-mask 4xfloat32 SIMDVec", got.Scope().Lookup("Vec").Type(), got.Scope().Lookup("Vec").Type())
	}
	gotMask, ok := got.Scope().Lookup("Mask").Type().(*types.SIMDVec)
	if !ok || !gotMask.IsMask() || gotMask.Len() != 4 || gotMask.Elem().Kind() != types.Int32 {
		t.Fatalf("Mask = %T (%v), want mask 4xint32 SIMDVec", got.Scope().Lookup("Mask").Type(), got.Scope().Lookup("Mask").Type())
	}

	gotStruct := got.Scope().Lookup("CStruct").(*types.TypeName).Type().(*types.Named)
	if gotStruct.CallConv() != types.CDecl {
		t.Fatalf("CStruct.CallConv() = %v, want CDecl", gotStruct.CallConv())
	}
	gotUnder, ok := gotStruct.Underlying().(*types.Struct)
	if !ok || !gotUnder.NativeLayout() {
		t.Fatalf("CStruct underlying = %T (NativeLayout=%v), want Struct with NativeLayout=true", gotStruct.Underlying(), ok && gotUnder.NativeLayout())
	}

	gotAlias, ok := got.Scope().Lookup("CCallback").(*types.TypeName).Type().(*types.Alias)
	if !ok || gotAlias.CallConv() != types.CDecl {
		t.Fatalf("CCallback = %T (CallConv=%v), want Alias with CDecl", got.Scope().Lookup("CCallback").Type(), gotAlias.CallConv())
	}
	if sig, ok := gotAlias.Rhs().(*types.Signature); !ok || sig.CallConv() != types.CDecl {
		t.Fatalf("CCallback.Rhs() = %T (%v), want CDecl signature", gotAlias.Rhs(), gotAlias.Rhs())
	}
}

// Each package contains just one vector so its marker is first encountered
// through that vector, regardless of the lane type or mask naming convention.
func TestNamedSIMDExportOrder(t *testing.T) {
	for _, width := range []int{128, 256, 512} {
		for _, elem := range []types.BasicKind{
			types.Float32, types.Float64, types.Int8, types.Int16, types.Int32, types.Int64,
			types.Uint8, types.Uint16, types.Uint32, types.Uint64,
		} {
			basic := types.Typ[elem]
			bits := int(types.SizesFor("llgo", "amd64").Sizeof(basic)) * 8
			lanes := width / bits
			prefix := strings.ToUpper(basic.Name()[:1]) + basic.Name()[1:]
			names := []string{fmt.Sprintf("%sx%d", prefix, lanes)}
			if basic.Info()&types.IsInteger != 0 && basic.Info()&types.IsUnsigned == 0 {
				names = append(names, fmt.Sprintf("Mask%dx%d", bits, lanes))
			}
			for _, name := range names {
				t.Run(name, func(t *testing.T) {
					fset := token.NewFileSet()
					src := fmt.Sprintf("package archsimd\ntype %s struct { tag v%d; vals [%d]%s }\ntype v%d struct { _ [0]func() }", name, width, lanes, basic.Name(), width)
					file, err := parser.ParseFile(fset, "simd.go", src, 0)
					if err != nil {
						t.Fatal(err)
					}
					pkg, err := new(types.Config).Check("simd/archsimd", fset, []*ast.File{file}, nil)
					if err != nil {
						t.Fatal(err)
					}
					var buf bytes.Buffer
					if err := exportdata.Write(&buf, fset, pkg); err != nil {
						t.Fatal(err)
					}
					got, err := exportdata.Read(&buf, token.NewFileSet(), nil, pkg.Path())
					if err != nil {
						t.Fatal(err)
					}
					vec := got.Scope().Lookup(name).Type().SIMDVec()
					if vec == nil || vec.Elem().Kind() != elem || vec.Len() != lanes || vec.IsMask() != strings.HasPrefix(name, "Mask") {
						t.Fatalf("%s decoded as %v", name, vec)
					}
				})
			}
		}
	}
}

func TestImportedSIMDMarkerCompletion(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "archsimd.go", `package archsimd
type Float32x4 struct { tag v128; vals [4]float32 }
type Float32x8 struct { tag v256; vals [8]float32 }
type v128 struct { _ [0]func() }
type v256 struct { x int64 }
`, 0)
	if err != nil {
		t.Fatal(err)
	}
	dep, err := new(types.Config).Check("simd/archsimd", fset, []*ast.File{file}, nil)
	if err != nil {
		t.Fatal(err)
	}
	pkg := types.NewPackage("app", "app")
	pkg.SetImports([]*types.Package{dep})
	for _, name := range []string{"Float32x4", "Float32x8"} {
		pkg.Scope().Insert(types.NewVar(token.NoPos, pkg, name, dep.Scope().Lookup(name).Type()))
	}
	pkg.MarkComplete()
	var buf bytes.Buffer
	if err := exportdata.Write(&buf, fset, pkg); err != nil {
		t.Fatal(err)
	}
	got, err := exportdata.Read(&buf, token.NewFileSet(), nil, pkg.Path())
	if err != nil {
		t.Fatal(err)
	}
	if vec := got.Scope().Lookup("Float32x4").Type().SIMDVec(); vec == nil || vec.BitWidth() != 128 {
		t.Fatalf("imported Float32x4 decoded as %v", vec)
	}
	if vec := got.Scope().Lookup("Float32x8").Type().SIMDVec(); vec != nil {
		t.Fatalf("nonzero v256 marker accepted as %v", vec)
	}
}

func TestExportDataV3RoundTripUnnamedInterfaceMethod(t *testing.T) {
	const src = `package ifacepkg

func Use(x interface{ Read([]byte) (int, error) }) int { return 0 }
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "ifacepkg.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	pkg, err := (&types.Config{}).Check("example.com/ifacepkg", fset, []*ast.File{file}, nil)
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	var buf bytes.Buffer
	if err := exportdata.Write(&buf, fset, pkg); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got, err := exportdata.Read(bytes.NewReader(buf.Bytes()), token.NewFileSet(), map[string]*types.Package{}, pkg.Path())
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	fn := got.Scope().Lookup("Use").(*types.Func)
	iface := fn.Signature().Params().At(0).Type().(*types.Interface)
	if iface.NumMethods() != 1 || iface.Method(0).Name() != "Read" {
		t.Fatalf("decoded unnamed interface = %v", iface)
	}
}

func TestExportDataMultiPackageToGoIdentity(t *testing.T) {
	const srcA = `package pkga

type Object struct {
	v int
}

func New() *Object { return &Object{} }
`
	const srcB = `package pkgb

import "example.com/pkga"

func Sqrt(x *pkga.Object) *pkga.Object { return x }
`
	const srcMain = `package main

import (
	"example.com/pkga"
	"example.com/pkgb"
)

func Use() *pkga.Object {
	return pkgb.Sqrt(pkga.New())
}
`
	fset := token.NewFileSet()
	parse := func(name, src string) *ast.File {
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	fileA := parse("a.go", srcA)
	pkgA, err := (&types.Config{}).Check("example.com/pkga", fset, []*ast.File{fileA}, nil)
	if err != nil {
		t.Fatalf("check pkga: %v", err)
	}
	fileB := parse("b.go", srcB)
	pkgB, err := (&types.Config{
		Importer: mapImporter{"example.com/pkga": pkgA},
	}).Check("example.com/pkgb", fset, []*ast.File{fileB}, nil)
	if err != nil {
		t.Fatalf("check pkgb: %v", err)
	}

	var bufA, bufB bytes.Buffer
	if err := exportdata.Write(&bufA, fset, pkgA); err != nil {
		t.Fatalf("write pkga: %v", err)
	}
	if err := exportdata.Write(&bufB, fset, pkgB); err != nil {
		t.Fatalf("write pkgb: %v", err)
	}

	// Decode both packages into a fresh imports map (both have goPkg == nil)
	// and check main in both import orders against a shared *types.Context.
	for _, tc := range []struct {
		name       string
		decodeA1st bool
	}{
		{"A_then_B", true},
		{"B_then_A", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			imports := make(map[string]*types.Package)
			var decA, decB *types.Package
			var err error
			if tc.decodeA1st {
				decA, err = exportdata.Read(bytes.NewReader(bufA.Bytes()), fset, imports, "example.com/pkga")
				if err != nil {
					t.Fatalf("read pkga: %v", err)
				}
				decB, err = exportdata.Read(bytes.NewReader(bufB.Bytes()), fset, imports, "example.com/pkgb")
				if err != nil {
					t.Fatalf("read pkgb: %v", err)
				}
			} else {
				decB, err = exportdata.Read(bytes.NewReader(bufB.Bytes()), fset, imports, "example.com/pkgb")
				if err != nil {
					t.Fatalf("read pkgb: %v", err)
				}
				decA, err = exportdata.Read(bytes.NewReader(bufA.Bytes()), fset, imports, "example.com/pkga")
				if err != nil {
					t.Fatalf("read pkga: %v", err)
				}
			}
			ctx := types.NewContext()
			fileMain := parse("main.go", srcMain)
			_, err = (&types.Config{
				Context: ctx,
				Importer: mapImporter{
					"example.com/pkga": decA,
					"example.com/pkgb": decB,
				},
			}).Check("main", fset, []*ast.File{fileMain}, nil)
			if err != nil {
				t.Fatalf("check main with decoded pkga + pkgb failed: %v", err)
			}
		})
	}
}

type mapImporter map[string]*types.Package

func (m mapImporter) Import(path string) (*types.Package, error) {
	if pkg, ok := m[path]; ok {
		return pkg, nil
	}
	return nil, types.Error{Msg: "missing package " + path}
}
