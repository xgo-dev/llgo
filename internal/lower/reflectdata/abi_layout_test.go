package reflectdata_test

import (
	"encoding/binary"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
)

type gorootABIImporter struct {
	goroot string
	sizes  gotypes.Sizes
	cache  map[string]*gotypes.Package
}

func (imp *gorootABIImporter) Import(path string) (*gotypes.Package, error) {
	if path == "unsafe" {
		return gotypes.Unsafe, nil
	}
	if pkg, ok := imp.cache[path]; ok {
		return pkg, nil
	}
	if path == "internal/goarch" {
		// Provide minimal stub constants matching imp.sizes.
		ptrSize := imp.sizes.Sizeof(gotypes.Typ[gotypes.Uintptr])
		src := fmt.Sprintf("package goarch\nconst PtrSize = %d\nconst BigEndian = false\n", ptrSize)
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "goarch.go", src, 0)
		if err != nil {
			return nil, err
		}
		conf := gotypes.Config{Sizes: imp.sizes, Importer: imp}
		pkg, err := conf.Check(path, fset, []*ast.File{f}, nil)
		if err != nil {
			return nil, err
		}
		imp.cache[path] = pkg
		return pkg, nil
	}
	return nil, fmt.Errorf("unexpected import %q", path)
}

func loadHostGOROOTABIPackage(t *testing.T, wordSize int64) (*gotypes.Package, gotypes.Sizes) {
	t.Helper()
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("runtime.GOROOT() is empty")
	}
	abiDir := filepath.Join(goroot, "src", "internal", "abi")
	entries, err := os.ReadDir(abiDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", abiDir, err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		// Keep architecture-independent abi struct definitions (type.go, map*.go, iface.go, escape.go, compiletype.go).
		switch {
		case name == "type.go", name == "iface.go", name == "escape.go", name == "compiletype.go",
			strings.HasPrefix(name, "map"):
			src, rerr := os.ReadFile(filepath.Join(abiDir, name))
			if rerr != nil {
				t.Fatalf("read %s: %v", name, rerr)
			}
			f, perr := parser.ParseFile(fset, name, src, 0)
			if perr != nil {
				t.Fatalf("parse %s: %v", name, perr)
			}
			files = append(files, f)
		}
	}
	arch := "amd64"
	if wordSize == 4 {
		arch = "386"
	}
	sizes := gotypes.SizesFor("gc", arch)
	imp := &gorootABIImporter{goroot: goroot, sizes: sizes, cache: make(map[string]*gotypes.Package)}
	conf := gotypes.Config{Sizes: sizes, Importer: imp}
	pkg, err := conf.Check("internal/abi", fset, files, nil)
	if err != nil {
		t.Fatalf("typecheck host GOROOT internal/abi (ws=%d): %v", wordSize, err)
	}
	return pkg, sizes
}

func fieldOffsetsOf(t *testing.T, pkg *gotypes.Package, sizes gotypes.Sizes, typeName string) (int64, map[string]int64) {
	t.Helper()
	obj := pkg.Scope().Lookup(typeName)
	if obj == nil {
		t.Fatalf("host internal/abi missing type %q", typeName)
	}
	st, ok := obj.Type().Underlying().(*gotypes.Struct)
	if !ok {
		t.Fatalf("host internal/abi.%s is not a struct", typeName)
	}
	fields := make([]*gotypes.Var, st.NumFields())
	for i := range fields {
		fields[i] = st.Field(i)
	}
	offs := sizes.Offsetsof(fields)
	m := make(map[string]int64, len(fields))
	for i, f := range fields {
		m[f.Name()] = offs[i]
	}
	return sizes.Sizeof(st), m
}

// TestReflectdataABIOffsetsMatchHostGOROOT verifies that every field offset and
// struct size emitted by internal/reflectdata matches host GOROOT internal/abi
// (abi.Type, abi.MapType, abi.PtrType, abi.SliceType, abi.ArrayType,
// abi.ChanType, abi.FuncType, abi.StructType, abi.InterfaceType,
// abi.UncommonType, abi.Method, abi.Imethod, abi.ITab) on BOTH 64-bit (ws=8)
// and 32-bit (ws=4).
func TestReflectdataABIOffsetsMatchHostGOROOT(t *testing.T) {
	for _, ws := range []int64{8, 4} {
		t.Run(fmt.Sprintf("ws%d", ws), func(t *testing.T) {
			abiPkg, sizes := loadHostGOROOTABIPackage(t, ws)

			typeSz, typeOffs := fieldOffsetsOf(t, abiPkg, sizes, "Type")
			wantTypeSz := int64(48)
			if ws == 4 {
				wantTypeSz = 32
			}
			if typeSz != wantTypeSz {
				t.Fatalf("host abi.Type size = %d, want %d", typeSz, wantTypeSz)
			}

			mapTypeName := "MapType"
			if abiPkg.Scope().Lookup(mapTypeName) == nil {
				mapTypeName = "SwissMapType"
			}
			mapSz, mapOffs := fieldOffsetsOf(t, abiPkg, sizes, mapTypeName)
			ptrSz, ptrOffs := fieldOffsetsOf(t, abiPkg, sizes, "PtrType")
			sliceSz, sliceOffs := fieldOffsetsOf(t, abiPkg, sizes, "SliceType")
			arrSz, arrOffs := fieldOffsetsOf(t, abiPkg, sizes, "ArrayType")
			chanSz, chanOffs := fieldOffsetsOf(t, abiPkg, sizes, "ChanType")
			funcSz, funcOffs := fieldOffsetsOf(t, abiPkg, sizes, "FuncType")
			structSz, structOffs := fieldOffsetsOf(t, abiPkg, sizes, "StructType")
			ifaceSz, ifaceOffs := fieldOffsetsOf(t, abiPkg, sizes, "InterfaceType")
			uncommonSz, uncommonOffs := fieldOffsetsOf(t, abiPkg, sizes, "UncommonType")
			methodSz, methodOffs := fieldOffsetsOf(t, abiPkg, sizes, "Method")
			imethodSz, imethodOffs := fieldOffsetsOf(t, abiPkg, sizes, "Imethod")
			_, itabOffs := fieldOffsetsOf(t, abiPkg, sizes, "ITab")

			pkg := goir.NewPackage("example.com/abicheck", ws, ws)
			i64 := pkg.AddBasicType(goir.TypeInt64)
			strT := pkg.AddBasicType(goir.TypeString)
			ptrI64 := pkg.AddPointerType(i64)
			sliceI64 := pkg.AddSliceType(i64)
			arrI64 := pkg.AddArrayType(i64, 5)
			chanI64 := pkg.AddChanType(i64, 3) // BothDir
			mapStrI64 := pkg.AddMapType(strT, i64)
			fnSig := pkg.AddFuncType([]goir.TypeID{i64, sliceI64}, []goir.TypeID{strT}, directive.CallConvGo, true)
			stID := pkg.AddStructType("example.com/abicheck.Rec", []goir.FieldDesc{
				{Name: "Key", TypeID: strT, Tag: `json:"k"`},
				{Name: "Val", TypeID: i64},
			})
			mSig := pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)
			ifaceID := pkg.AddInterfaceType("example.com/abicheck.Getter", []goir.MethodDesc{
				{Name: "Get", SigID: mSig},
			})
			recGetSig := pkg.AddFuncType([]goir.TypeID{stID}, []goir.TypeID{i64}, directive.CallConvGo, false)
			pkg.NewFunc("(example.com/abicheck.Rec).Get", recGetSig)
			pkg.Freeze()

			cgu := lir.NewCGU("example.com/abicheck", ws)
			if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{}); err != nil {
				t.Fatalf("Lower: %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("Verify: %v", err)
			}

			// 1. Verify abi.Type header fields on i64 (has PtrToThis = *int64).
			i64G := findGlobal(cgu, reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(i64)))
			if i64G == nil {
				t.Fatal("missing int64 RTTI descriptor")
			}
			if got := readWord(i64G.Data, typeOffs["Size_"], ws); got != 8 {
				t.Fatalf("int64 Size_ = %d, want 8", got)
			}
			if got := readWord(i64G.Data, typeOffs["PtrBytes"], ws); got != 0 {
				t.Fatalf("int64 PtrBytes = %d, want 0", got)
			}
			if got := i64G.Data[typeOffs["Align_"]]; got != uint8(ws) {
				t.Fatalf("int64 Align_ = %d, want %d", got, ws)
			}
			if got := i64G.Data[typeOffs["Kind_"]] & 0x1F; got != 6 {
				t.Fatalf("int64 Kind_ = %d, want 6 (Int64)", got)
			}
			wantEqVal := reflectdata.EqValSymbol(pkg.PkgPath(), pkg.Type(i64))
			if got := relocTargetAt(i64G, typeOffs["Equal"]); got != wantEqVal {
				t.Fatalf("int64 Equal reloc at %d = %q, want %q", typeOffs["Equal"], got, wantEqVal)
			}
			strOff := int32(binary.LittleEndian.Uint32(i64G.Data[typeOffs["Str"] : typeOffs["Str"]+4]))
			if name, _ := decodeABINameAt(i64G.Data, strOff); name != "int64" {
				t.Fatalf("int64 Str decoded = %q, want int64", name)
			}
			ptrToThisOff := int32(binary.LittleEndian.Uint32(i64G.Data[typeOffs["PtrToThis"] : typeOffs["PtrToThis"]+4]))
			if got := resolveIndirTarget(i64G, ptrToThisOff); got != reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(ptrI64)) {
				t.Fatalf("int64 PtrToThis = %q, want *int64", got)
			}

			// 2. Verify abi.MapType exact field offsets against host GOROOT internal/abi.MapType.
			mapSym := reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(mapStrI64))
			mapG := findGlobal(cgu, mapSym)
			if mapG == nil || int64(len(mapG.Data)) < mapSz {
				t.Fatalf("map descriptor missing or too small: len=%d < %d", len(mapG.Data), mapSz)
			}
			if got := relocTargetAt(mapG, mapOffs["Key"]); got != reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(strT)) {
				t.Fatalf("MapType.Key at %d = %q, want string", mapOffs["Key"], got)
			}
			if got := relocTargetAt(mapG, mapOffs["Elem"]); got != reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(i64)) {
				t.Fatalf("MapType.Elem at %d = %q, want int64", mapOffs["Elem"], got)
			}
			if got := relocTargetAt(mapG, mapOffs["Group"]); got != mapSym+"$group" {
				t.Fatalf("MapType.Group at %d = %q, want %q", mapOffs["Group"], got, mapSym+"$group")
			}
			wantStrHashVal := reflectdata.HashValSymbol(pkg.PkgPath(), pkg.Type(strT))
			if got := relocTargetAt(mapG, mapOffs["Hasher"]); got != wantStrHashVal {
				t.Fatalf("MapType.Hasher at %d = %q, want %q", mapOffs["Hasher"], got, wantStrHashVal)
			}
			hashValG := findGlobal(cgu, wantStrHashVal)
			if hashValG == nil || !hasReloc(hashValG, 0, reflectdata.HashSymbol(pkg.PkgPath(), pkg.Type(strT))) {
				t.Fatalf("MapType.Hasher *funcval %q does not relocate offset 0 to %q", wantStrHashVal, reflectdata.HashSymbol(pkg.PkgPath(), pkg.Type(strT)))
			}

			wantSlotSz := 2*ws + 8 // string(2*ws) + int64(8)
			wantElemOff := 2 * ws
			wantGroupSz := 8 + 8*wantSlotSz
			if got := int64(readWord(mapG.Data, mapOffs["GroupSize"], ws)); got != wantGroupSz {
				t.Fatalf("MapType.GroupSize at %d = %d, want %d", mapOffs["GroupSize"], got, wantGroupSz)
			}
			if off, ok := mapOffs["KeysOff"]; ok {
				if got := int64(readWord(mapG.Data, off, ws)); got != 8 {
					t.Fatalf("MapType.KeysOff at %d = %d, want 8", off, got)
				}
				if got := int64(readWord(mapG.Data, mapOffs["KeyStride"], ws)); got != wantSlotSz {
					t.Fatalf("MapType.KeyStride at %d = %d, want %d", mapOffs["KeyStride"], got, wantSlotSz)
				}
				if got := int64(readWord(mapG.Data, mapOffs["ElemsOff"], ws)); got != 8+wantElemOff {
					t.Fatalf("MapType.ElemsOff at %d = %d, want %d", mapOffs["ElemsOff"], got, 8+wantElemOff)
				}
				if got := int64(readWord(mapG.Data, mapOffs["ElemStride"], ws)); got != wantSlotSz {
					t.Fatalf("MapType.ElemStride at %d = %d, want %d", mapOffs["ElemStride"], got, wantSlotSz)
				}
			}
			if off, ok := mapOffs["SlotSize"]; ok {
				if got := int64(readWord(mapG.Data, off, ws)); got != wantSlotSz {
					t.Fatalf("MapType.SlotSize at %d = %d, want %d", off, got, wantSlotSz)
				}
			}
			if got := int64(readWord(mapG.Data, mapOffs["ElemOff"], ws)); got != wantElemOff {
				t.Fatalf("MapType.ElemOff at %d = %d, want %d", mapOffs["ElemOff"], got, wantElemOff)
			}
			if got := binary.LittleEndian.Uint32(mapG.Data[mapOffs["Flags"] : mapOffs["Flags"]+4]); got != 1 {
				t.Fatalf("MapType.Flags at %d = %#x, want 0x1 (MapNeedKeyUpdate for string key)", mapOffs["Flags"], got)
			}

			// Verify $group descriptor matches GroupSize and pointer bitmap.
			groupG := findGlobal(cgu, mapSym+"$group")
			if groupG == nil {
				t.Fatal("missing map $group descriptor")
			}
			if got := int64(readWord(groupG.Data, typeOffs["Size_"], ws)); got != wantGroupSz {
				t.Fatalf("$group Size_ = %d, want %d", got, wantGroupSz)
			}
			wantGroupPtrBytes := 8 + 7*wantSlotSz + ws
			if got := int64(readWord(groupG.Data, typeOffs["PtrBytes"], ws)); got != wantGroupPtrBytes {
				t.Fatalf("$group PtrBytes = %d, want %d", got, wantGroupPtrBytes)
			}

			// 3. Verify PtrType, SliceType, ArrayType, ChanType, FuncType, StructType, InterfaceType, UncommonType, ITab.
			ptrG := findGlobal(cgu, reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(ptrI64)))
			if int64(len(ptrG.Data)) < ptrSz || relocTargetAt(ptrG, ptrOffs["Elem"]) != i64G.Sym {
				t.Fatalf("PtrType mismatch: len=%d want>=%d elem=%q", len(ptrG.Data), ptrSz, relocTargetAt(ptrG, ptrOffs["Elem"]))
			}
			sliceG := findGlobal(cgu, reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(sliceI64)))
			if int64(len(sliceG.Data)) < sliceSz || relocTargetAt(sliceG, sliceOffs["Elem"]) != i64G.Sym {
				t.Fatalf("SliceType mismatch: len=%d want>=%d elem=%q", len(sliceG.Data), sliceSz, relocTargetAt(sliceG, sliceOffs["Elem"]))
			}
			arrG := findGlobal(cgu, reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(arrI64)))
			if int64(len(arrG.Data)) < arrSz || relocTargetAt(arrG, arrOffs["Elem"]) != i64G.Sym ||
				relocTargetAt(arrG, arrOffs["Slice"]) != sliceG.Sym || readWord(arrG.Data, arrOffs["Len"], ws) != 5 {
				t.Fatalf("ArrayType mismatch: len=%d elem=%q slice=%q arrLen=%d",
					len(arrG.Data), relocTargetAt(arrG, arrOffs["Elem"]), relocTargetAt(arrG, arrOffs["Slice"]), readWord(arrG.Data, arrOffs["Len"], ws))
			}
			chanG := findGlobal(cgu, reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(chanI64)))
			if int64(len(chanG.Data)) < chanSz || relocTargetAt(chanG, chanOffs["Elem"]) != i64G.Sym ||
				readWord(chanG.Data, chanOffs["Dir"], ws) != 3 {
				t.Fatalf("ChanType mismatch: elem=%q dir=%d", relocTargetAt(chanG, chanOffs["Elem"]), readWord(chanG.Data, chanOffs["Dir"], ws))
			}
			fnG := findGlobal(cgu, reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(fnSig)))
			if int64(len(fnG.Data)) < funcSz+3*ws ||
				binary.LittleEndian.Uint16(fnG.Data[funcOffs["InCount"]:funcOffs["InCount"]+2]) != 2 ||
				binary.LittleEndian.Uint16(fnG.Data[funcOffs["OutCount"]:funcOffs["OutCount"]+2]) != (1|(1<<15)) ||
				relocTargetAt(fnG, funcSz) != i64G.Sym ||
				relocTargetAt(fnG, funcSz+ws) != sliceG.Sym ||
				relocTargetAt(fnG, funcSz+2*ws) != reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(strT)) {
				t.Fatalf("FuncType mismatch: in=%d out=%#x relocs=%+v",
					binary.LittleEndian.Uint16(fnG.Data[funcOffs["InCount"]:funcOffs["InCount"]+2]),
					binary.LittleEndian.Uint16(fnG.Data[funcOffs["OutCount"]:funcOffs["OutCount"]+2]),
					fnG.Relocs)
			}
			stSym := reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(stID))
			stG := findGlobal(cgu, stSym)
			if int64(len(stG.Data)) < structSz+uncommonSz+methodSz ||
				relocTargetAt(stG, structOffs["Fields"]) != stSym+"$fields" ||
				readWord(stG.Data, structOffs["Fields"]+ws, ws) != 2 {
				t.Fatalf("StructType mismatch: relocs=%+v", stG.Relocs)
			}
			// Verify UncommonType + Method offsets on StructType.
			uOff := structSz
			if binary.LittleEndian.Uint16(stG.Data[uOff+uncommonOffs["Mcount"]:uOff+uncommonOffs["Mcount"]+2]) != 1 ||
				binary.LittleEndian.Uint16(stG.Data[uOff+uncommonOffs["Xcount"]:uOff+uncommonOffs["Xcount"]+2]) != 1 {
				t.Fatal("StructType UncommonType Mcount/Xcount != 1")
			}
			moff := int64(binary.LittleEndian.Uint32(stG.Data[uOff+uncommonOffs["Moff"] : uOff+uncommonOffs["Moff"]+4]))
			mBase := uOff + moff
			mNameOff := int32(binary.LittleEndian.Uint32(stG.Data[mBase+methodOffs["Name"] : mBase+methodOffs["Name"]+4]))
			if mn, exp := decodeABINameAt(stG.Data, mNameOff); mn != "Get" || !exp {
				t.Fatalf("Method[0].Name = (%q, %v), want (Get, true)", mn, exp)
			}
			mtypOff := int32(binary.LittleEndian.Uint32(stG.Data[mBase+methodOffs["Mtyp"] : mBase+methodOffs["Mtyp"]+4]))
			if got := resolveIndirTarget(stG, mtypOff); got != reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(mSig)) {
				t.Fatalf("Method[0].Mtyp = %q, want receiverless sig %q", got, reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(mSig)))
			}
			ifnOff := int32(binary.LittleEndian.Uint32(stG.Data[mBase+methodOffs["Ifn"] : mBase+methodOffs["Ifn"]+4]))
			if got := resolveIndirTarget(stG, ifnOff); got != reflectdata.ThunkSymbol("(example.com/abicheck.Rec).Get") {
				t.Fatalf("Method[0].Ifn = %q, want thunk", got)
			}

			// Verify InterfaceType + Imethod + ITab offsets.
			ifaceSym := reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(ifaceID))
			ifaceG := findGlobal(cgu, ifaceSym)
			if int64(len(ifaceG.Data)) < ifaceSz || relocTargetAt(ifaceG, ifaceOffs["Methods"]) != ifaceSym+"$imethods" {
				t.Fatalf("InterfaceType mismatch: relocs=%+v", ifaceG.Relocs)
			}
			imG := findGlobal(cgu, ifaceSym+"$imethods")
			if imG == nil || int64(len(imG.Data)) != imethodSz {
				t.Fatalf("Imethod table mismatch: %+v", imG)
			}
			imNameOff := int32(binary.LittleEndian.Uint32(imG.Data[imethodOffs["Name"] : imethodOffs["Name"]+4]))
			if mn, exp := decodeABINameAt(ifaceG.Data, imNameOff); mn != "Get" || !exp {
				t.Fatalf("Imethod[0].Name = (%q, %v), want (Get, true)", mn, exp)
			}
			imTypOff := int32(binary.LittleEndian.Uint32(imG.Data[imethodOffs["Typ"] : imethodOffs["Typ"]+4]))
			if got := resolveIndirTarget(ifaceG, imTypOff); got != reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(mSig)) {
				t.Fatalf("Imethod[0].Typ = %q, want %q", got, reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(mSig)))
			}
			itabG := findGlobal(cgu, reflectdata.ITabSymbol(pkg.Type(ifaceID), pkg.Type(stID)))
			if itabG == nil ||
				relocTargetAt(itabG, itabOffs["Inter"]) != ifaceSym ||
				relocTargetAt(itabG, itabOffs["Type"]) != stSym ||
				relocTargetAt(itabG, itabOffs["Fun"]) != reflectdata.ThunkSymbol("(example.com/abicheck.Rec).Get") {
				t.Fatalf("ITab mismatch: %+v", itabG)
			}
		})
	}
}

// TestReflectdataMapTypeGo124VsGo127AndEdgeCases tests both Go 1.24-1.26 and
// Go 1.27+ abi.MapType layouts, indirect (>128B) key/elem flags, zero-sized
// map[struct{}]struct{} / map[int64]struct{} group padding, and interface key
// MapHashMightPanic flags.
func TestReflectdataMapTypeGo124VsGo127AndEdgeCases(t *testing.T) {
	for _, tc := range []struct {
		ver         string
		wantMapSz64 int64
		wantFlags64 int64
		wantDirectK bool // Go 1.24-1.25 puts DirectIface in Kind_
	}{
		{"go1.24", 112, 48 + 7*8, true},
		{"go1.25", 112, 48 + 7*8, true},
		{"go1.26", 112, 48 + 7*8, false},
		{"go1.27", 136, 48 + 10*8, false},
	} {
		t.Run(tc.ver, func(t *testing.T) {
			pkg := goir.NewPackage("example.com/maps", 8, 8)
			u8 := pkg.AddBasicType(goir.TypeUint8)
			i64 := pkg.AddBasicType(goir.TypeInt64)
			emptyS := pkg.AddStructType("", nil)
			anyT := pkg.AddInterfaceType("", nil)
			bigKey := pkg.AddArrayType(u8, 160)
			bigElem := pkg.AddArrayType(u8, 200)

			mEmpty := pkg.AddMapType(emptyS, emptyS)
			mSet := pkg.AddMapType(i64, emptyS)
			mAny := pkg.AddMapType(anyT, i64)
			mBig := pkg.AddMapType(bigKey, bigElem)
			pkg.Freeze()

			cgu := lir.NewCGU("example.com/maps", 8)
			if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{GoVersion: tc.ver}); err != nil {
				t.Fatalf("Lower(%s): %v", tc.ver, err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("Verify(%s): %v", tc.ver, err)
			}

			// Verify DirectIface placement (Kind_ on 1.24-1.25 vs TFlag on 1.26+).
			mAnyG := findGlobal(cgu, reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(mAny)))
			if got := (mAnyG.Data[23] & (1 << 5)) != 0; got != tc.wantDirectK {
				t.Fatalf("%s Kind_ DirectIface bit = %v, want %v", tc.ver, got, tc.wantDirectK)
			}
			if got := (mAnyG.Data[20] & (1 << 5)) != 0; got != !tc.wantDirectK {
				t.Fatalf("%s TFlag DirectIface bit = %v, want %v", tc.ver, got, !tc.wantDirectK)
			}
			if int64(len(mAnyG.Data)) < tc.wantMapSz64 {
				t.Fatalf("%s map descriptor len = %d, want >= %d", tc.ver, len(mAnyG.Data), tc.wantMapSz64)
			}

			// map[any]int64: Flags = MapNeedKeyUpdate | MapHashMightPanic = 0x3.
			if flags := binary.LittleEndian.Uint32(mAnyG.Data[tc.wantFlags64 : tc.wantFlags64+4]); flags != 0x3 {
				t.Fatalf("%s map[any]int64 Flags = %#x, want 0x3", tc.ver, flags)
			}

			// map[struct{}]struct{}: GroupSize must be 16 (> 8, trailing zero-size pad!).
			mEmptyG := findGlobal(cgu, reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(mEmpty)))
			if gsz := readWord(mEmptyG.Data, 48+4*8, 8); gsz != 16 {
				t.Fatalf("%s map[struct{}]struct{} GroupSize = %d, want 16", tc.ver, gsz)
			}

			// map[int64]struct{}: slotSize = 16 (trailing zero-size elem pad), GroupSize = 8 + 8*16 = 136.
			mSetG := findGlobal(cgu, reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(mSet)))
			if gsz := readWord(mSetG.Data, 48+4*8, 8); gsz != 136 {
				t.Fatalf("%s map[int64]struct{} GroupSize = %d, want 136", tc.ver, gsz)
			}

			// map[[160]byte][200]byte: IndirectKey | IndirectElem = 0xC, slotSize = 16, GroupSize = 136, PtrBytes = 136.
			mBigSym := reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(mBig))
			mBigG := findGlobal(cgu, mBigSym)
			if flags := binary.LittleEndian.Uint32(mBigG.Data[tc.wantFlags64 : tc.wantFlags64+4]); flags != 0xC {
				t.Fatalf("%s map[[160]byte][200]byte Flags = %#x, want 0xC", tc.ver, flags)
			}
			if gsz := readWord(mBigG.Data, 48+4*8, 8); gsz != 136 {
				t.Fatalf("%s indirect map GroupSize = %d, want 136", tc.ver, gsz)
			}
			mBigGrp := findGlobal(cgu, mBigSym+"$group")
			if pb := readWord(mBigGrp.Data, 8, 8); pb != 136 {
				t.Fatalf("%s indirect map $group PtrBytes = %d, want 136", tc.ver, pb)
			}
		})
	}
}

// TestReflectdataUnnamedComparableTypesEmitFuncValEqHash verifies that unnamed
// comparable types (*T, chan T, unnamed interfaces, scalars) all synthesize
// Eq/Hash functions wrapped in static 1-word *funcval globals.
func TestReflectdataUnnamedComparableTypesEmitFuncValEqHash(t *testing.T) {
	pkg := goir.NewPackage("example.com/unnamed", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	f64 := pkg.AddBasicType(goir.TypeFloat64)
	c128 := pkg.AddBasicType(goir.TypeComplex128)
	strT := pkg.AddBasicType(goir.TypeString)
	ptrI64 := pkg.AddPointerType(i64)
	chanI64 := pkg.AddChanType(i64, 3)
	emptyIface := pkg.AddInterfaceType("", nil)
	pingSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	unnamedIface := pkg.AddInterfaceType("", []goir.MethodDesc{{Name: "Ping", SigID: pingSig}})
	pkg.Freeze()

	cgu := lir.NewCGU("example.com/unnamed", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{}); err != nil {
		t.Fatalf("Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}

	for _, tid := range []goir.TypeID{i64, f64, c128, strT, ptrI64, chanI64, emptyIface, unnamedIface} {
		typ := pkg.Type(tid)
		typeG := findGlobal(cgu, reflectdata.TypeSymbol(pkg.PkgPath(), typ))
		eqSym := reflectdata.EqSymbol(pkg.PkgPath(), typ)
		hashSym := reflectdata.HashSymbol(pkg.PkgPath(), typ)
		eqValSym := reflectdata.EqValSymbol(pkg.PkgPath(), typ)
		hashValSym := reflectdata.HashValSymbol(pkg.PkgPath(), typ)

		if cgu.Func(eqSym) == nil {
			t.Fatalf("unnamed comparable type %s missing %q", typ, eqSym)
		}
		if cgu.Func(hashSym) == nil {
			t.Fatalf("unnamed comparable type %s missing %q", typ, hashSym)
		}
		eqValG := findGlobal(cgu, eqValSym)
		if eqValG == nil || eqValG.Linkage != lir.LinkOnceODR || eqValG.Vis != lir.VisHidden || !eqValG.Const || !hasReloc(eqValG, 0, eqSym) {
			t.Fatalf("unnamed type %s bad Eq *funcval: %+v", typ, eqValG)
		}
		hashValG := findGlobal(cgu, hashValSym)
		if hashValG == nil || hashValG.Linkage != lir.LinkOnceODR || hashValG.Vis != lir.VisHidden || !hashValG.Const || !hasReloc(hashValG, 0, hashSym) {
			t.Fatalf("unnamed type %s bad Hash *funcval: %+v", typ, hashValG)
		}
		if !hasReloc(typeG, 24, eqValSym) {
			t.Fatalf("unnamed type %s Equal reloc at 24 != %q: %+v", typ, eqValSym, typeG.Relocs)
		}
	}
}

// TestReflectdataValueReceiverThunksAllABICases verifies *T -> T wrapper thunks
// across scalar, small struct, zero-size struct, large (>64B byval/sret) struct,
// multi-return, promoted *T method sets, direct-interface MyMap vs *MyMap, and
// cross-package OpMakeIface fallback naming (`(recvKey).Method`).
func TestReflectdataValueReceiverThunksAllABICases(t *testing.T) {
	pkg := goir.NewPackage("example.com/thunks", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	strT := pkg.AddBasicType(goir.TypeString)

	// 1. Scalar value receiver: type Counter int64; func (c Counter) Add(n int64) int64
	counterID := pkg.DeclareNamedType("example.com/thunks.Counter")
	pkg.CompleteBasicType(counterID, goir.TypeInt64)
	addIfaceSig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	adderIface := pkg.AddInterfaceType("example.com/thunks.Adder", []goir.MethodDesc{{Name: "Add", SigID: addIfaceSig}})
	pkg.NewFunc("(example.com/thunks.Counter).Add", pkg.AddFuncType([]goir.TypeID{counterID, i64}, []goir.TypeID{i64}, directive.CallConvGo, false))

	// 2. Zero-size struct receiver: type Empty struct{}; func (e Empty) Tag() int64
	emptyID := pkg.AddStructType("example.com/thunks.Empty", nil)
	tagIfaceSig := pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)
	taggerIface := pkg.AddInterfaceType("example.com/thunks.Tagger", []goir.MethodDesc{{Name: "Tag", SigID: tagIfaceSig}})
	pkg.NewFunc("(example.com/thunks.Empty).Tag", pkg.AddFuncType([]goir.TypeID{emptyID}, []goir.TypeID{i64}, directive.CallConvGo, false))

	// 3. Large (>64B) struct receiver + large arg + large return (ByVal + SRet) AND multi-return.
	arr16 := pkg.AddArrayType(i64, 16) // 128 B > 64 B
	bigID := pkg.AddStructType("example.com/thunks.BigBox", []goir.FieldDesc{{Name: "Data", TypeID: arr16}})
	bigPtr := pkg.AddPointerType(bigID)
	bigOpIfaceSig := pkg.AddFuncType([]goir.TypeID{bigID}, []goir.TypeID{bigID, i64}, directive.CallConvGo, false)
	bigIface := pkg.AddInterfaceType("example.com/thunks.BigOp", []goir.MethodDesc{{Name: "Merge", SigID: bigOpIfaceSig}})
	pkg.NewFunc("(example.com/thunks.BigBox).Merge", pkg.AddFuncType([]goir.TypeID{bigID, bigID}, []goir.TypeID{bigID, i64}, directive.CallConvGo, false))

	// 4. Direct-interface value receiver (MyMap) vs pointer to it (*MyMap).
	myMapID := pkg.DeclareNamedType("example.com/thunks.MyMap")
	pkg.CompleteMapType(myMapID, strT, i64)
	myMapPtr := pkg.AddPointerType(myMapID)
	pkg.NewFunc("(example.com/thunks.MyMap).Tag", pkg.AddFuncType([]goir.TypeID{myMapID}, []goir.TypeID{i64}, directive.CallConvGo, false))

	// 5. Cross-package value-receiver OpMakeIface fallback (imported RemoteVal with NO pkg.Func).
	remoteID := pkg.AddStructType("example.com/dep.RemoteVal", []goir.FieldDesc{{Name: "V", TypeID: i64}})
	boxFnSig := pkg.AddFuncType([]goir.TypeID{remoteID}, []goir.TypeID{taggerIface}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/thunks.BoxRemote", boxFnSig)
	b0 := fb.NewBlock()
	p0 := fb.Param(0)
	m0 := fb.InitMem()
	mk, _ := b0.AddMemOp(goir.OpMakeIface, m0, 0, 0, remoteID, []goir.TypeID{taggerIface}, p0)
	b0.Set(goir.Ret(mk[0].ID()))
	pkg.AddFunc(fb)

	pkg.Freeze()

	cgu := lir.NewCGU("example.com/thunks", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{PruneMethodTables: false}); err != nil {
		t.Fatalf("Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if err := cgu.VerifyAggregateLimit(64); err != nil {
		t.Fatalf("VerifyAggregateLimit(64): %v", err)
	}

	// Scalar Counter thunk loads i64 and calls (Counter).Add.
	counterThunkSym := reflectdata.ThunkSymbol("(example.com/thunks.Counter).Add")
	counterThunk := cgu.Func(counterThunkSym)
	if counterThunk == nil || counterThunk.Spec.Linkage != lir.LinkOnceODR || counterThunk.Spec.Vis != lir.VisHidden {
		t.Fatalf("Counter thunk bad spec: %+v", counterThunk)
	}
	counterItab := findGlobal(cgu, reflectdata.ITabSymbol(pkg.Type(adderIface), pkg.Type(counterID)))
	if !hasReloc(counterItab, 24, counterThunkSym) {
		t.Fatalf("Counter itab missing thunk %q: %+v", counterThunkSym, counterItab)
	}

	// Zero-size Empty thunk uses OpConstZero (no OpLoad!) and calls (Empty).Tag.
	emptyThunkSym := reflectdata.ThunkSymbol("(example.com/thunks.Empty).Tag")
	emptyThunk := cgu.Func(emptyThunkSym)
	if emptyThunk == nil {
		t.Fatal("missing Empty thunk")
	}
	for vi := range emptyThunk.Entry().NumValues() {
		if emptyThunk.Entry().Value(vi).Op == lir.OpLoad {
			t.Fatal("zero-size receiver thunk must not emit OpLoad")
		}
	}

	// Large BigBox (>64B) thunk packs (BigBox, int64) into a single 136B SRet
	// param at index 0 (void return), plain ptr receiver at index 1, and ByVal
	// BigBox arg at index 2; BOTH BigBox and promoted *BigBox itabs use this thunk!
	bigThunkSym := reflectdata.ThunkSymbol("(example.com/thunks.BigBox).Merge")
	bigThunk := cgu.Func(bigThunkSym)
	if bigThunk == nil {
		t.Fatal("missing BigBox thunk")
	}
	if len(bigThunk.Spec.Sig.Params) != 3 ||
		!bigThunk.Spec.Sig.Params[0].IsSRet() || bigThunk.Spec.Sig.Params[0].ByValSize != 136 ||
		bigThunk.Spec.Sig.Params[1].IsByVal() || bigThunk.Spec.Sig.Params[1].IsSRet() ||
		!bigThunk.Spec.Sig.Params[2].IsByVal() || bigThunk.Spec.Sig.Params[2].ByValSize != 128 ||
		len(bigThunk.Spec.Sig.Results) != 0 {
		t.Fatalf("BigBox thunk unexpected sig: %+v", bigThunk.Spec.Sig)
	}
	for _, concreteID := range []goir.TypeID{bigID, bigPtr} {
		itab := findGlobal(cgu, reflectdata.ITabSymbol(pkg.Type(bigIface), pkg.Type(concreteID)))
		if itab == nil || !hasReloc(itab, 24, bigThunkSym) {
			t.Fatalf("BigBox (%s) itab missing thunk %q: %+v", pkg.Type(concreteID), bigThunkSym, itab)
		}
	}

	// Direct-interface MyMap uses direct method (no deref); *MyMap uses dereferencing thunk!
	myMapItab := findGlobal(cgu, reflectdata.ITabSymbol(pkg.Type(taggerIface), pkg.Type(myMapID)))
	if myMapItab == nil || !hasReloc(myMapItab, 24, "(example.com/thunks.MyMap).Tag") {
		t.Fatalf("MyMap itab should use direct method (no deref): %+v", myMapItab)
	}
	myMapPtrThunk := reflectdata.ThunkSymbol("(example.com/thunks.MyMap).Tag")
	myMapPtrItab := findGlobal(cgu, reflectdata.ITabSymbol(pkg.Type(taggerIface), pkg.Type(myMapPtr)))
	if myMapPtrItab == nil || !hasReloc(myMapPtrItab, 24, myMapPtrThunk) {
		t.Fatalf("*MyMap itab should use dereferencing thunk %q: %+v", myMapPtrThunk, myMapPtrItab)
	}

	// Cross-package RemoteVal fallback must use "(example.com/dep.RemoteVal).Tag" and synthesize thunk!
	remoteRawSym := "(example.com/dep.RemoteVal).Tag"
	remoteThunkSym := reflectdata.ThunkSymbol(remoteRawSym)
	remoteItab := findGlobal(cgu, reflectdata.ITabSymbol(pkg.Type(taggerIface), pkg.Type(remoteID)))
	if remoteItab == nil || !hasReloc(remoteItab, 24, remoteThunkSym) {
		t.Fatalf("cross-pkg RemoteVal itab missing thunk %q: %+v", remoteThunkSym, remoteItab)
	}
	if cgu.Func(remoteThunkSym) == nil {
		t.Fatalf("missing synthesized cross-pkg value-receiver thunk %q", remoteThunkSym)
	}
	if cgu.Func(remoteRawSym) == nil {
		t.Fatalf("missing external decl for cross-pkg callee %q", remoteRawSym)
	}
}
