package reflectdata_test

import (
	"encoding/binary"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func findLIRGlobal(cgu *lir.CGU, sym string) *lir.Global {
	for i := range cgu.Globals {
		if cgu.Globals[i].Sym == sym {
			return &cgu.Globals[i]
		}
	}
	return nil
}

func readABINameAt(buf []byte, off int32) string {
	if off <= 0 || int(off)+2 > len(buf) {
		return ""
	}
	p := int(off) + 1
	var n, shift int
	for {
		b := buf[p]
		p++
		n |= int(b&0x7f) << shift
		if b&0x80 == 0 {
			break
		}
		shift += 7
	}
	if p+n > len(buf) {
		return ""
	}
	return string(buf[p : p+n])
}

func TestTypelinksEmissionSyntheticPtrAndValueRecvNilGuard(t *testing.T) {
	pkg := goir.NewPackage("example.com/jsonm", 8, 8)
	u8 := pkg.AddBasicType(goir.TypeUint8)
	byteSlice := pkg.AddSliceType(u8)
	errIface := pkg.AddInterfaceType("error", nil)
	// Zero-sized named struct with value-receiver method MarshalJSON; *EmptyM is
	// intentionally absent from pkg to verify synthetic *T emission + PtrToThis.
	emptyM := pkg.AddStructType("example.com/jsonm.EmptyM", nil)
	mSig := pkg.AddFuncType([]goir.TypeID{emptyM}, []goir.TypeID{byteSlice, errIface}, directive.CallConvGo, false)
	mSym := "(example.com/jsonm.EmptyM).MarshalJSON"
	fb := pkg.NewFuncBuilder(mSym, mSig)
	b0 := fb.NewBlock()
	zSlice := b0.AddOp(goir.OpConstZero, byteSlice, ssa.NoValue, 0, 0, 0)
	zErr := b0.AddOp(goir.OpConstZero, errIface, ssa.NoValue, 0, 0, 0)
	b0.Set(goir.Ret(zSlice.ID(), zErr.ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()

	if !reflectdata.HasTypelinks(pkg) {
		t.Fatal("HasTypelinks(pkg) = false, want true")
	}

	cgu := lir.NewCGU("example.com/jsonm", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{GoVersion: "go1.27"}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	// 1. Typelinks table, intrusive node, and $registerTypelinks helper exist.
	tableG := findLIRGlobal(cgu, "example.com/jsonm.$typelinks")
	nodeG := findLIRGlobal(cgu, "example.com/jsonm.$typelinkNode")
	regFn := cgu.Func(reflectdata.TypelinkRegisterSym("example.com/jsonm"))
	if tableG == nil || nodeG == nil || regFn == nil {
		t.Fatalf("missing typelinks globals/helper: table=%v node=%v regFn=%v", tableG != nil, nodeG != nil, regFn != nil)
	}
	if len(tableG.Relocs) < 2 {
		t.Fatalf("expected >= 2 typelink relocations, got %d", len(tableG.Relocs))
	}
	var sawRegisterCall bool
	for bi := range regFn.NumBlocks() {
		blk := regFn.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpCall && v.AuxSym == "runtime.rtRegisterTypelinks" {
				sawRegisterCall = true
			}
		}
	}
	if !sawRegisterCall {
		t.Fatal("$registerTypelinks missing call to runtime.rtRegisterTypelinks")
	}

	// 2. EmptyM has Go reflect.Type.String() formatted name ("jsonm.EmptyM") and
	// non-zero PtrToThis linking to synthetic *EmptyM with UncommonType methods.
	tSym := reflectdata.TypeSymbol("example.com/jsonm", pkg.Type(emptyM))
	tG := findLIRGlobal(cgu, tSym)
	if tG == nil {
		t.Fatalf("missing type descriptor %q", tSym)
	}
	strOff := int32(binary.LittleEndian.Uint32(tG.Data[40:44]))
	if got := readABINameAt(tG.Data, strOff); got != "jsonm.EmptyM" {
		t.Fatalf("EmptyM abi.Type.Str = %q, want %q", got, "jsonm.EmptyM")
	}
	ptrToThisOff := int32(binary.LittleEndian.Uint32(tG.Data[44:48]))
	if ptrToThisOff == 0 {
		t.Fatal("EmptyM PtrToThis = 0, want synthetic *EmptyM indirection offset")
	}
	slotOff := int64(ptrToThisOff & ((1 << 29) - 1))
	var ptrSym string
	for _, r := range tG.Relocs {
		if r.Offset == slotOff {
			ptrSym = r.Sym
			break
		}
	}
	if ptrSym == "" {
		t.Fatalf("missing PtrToThis relocation at offset %d", slotOff)
	}
	ptrG := findLIRGlobal(cgu, ptrSym)
	if ptrG == nil {
		t.Fatalf("missing synthetic *EmptyM global %q", ptrSym)
	}
	// TFlag at offset 20 must set tflagUncommon (bit 0).
	if ptrG.Data[20]&1 == 0 {
		t.Fatalf("synthetic *EmptyM tflag=0x%x missing tflagUncommon", ptrG.Data[20])
	}
	ptrStrOff := int32(binary.LittleEndian.Uint32(ptrG.Data[40:44]))
	if got := readABINameAt(ptrG.Data, ptrStrOff); got != "*jsonm.EmptyM" {
		t.Fatalf("synthetic *EmptyM abi.Type.Str = %q, want %q", got, "*jsonm.EmptyM")
	}
	// Synthetic *EmptyM must also be registered in $typelinks.
	var ptrInTypelinks bool
	for _, r := range tableG.Relocs {
		if r.Sym == ptrSym {
			ptrInTypelinks = true
			break
		}
	}
	if !ptrInTypelinks {
		t.Fatalf("synthetic *EmptyM %q not found in $typelinks", ptrSym)
	}

	// 3. Value-receiver thunk for zero-sized EmptyM must check recvPtr == nil
	// and call runtime.rtPanicWrap so (*EmptyM)(nil).MarshalJSON() panics with
	// Go's exact value-method nil pointer message.
	thunkFn := cgu.Func(reflectdata.ThunkSymbol(mSym))
	if thunkFn == nil {
		t.Fatalf("missing value-receiver thunk %q", reflectdata.ThunkSymbol(mSym))
	}
	var sawNilCmp, sawPanicWrap bool
	for bi := range thunkFn.NumBlocks() {
		blk := thunkFn.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpICmp && v.AuxInt == lir.ICmpEQ {
				sawNilCmp = true
			}
			if v.Op == lir.OpCall && v.AuxSym == "runtime.rtPanicWrap" {
				sawPanicWrap = true
			}
		}
	}
	if !sawNilCmp || !sawPanicWrap {
		t.Fatalf("value-receiver thunk missing nil guard (cmp=%v, panicWrap=%v)", sawNilCmp, sawPanicWrap)
	}
}

func TestReflectTypeStringFormatting(t *testing.T) {
	pkg := goir.NewPackage("example.com/fmtpkg", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	strT := pkg.AddBasicType(goir.TypeString)
	namedT := pkg.AddStructType("example.com/fmtpkg.LocalFunc.T1#2", []goir.FieldDesc{
		{Name: "X", PkgPath: "example.com/fmtpkg", TypeID: i64},
	})
	verNamedT := pkg.AddStructType("math/rand/v2.Rand", nil)
	genNamedT := pkg.AddStructType("example.com/pkg/v2.Box[*example.com/pkg.Item,[]string,map[string][2]int,struct{}]", nil)
	emptyIface := pkg.AddInterfaceType("", nil)
	sliceStr := pkg.AddSliceType(strT)
	arrT := pkg.AddArrayType(i64, 4)
	mapT := pkg.AddMapType(strT, i64)
	chBi := pkg.AddChanType(i64, 3)
	chRecv := pkg.AddChanType(i64, 1)
	chSend := pkg.AddChanType(i64, 2)
	varFnT := pkg.AddFuncType([]goir.TypeID{i64, sliceStr}, []goir.TypeID{i64, emptyIface}, directive.CallConvGo, true)
	nonEmptyIface := pkg.AddInterfaceType("", []goir.MethodDesc{
		{Name: "Do", SigID: varFnT},
		{Name: "Ping", SigID: pkg.AddFuncType(nil, nil, directive.CallConvGo, false)},
	})
	emptyStruct := pkg.AddStructType("", nil)
	anonStruct := pkg.AddStructType("", []goir.FieldDesc{
		{Name: "T1", PkgPath: "example.com/fmtpkg", TypeID: namedT, Embedded: true},
		{Name: "V", PkgPath: "example.com/fmtpkg", TypeID: i64, Tag: `json:"v"`},
	})
	// Attach a value-receiver method to anonStruct (without *anonStruct in pkg)
	// to also cover synthetic *anonStruct emission.
	anonMSig := pkg.AddFuncType([]goir.TypeID{anonStruct}, []goir.TypeID{i64}, directive.CallConvGo, false)
	afb := pkg.NewFuncBuilder("(struct{}).Val", anonMSig)
	ab0 := afb.NewBlock()
	ab0.Set(goir.Ret(ab0.AddConstInt(i64, 1).ID()))
	pkg.AddFunc(afb)

	fnT := pkg.AddFuncType([]goir.TypeID{namedT, emptyIface}, []goir.TypeID{i64}, directive.CallConvGo, false)
	pkg.Freeze()

	cgu := lir.NewCGU("example.com/fmtpkg", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{GoVersion: "go1.27"}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}

	checkName := func(tid goir.TypeID, want string) {
		t.Helper()
		sym := reflectdata.TypeSymbol("example.com/fmtpkg", pkg.Type(tid))
		g := findLIRGlobal(cgu, sym)
		if g == nil {
			t.Fatalf("missing global %q", sym)
		}
		strOff := int32(binary.LittleEndian.Uint32(g.Data[40:44]))
		got := readABINameAt(g.Data, strOff)
		if got != want {
			t.Fatalf("abi.Type.Str for %s = %q, want %q", sym, got, want)
		}
	}
	checkName(namedT, "fmtpkg.T1")
	checkName(verNamedT, "rand.Rand")
	checkName(genNamedT, "pkg.Box[*example.com/pkg.Item,[]string,map[string][2]int,struct{}]")
	checkName(emptyIface, "interface {}")
	checkName(fnT, "func(fmtpkg.T1, interface {}) int64")
	checkName(varFnT, "func(int64, ...string) (int64, interface {})")
	checkName(arrT, "[4]int64")
	checkName(mapT, "map[string]int64")
	checkName(chBi, "chan int64")
	checkName(chRecv, "<-chan int64")
	checkName(chSend, "chan<- int64")
	checkName(nonEmptyIface, "interface { Do(int64, ...string) (int64, interface {}); Ping() }")
	checkName(emptyStruct, "struct {}")
	checkName(anonStruct, `struct { fmtpkg.T1; V int64 "json:\"v\"" }`)

	// Also verify Go 1.25 ABI branch (abiKindDirectIface) on synthetic *T.
	cgu25 := lir.NewCGU("example.com/fmtpkg", 8)
	if err := reflectdata.Lower(pkg, cgu25, reflectdata.Options{GoVersion: "go1.25"}); err != nil {
		t.Fatalf("reflectdata.Lower(go1.25): %v", err)
	}

	// Also verify HasTypelinks returns false on an empty package with no path.
	emptyPkg := goir.NewPackage("", 8, 8)
	emptyPkg.Freeze()
	if reflectdata.HasTypelinks(emptyPkg) {
		t.Fatal("HasTypelinks(emptyPkg) = true, want false")
	}
	if got := reflectdata.TypelinkRegisterSym("a/b"); !strings.HasSuffix(got, ".$registerTypelinks") {
		t.Fatalf("unexpected TypelinkRegisterSym: %q", got)
	}
}

func TestRecordLocalTypeAssertDuplicateTypeID(t *testing.T) {
	pkg := goir.NewPackage("example.com/duparr", 8, 8)
	strT := pkg.AddBasicType(goir.TypeString)
	boolT := pkg.AddBasicType(goir.TypeBool)
	anyT := pkg.AddInterfaceType("", nil)
	arrFirst := pkg.AddArrayType(strT, 8)
	// Simulate a second GoIR TypeID for the same unnamed [8]string type
	// (e.g. map key lowered via allowIncomplete before OpTypeAssert).
	arrDup := pkg.AddArrayType(strT, 8)
	if arrFirst == arrDup {
		t.Skip("package deduplicated identical array TypeID")
	}

	fnSig := pkg.AddFuncType([]goir.TypeID{anyT}, []goir.TypeID{boolT}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/duparr.Assert", fnSig)
	b0 := fb.NewBlock()
	res, _ := b0.AddMemOp(goir.OpTypeAssert, fb.InitMem(), 0, 0, arrDup, []goir.TypeID{arrDup, boolT}, fb.Param(0))
	b0.Set(goir.Ret(res[1].ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()

	cgu := lir.NewCGU("example.com/duparr", 8)
	err := reflectdata.Lower(pkg, cgu, reflectdata.Options{
		GoVersion: "go1.27",
		TypelinkVisible: func(tk string) bool {
			return tk == "string"
		},
	})
	if err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}
	wantSym := reflectdata.TypeSymbol("example.com/duparr", pkg.Type(arrFirst))
	tl := findLIRGlobal(cgu, "example.com/duparr.$typelinks")
	if tl == nil {
		t.Fatal("missing example.com/duparr.$typelinks")
	}
	found := false
	for _, rel := range tl.Relocs {
		if rel.Sym == wantSym {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("$typelinks missing %s for duplicate-TypeID local OpTypeAssert (relocs=%+v)", wantSym, tl.Relocs)
	}
}
