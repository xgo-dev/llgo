package reflectdata_test

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
)

func collectFuncCallSyms(fn *lir.Func) []string {
	var out []string
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpCall {
				out = append(out, v.AuxSym)
			}
		}
	}
	return out
}

// TestReflectdataHashDispatchesMemhash32And64 verifies that 4-byte and 8-byte
// regular-memory types (and fields inside non-regular structs) dispatch to
// runtime.memhash32 and runtime.memhash64 so SwissMap growth hashing matches
// mapaccess*_fast32 / mapaccess*_fast64 on AES-enabled targets.
func TestReflectdataHashDispatchesMemhash32And64(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ws, as    int64
		intHelper string
		ptrHelper string
	}{
		{"LP64", 8, 8, "runtime.memhash64", "runtime.memhash64"},
		{"Wasm32", 8, 4, "runtime.memhash64", "runtime.memhash64"},
		{"ILP32", 4, 4, "runtime.memhash32", "runtime.memhash32"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pkg := goir.NewPackage("example.com/hash3264", tc.ws, tc.as)
			i8 := pkg.AddBasicType(goir.TypeInt8)
			i16 := pkg.AddBasicType(goir.TypeInt16)
			i32 := pkg.AddBasicType(goir.TypeInt32)
			u32 := pkg.AddBasicType(goir.TypeUint32)
			i64 := pkg.AddBasicType(goir.TypeInt64)
			u64 := pkg.AddBasicType(goir.TypeUint64)
			intT := pkg.AddBasicType(goir.TypeInt)
			f32 := pkg.AddBasicType(goir.TypeFloat32)
			f64 := pkg.AddBasicType(goir.TypeFloat64)
			strT := pkg.AddBasicType(goir.TypeString)
			ptrI64 := pkg.AddPointerType(i64)
			arr3 := pkg.AddArrayType(i8, 3)
			arr4 := pkg.AddArrayType(i8, 4)
			arr8 := pkg.AddArrayType(i8, 8)
			arr16 := pkg.AddArrayType(i8, 16)
			mixedStruct := pkg.AddStructType("example.com/hash3264.Mixed", []goir.FieldDesc{
				{Name: "A", TypeID: u32},
				{Name: "B", TypeID: i64},
				{Name: "S", TypeID: strT},
				{Name: "C", TypeID: arr3},
			})
			pkg.Freeze()

			cgu := lir.NewCGU("example.com/hash3264", tc.as)
			if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{}); err != nil {
				t.Fatalf("Lower: %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("Verify: %v", err)
			}

			wantSingle := map[goir.TypeID]string{
				i8:     "runtime.memhash",
				i16:    "runtime.memhash",
				arr3:   "runtime.memhash",
				arr16:  "runtime.memhash",
				i32:    "runtime.memhash32",
				u32:    "runtime.memhash32",
				arr4:   "runtime.memhash32",
				i64:    "runtime.memhash64",
				u64:    "runtime.memhash64",
				arr8:   "runtime.memhash64",
				intT:   tc.intHelper,
				ptrI64: tc.ptrHelper,
				f32:    "runtime.f32hash",
				f64:    "runtime.f64hash",
				strT:   "runtime.strhash",
			}
			for tid, want := range wantSingle {
				typ := pkg.Type(tid)
				fn := cgu.Func(reflectdata.HashSymbol(pkg.PkgPath(), typ))
				if fn == nil {
					t.Fatalf("missing hash func for %s", typ)
				}
				calls := collectFuncCallSyms(fn)
				if len(calls) != 1 || calls[0] != want {
					t.Fatalf("hash(%s) calls = %v, want [%s]", typ, calls, want)
				}
			}

			// Non-regular struct must dispatch its 4B/8B/string/3B fields accurately.
			mixedFn := cgu.Func(reflectdata.HashSymbol(pkg.PkgPath(), pkg.Type(mixedStruct)))
			if mixedFn == nil {
				t.Fatal("missing Mixed hash func")
			}
			wantMixed := []string{"runtime.memhash32", "runtime.memhash64", "runtime.strhash", "runtime.memhash"}
			gotMixed := collectFuncCallSyms(mixedFn)
			if len(gotMixed) != len(wantMixed) {
				t.Fatalf("Mixed hash calls = %v, want %v", gotMixed, wantMixed)
			}
			for i := range wantMixed {
				if gotMixed[i] != wantMixed[i] {
					t.Fatalf("Mixed hash call[%d] = %q, want %q (all=%v)", i, gotMixed[i], wantMixed[i], gotMixed)
				}
			}
		})
	}
}

// TestReflectdataInterfaceLinkOnceODRInvariantWithOrWithoutPtrToThis verifies
// that rtti.type.<I>$imethods and the embedded method name/type offsets inside
// rtti.type.<I> are byte-for-byte identical whether or not *I exists in a given
// package, preventing cross-package LinkOnceODR deduplication mismatches.
func TestReflectdataInterfaceLinkOnceODRInvariantWithOrWithoutPtrToThis(t *testing.T) {
	for _, ws := range []int64{8, 4} {
		t.Run(func() string {
			if ws == 8 {
				return "ws8"
			}
			return "ws4"
		}(), func(t *testing.T) {
			buildPkg := func(pkgPath string, includePtr bool) (*goir.Package, goir.TypeID, goir.TypeID, *lir.CGU) {
				pkg := goir.NewPackage(pkgPath, ws, ws)
				strT := pkg.AddBasicType(goir.TypeString)
				errSig := pkg.AddFuncType(nil, []goir.TypeID{strT}, directive.CallConvGo, false)
				errIface := pkg.AddInterfaceType("error", []goir.MethodDesc{
					{Name: "Error", SigID: errSig},
				})
				var ptrErr goir.TypeID
				if includePtr {
					ptrErr = pkg.AddPointerType(errIface)
				}
				pkg.Freeze()
				cgu := lir.NewCGU(pkgPath, ws)
				if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{}); err != nil {
					t.Fatalf("Lower(%s): %v", pkgPath, err)
				}
				if err := cgu.Verify(); err != nil {
					t.Fatalf("Verify(%s): %v", pkgPath, err)
				}
				return pkg, errIface, ptrErr, cgu
			}

			pkgWith, ifaceWith, ptrWith, cguWith := buildPkg("example.com/withptr", true)
			pkgWithout, ifaceWithout, _, cguWithout := buildPkg("example.com/withoutptr", false)

			symWith := reflectdata.TypeSymbol(pkgWith.PkgPath(), pkgWith.Type(ifaceWith))
			symWithout := reflectdata.TypeSymbol(pkgWithout.PkgPath(), pkgWithout.Type(ifaceWithout))
			if symWith != symWithout {
				t.Fatalf("canonical symbol mismatch: %q vs %q", symWith, symWithout)
			}

			gWith := findGlobal(cguWith, symWith)
			gWithout := findGlobal(cguWithout, symWithout)
			imWith := findGlobal(cguWith, symWith+"$imethods")
			imWithout := findGlobal(cguWithout, symWithout+"$imethods")
			if gWith == nil || gWithout == nil || imWith == nil || imWithout == nil {
				t.Fatalf("missing globals: with=%v/%v without=%v/%v", gWith != nil, imWith != nil, gWithout != nil, imWithout != nil)
			}

			// $imethods MUST be byte-for-byte identical across packages.
			if !bytes.Equal(imWith.Data, imWithout.Data) {
				t.Fatalf("$imethods diverged across packages:\n  with *T:    %x\n  without *T: %x", imWith.Data, imWithout.Data)
			}

			// Cross-pair BOTH combinations: (gWith + imWithout) and (gWithout + imWith).
			imNameOff := int32(binary.LittleEndian.Uint32(imWithout.Data[0:4]))
			imTypOff := int32(binary.LittleEndian.Uint32(imWithout.Data[4:8]))
			wantSigSym := reflectdata.TypeSymbol(pkgWith.PkgPath(), pkgWith.Type(ifaceWith).MethodSig(0))

			for label, descG := range map[string]*lir.Global{"withPtr": gWith, "withoutPtr": gWithout} {
				mn, exp := decodeABINameAt(descG.Data, imNameOff)
				if mn != "Error" || !exp {
					t.Fatalf("%s resolved im.name = (%q, exported=%v), want (Error, true)", label, mn, exp)
				}
				if gotSig := resolveIndirTarget(descG, imTypOff); gotSig != wantSigSym {
					t.Fatalf("%s resolved im.typ = %q, want %q", label, gotSig, wantSigSym)
				}
			}

			// Verify PtrToThis is populated in pkgWith and 0 in pkgWithout.
			ptrOffWith := int32(binary.LittleEndian.Uint32(gWith.Data[4*ws+12 : 4*ws+16]))
			if got := resolveIndirTarget(gWith, ptrOffWith); got != reflectdata.TypeSymbol(pkgWith.PkgPath(), pkgWith.Type(ptrWith)) {
				t.Fatalf("withPtr PtrToThis = %q, want *error", got)
			}
			ptrOffWithout := int32(binary.LittleEndian.Uint32(gWithout.Data[4*ws+12 : 4*ws+16]))
			if ptrOffWithout != 0 {
				t.Fatalf("withoutPtr PtrToThis = %d, want 0", ptrOffWithout)
			}
		})
	}
}

// TestReflectdataAnonStructEmbeddedInterfaceUncommonMethods verifies that
// anonymous structs embedding interfaces (e.g. `struct{ Writer; Stringer }`)
// populate UncommonType method tables (with value-receiver wrapper thunks)
// and emit itables for both S and *S so dynamic assertI2ITab succeeds.
func TestReflectdataAnonStructEmbeddedInterfaceUncommonMethods(t *testing.T) {
	const tflagUncommon uint8 = 1 << 0

	pkg := goir.NewPackage("example.com/anonst", 8, 8)
	strT := pkg.AddBasicType(goir.TypeString)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	u8 := pkg.AddBasicType(goir.TypeUint8)
	byteSlice := pkg.AddSliceType(u8)

	writeSig := pkg.AddFuncType([]goir.TypeID{byteSlice}, []goir.TypeID{i64}, directive.CallConvGo, false)
	writerIface := pkg.AddInterfaceType("io.Writer", []goir.MethodDesc{
		{Name: "Write", SigID: writeSig},
	})
	stringSig := pkg.AddFuncType(nil, []goir.TypeID{strT}, directive.CallConvGo, false)
	stringerIface := pkg.AddInterfaceType("fmt.Stringer", []goir.MethodDesc{
		{Name: "String", SigID: stringSig},
	})

	anonStruct := pkg.AddStructType("", []goir.FieldDesc{
		{Name: "Writer", TypeID: writerIface, Embedded: true},
		{Name: "Stringer", TypeID: stringerIface, Embedded: true},
	})
	ptrAnonStruct := pkg.AddPointerType(anonStruct)

	// Synthesized promoted value-receiver wrappers (matching goir/build_promoted.go).
	writeWrapSym := "(struct{Writer io.Writer;Stringer fmt.Stringer}).Write"
	stringWrapSym := "(struct{Writer io.Writer;Stringer fmt.Stringer}).String"
	pkg.NewFunc(writeWrapSym, pkg.AddFuncType([]goir.TypeID{anonStruct, byteSlice}, []goir.TypeID{i64}, directive.CallConvGo, false))
	pkg.NewFunc(stringWrapSym, pkg.AddFuncType([]goir.TypeID{anonStruct}, []goir.TypeID{strT}, directive.CallConvGo, false))
	pkg.Freeze()

	cgu := lir.NewCGU("example.com/anonst", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{PruneMethodTables: false}); err != nil {
		t.Fatalf("Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if err := cgu.VerifyAggregateLimit(64); err != nil {
		t.Fatalf("VerifyAggregateLimit(64): %v", err)
	}

	ws, cs := int64(8), int64(48)
	checkUncommon := func(label string, tid goir.TypeID, uncommonOff int64, isPtr bool) {
		sym := reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(tid))
		g := findGlobal(cgu, sym)
		if g == nil {
			t.Fatalf("%s missing descriptor %q", label, sym)
		}
		if g.Data[2*ws+4]&tflagUncommon == 0 {
			t.Fatalf("%s missing TFlagUncommon", label)
		}
		mcount := binary.LittleEndian.Uint16(g.Data[uncommonOff+4 : uncommonOff+6])
		xcount := binary.LittleEndian.Uint16(g.Data[uncommonOff+6 : uncommonOff+8])
		if mcount != 2 || xcount != 2 {
			t.Fatalf("%s UncommonType Mcount/Xcount = %d/%d, want 2/2", label, mcount, xcount)
		}
		moff := int64(binary.LittleEndian.Uint32(g.Data[uncommonOff+8 : uncommonOff+12]))
		wantStringTfn := stringWrapSym
		wantWriteTfn := writeWrapSym
		if isPtr {
			wantStringTfn = reflectdata.ThunkSymbol(stringWrapSym)
			wantWriteTfn = reflectdata.ThunkSymbol(writeWrapSym)
		}
		wantMethods := []struct {
			name, ifn, tfn string
		}{
			{"String", reflectdata.ThunkSymbol(stringWrapSym), wantStringTfn},
			{"Write", reflectdata.ThunkSymbol(writeWrapSym), wantWriteTfn},
		}
		for i, want := range wantMethods {
			mBase := uncommonOff + moff + int64(i)*16
			nameOff := int32(binary.LittleEndian.Uint32(g.Data[mBase : mBase+4]))
			ifnOff := int32(binary.LittleEndian.Uint32(g.Data[mBase+8 : mBase+12]))
			tfnOff := int32(binary.LittleEndian.Uint32(g.Data[mBase+12 : mBase+16]))
			mn, exp := decodeABINameAt(g.Data, nameOff)
			if mn != want.name || !exp {
				t.Fatalf("%s Method[%d].Name = (%q, %v), want (%q, true)", label, i, mn, exp, want.name)
			}
			if gotIfn := resolveIndirTarget(g, ifnOff); gotIfn != want.ifn {
				t.Fatalf("%s Method[%d].Ifn = %q, want %q", label, i, gotIfn, want.ifn)
			}
			if gotTfn := resolveIndirTarget(g, tfnOff); gotTfn != want.tfn {
				t.Fatalf("%s Method[%d].Tfn = %q, want %q", label, i, gotTfn, want.tfn)
			}
		}
		// Static itab for (io.Writer, tid) must also be emitted with Write thunk.
		itab := findGlobal(cgu, reflectdata.ITabSymbol(pkg.Type(writerIface), pkg.Type(tid)))
		if itab == nil || !hasReloc(itab, 24, reflectdata.ThunkSymbol(writeWrapSym)) {
			t.Fatalf("%s missing (io.Writer, %s) itab with Write thunk: %+v", label, label, itab)
		}
	}

	checkUncommon("anonStruct", anonStruct, cs+4*ws, false)
	checkUncommon("*anonStruct", ptrAnonStruct, cs+ws, true)
}

func TestReflectdataPtrTypePromotedValMethodTfnUsesThunk(t *testing.T) {
	pkg := goir.NewPackage("example.com/rpctfn", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)
	ptrIntT := pkg.AddPointerType(intT)
	arithT := pkg.AddStructType("example.com/rpctfn.Arith", nil)
	ptrArithT := pkg.AddPointerType(arithT)
	soloT := pkg.AddStructType("example.com/rpctfn.SoloVal", nil) // No explicit *SoloVal in pkg -> tests synthetic *SoloVal

	mulSym := "(example.com/rpctfn.Arith).Mul"
	mulSig := pkg.AddFuncType([]goir.TypeID{arithT, intT, ptrIntT}, nil, directive.CallConvGo, false)
	pkg.NewFunc(mulSym, mulSig)

	ptrMethodSym := "(*example.com/rpctfn.Arith).PtrOnly"
	ptrMethodSig := pkg.AddFuncType([]goir.TypeID{ptrArithT, intT}, nil, directive.CallConvGo, false)
	pkg.NewFunc(ptrMethodSym, ptrMethodSig)

	soloSym := "(example.com/rpctfn.SoloVal).Ping"
	soloSig := pkg.AddFuncType([]goir.TypeID{soloT}, []goir.TypeID{intT}, directive.CallConvGo, false)
	pkg.NewFunc(soloSym, soloSig)
	pkg.Freeze()

	cgu := lir.NewCGU("example.com/rpctfn", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{PruneMethodTables: false}); err != nil {
		t.Fatalf("Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}

	ws, cs := int64(8), int64(48)
	readMethod := func(g *lir.Global, uncommonOff int64, idx int) (name, ifn, tfn string) {
		moff := int64(binary.LittleEndian.Uint32(g.Data[uncommonOff+8 : uncommonOff+12]))
		mBase := uncommonOff + moff + int64(idx)*16
		nameOff := int32(binary.LittleEndian.Uint32(g.Data[mBase : mBase+4]))
		ifnOff := int32(binary.LittleEndian.Uint32(g.Data[mBase+8 : mBase+12]))
		tfnOff := int32(binary.LittleEndian.Uint32(g.Data[mBase+12 : mBase+16]))
		name, _ = decodeABINameAt(g.Data, nameOff)
		return name, resolveIndirTarget(g, ifnOff), resolveIndirTarget(g, tfnOff)
	}

	// 1. Value type Arith: Mul.Ifn = thunk, Mul.Tfn = raw value-receiver method.
	valDesc := findGlobal(cgu, reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(arithT)))
	if valDesc == nil {
		t.Fatal("missing Arith descriptor")
	}
	name, ifn, tfn := readMethod(valDesc, cs+4*ws, 0)
	if name != "Mul" || ifn != reflectdata.ThunkSymbol(mulSym) || tfn != mulSym {
		t.Fatalf("Arith Method[0] = (%q, ifn=%q, tfn=%q), want (Mul, %q, %q)", name, ifn, tfn, reflectdata.ThunkSymbol(mulSym), mulSym)
	}

	// 2. Explicit pointer type *Arith: promoted value-receiver Mul MUST use thunk for BOTH Ifn and Tfn;
	// pointer-receiver PtrOnly uses raw ptrMethodSym for both.
	ptrDesc := findGlobal(cgu, reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(ptrArithT)))
	if ptrDesc == nil {
		t.Fatal("missing *Arith descriptor")
	}
	name0, ifn0, tfn0 := readMethod(ptrDesc, cs+ws, 0)
	if name0 != "Mul" || ifn0 != reflectdata.ThunkSymbol(mulSym) || tfn0 != reflectdata.ThunkSymbol(mulSym) {
		t.Fatalf("*Arith Method[0] = (%q, ifn=%q, tfn=%q), want (Mul, thunk, thunk)", name0, ifn0, tfn0)
	}
	name1, ifn1, tfn1 := readMethod(ptrDesc, cs+ws, 1)
	if name1 != "PtrOnly" || ifn1 != ptrMethodSym || tfn1 != ptrMethodSym {
		t.Fatalf("*Arith Method[1] = (%q, ifn=%q, tfn=%q), want (PtrOnly, %q, %q)", name1, ifn1, tfn1, ptrMethodSym, ptrMethodSym)
	}

	// 3. Synthetic pointer type *SoloVal (not in pkg.Types): promoted value-receiver Ping MUST also use thunk for Tfn.
	soloDesc := findGlobal(cgu, reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(soloT)))
	if soloDesc == nil {
		t.Fatal("missing SoloVal descriptor")
	}
	ptrToThisOff := int32(binary.LittleEndian.Uint32(soloDesc.Data[4*ws+12 : 4*ws+16]))
	synPtrSym := resolveIndirTarget(soloDesc, ptrToThisOff)
	synPtrDesc := findGlobal(cgu, synPtrSym)
	if synPtrDesc == nil {
		t.Fatalf("missing synthetic *SoloVal descriptor %q", synPtrSym)
	}
	sname, sifn, stfn := readMethod(synPtrDesc, cs+ws, 0)
	if sname != "Ping" || sifn != reflectdata.ThunkSymbol(soloSym) || stfn != reflectdata.ThunkSymbol(soloSym) {
		t.Fatalf("synthetic *SoloVal Method[0] = (%q, ifn=%q, tfn=%q), want (Ping, thunk, thunk)", sname, sifn, stfn)
	}
}

func TestReflectdataSkipsSyntheticCoroFrameStructs(t *testing.T) {
	pkg := goir.NewPackage("example.com/corortti", 8, 8)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	i64 := pkg.AddBasicType(goir.TypeInt64)

	realStruct := pkg.AddStructType("example.com/corortti.UserData", []goir.FieldDesc{
		{Name: "N", TypeID: i64},
	})
	frameStruct := pkg.AddStructType("example.com/corortti.Worker$frame", []goir.FieldDesc{
		{Name: "child", TypeID: uptr},
		{Name: "slot0", TypeID: i64},
	})
	framePtr := pkg.AddPointerType(frameStruct)
	pkg.Freeze()

	cgu := lir.NewCGU("example.com/corortti", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{}); err != nil {
		t.Fatalf("Lower failed: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify failed: %v", err)
	}
	if findGlobal(cgu, reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(realStruct))) == nil {
		t.Fatal("expected UserData RTTI descriptor to be emitted")
	}
	if findGlobal(cgu, reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(frameStruct))) != nil {
		t.Fatal("synthetic $frame struct must NOT emit RTTI descriptor")
	}
	if findGlobal(cgu, reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(framePtr))) != nil {
		t.Fatal("pointer to synthetic $frame struct must NOT emit RTTI descriptor")
	}
	if cgu.Func(reflectdata.EqSymbol(pkg.PkgPath(), pkg.Type(frameStruct))) != nil {
		t.Fatal("synthetic $frame struct must NOT synthesize rtti.eq.*")
	}
	if cgu.Func(reflectdata.HashSymbol(pkg.PkgPath(), pkg.Type(frameStruct))) != nil {
		t.Fatal("synthetic $frame struct must NOT synthesize rtti.hash.*")
	}
}

func decodeABINamePkgPath(buf []byte, off int) (name, pkgPath string, hasPkg bool) {
	if off <= 0 || off >= len(buf) {
		return "", "", false
	}
	bits := buf[off]
	u, n := binary.Uvarint(buf[off+1:])
	pos := off + 1 + n
	name = string(buf[pos : pos+int(u)])
	pos += int(u)
	if bits&(1<<1) != 0 {
		tl, tn := binary.Uvarint(buf[pos:])
		pos += tn + int(tl)
	}
	if bits&(1<<2) == 0 {
		return name, "", false
	}
	pStart := off + int(int32(binary.LittleEndian.Uint32(buf[pos:pos+4])))
	pu, pn := binary.Uvarint(buf[pStart+1:])
	return name, string(buf[pStart+1+pn : pStart+1+pn+int(pu)]), true
}

func TestStructPkgPathEqOrderAndPromotedForeignMethods(t *testing.T) {
	pkg := goir.NewPackage("main", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	strT := pkg.AddBasicType(goir.TypeString)
	anyT := pkg.AddInterfaceType("", nil)
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)

	// 1. StructType.PkgPath: exported-only named struct omits it; unexported-field struct sets it.
	expNamed := pkg.AddStructType("test/p1.S", []goir.FieldDesc{
		{Name: "X", PkgPath: "test/p1", TypeID: i64, Offset: 0},
	})
	unexpAnon := pkg.AddStructType("", []goir.FieldDesc{
		{Name: "x", PkgPath: "test/a", TypeID: i64, Offset: 0},
	})
	embedIface := pkg.AddInterfaceType("main.PI", []goir.MethodDesc{
		{Name: "m", PkgPath: "test/p", SigID: voidSig},
	})

	// 2. Struct equality: delays string memequal past scalars & flushes before interface eq.
	siT := pkg.AddStructType("main.SI", []goir.FieldDesc{
		{Name: "s", PkgPath: "main", TypeID: strT, Offset: 0},
		{Name: "i", PkgPath: "main", TypeID: i64, Offset: 16},
	})
	sAnyT := pkg.AddStructType("main.SAny", []goir.FieldDesc{
		{Name: "s", PkgPath: "main", TypeID: strT, Offset: 0},
		{Name: "x", PkgPath: "main", TypeID: anyT, Offset: 16},
	})

	// 3. Promoted foreign unexported method + direct-iface dthunk vs boxed rtPanicWrap thunk + diamond ambiguity skip.
	pS := pkg.AddStructType("test/p.S", nil)
	ptrPS := pkg.AddPointerType(pS)
	pI := pkg.AddInterfaceType("test/p.I", []goir.MethodDesc{{Name: "get", PkgPath: "test/p", SigID: voidSig}})
	wrapT := pkg.AddStructType("main.T", []goir.FieldDesc{{Name: "S", PkgPath: "main", TypeID: ptrPS, Offset: 0, Embedded: true}})
	wrapBoxedT := pkg.AddStructType("main.TBoxed", []goir.FieldDesc{
		{Name: "S", PkgPath: "main", TypeID: ptrPS, Offset: 0, Embedded: true},
		{Name: "extra", PkgPath: "main", TypeID: i64, Offset: 8},
	})
	dupA := pkg.AddStructType("test/p.DupA", nil)
	dupB := pkg.AddStructType("test/p.DupB", nil)
	pkg.AddFunc(pkg.NewFuncBuilder("(test/p.DupA).dup", pkg.AddFuncType([]goir.TypeID{dupA}, nil, directive.CallConvGo, false)))
	pkg.AddFunc(pkg.NewFuncBuilder("(test/p.DupB).dup", pkg.AddFuncType([]goir.TypeID{dupB}, nil, directive.CallConvGo, false)))
	_ = pkg.AddStructType("main.Diamond", []goir.FieldDesc{
		{Name: "DupA", PkgPath: "main", TypeID: dupA, Offset: 0, Embedded: true},
		{Name: "DupB", PkgPath: "main", TypeID: dupB, Offset: 0, Embedded: true},
	})

	fb := pkg.NewFuncBuilder("main.run", pkg.AddFuncType([]goir.TypeID{ptrPS, wrapT, wrapBoxedT}, nil, directive.CallConvGo, false))
	b0 := fb.NewBlock()
	_, m1 := b0.AddCall(fb.InitMem(), pkg.InternSymbol("(*test/p.S).get"), nil, fb.Param(0))
	_, m2 := b0.AddMemOp(goir.OpMakeIface, m1.ID(), 0, 0, wrapT, []goir.TypeID{pI}, fb.Param(1))
	_, _ = b0.AddMemOp(goir.OpMakeIface, m2.ID(), 0, 0, wrapBoxedT, []goir.TypeID{pI}, fb.Param(2))
	b0.Set(goir.Ret())
	pkg.AddFunc(fb)
	pkg.Freeze()

	cgu := lir.NewCGU("main", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{GoVersion: "go1.27"}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}

	for _, r := range findLIRGlobal(cgu, reflectdata.TypeSymbol("main", pkg.Type(expNamed))).Relocs {
		if r.Offset == 48 {
			t.Fatalf("exported-only named struct unexpectedly set StructType.PkgPath %q", r.Sym)
		}
	}
	hasUnexpPkg := false
	for _, r := range findLIRGlobal(cgu, reflectdata.TypeSymbol("main", pkg.Type(unexpAnon))).Relocs {
		if r.Offset == 48 && strings.HasPrefix(r.Sym, "rtti.name.") {
			hasUnexpPkg = true
		}
	}
	if !hasUnexpPkg {
		t.Fatal("unexported-field struct missing StructType.PkgPath reloc at offset 48")
	}
	iSym := reflectdata.TypeSymbol("main", pkg.Type(embedIface))
	ig, imG := findLIRGlobal(cgu, iSym), findLIRGlobal(cgu, iSym+"$imethods")
	if n, pp, ok := decodeABINamePkgPath(ig.Data, int(int32(binary.LittleEndian.Uint32(imG.Data[0:4])))); n != "m" || !ok || pp != "test/p" {
		t.Fatalf("main.PI imethod[0] = (%q, %v, %q), want m/true/test/p", n, ok, pp)
	}

	siEq := cgu.Func(reflectdata.EqSymbol("main", pkg.Type(siT)))
	memBlk, scalarBlk := -1, -1
	for bi := range siEq.NumBlocks() {
		for vi := range siEq.BlockAt(bi).NumValues() {
			v := siEq.BlockAt(bi).Value(vi)
			if v.Op == lir.OpCall && v.AuxSym == "runtime.strequal" {
				t.Fatal("SI eq must not eagerly call runtime.strequal")
			}
			if v.Op == lir.OpCall && v.AuxSym == "runtime.memequal" {
				memBlk = bi
			}
			if v.Op == lir.OpFieldPtr && v.AuxInt == 16 {
				scalarBlk = bi
			}
		}
	}
	if scalarBlk < 0 || memBlk < 0 || scalarBlk >= memBlk {
		t.Fatalf("SI eq ordering wrong: scalarBlk=%d memBlk=%d", scalarBlk, memBlk)
	}

	saEq := cgu.Func(reflectdata.EqSymbol("main", pkg.Type(sAnyT)))
	saMemBlk, saIfcBlk := -1, -1
	for bi := range saEq.NumBlocks() {
		for vi := range saEq.BlockAt(bi).NumValues() {
			v := saEq.BlockAt(bi).Value(vi)
			if v.Op == lir.OpCall && v.AuxSym == "runtime.memequal" {
				saMemBlk = bi
			}
			if v.Op == lir.OpCall && v.AuxSym == "runtime.nilinterequal" {
				saIfcBlk = bi
			}
		}
	}
	if saMemBlk < 0 || saIfcBlk < 0 || saMemBlk >= saIfcBlk {
		t.Fatalf("SAny eq ordering wrong: memBlk=%d ifcBlk=%d", saMemBlk, saIfcBlk)
	}

	if fn := cgu.Func("(main.T).get"); fn == nil || fn.Spec.Linkage != lir.LinkOnceODR || fn.Spec.Vis != lir.VisHidden {
		t.Fatalf("expected LinkOnceODR/VisHidden promoted wrapper (main.T).get")
	}
	if cgu.Func("(main.Diamond).dup") != nil {
		t.Fatal("ambiguous diamond method dup must not be promoted")
	}
	if dthunk := cgu.Func(reflectdata.DirectThunkSymbol("(main.T).get")); dthunk == nil {
		t.Fatal("expected direct-iface value-receiver thunk for single-pointer struct (main.T).get")
	} else if strings.Contains(strings.Join(collectFuncCallSyms(dthunk), ","), "runtime.rtPanicWrap") {
		t.Fatal("direct-iface value-receiver thunk for (main.T).get must not emit runtime.rtPanicWrap")
	}
	if thunk := cgu.Func(reflectdata.ThunkSymbol("(main.TBoxed).get")); thunk == nil || !strings.Contains(strings.Join(collectFuncCallSyms(thunk), ","), "runtime.rtPanicWrap") {
		t.Fatal("expected runtime.rtPanicWrap in boxed value-receiver thunk for (main.TBoxed).get")
	}
}
