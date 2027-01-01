package staticdata_test

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/staticdata"
	"github.com/xgo-dev/llgo/types"
)

func findGlobal(cgu *lir.CGU, sym string) *lir.Global {
	for i := range cgu.Globals {
		if cgu.Globals[i].Sym == sym {
			return &cgu.Globals[i]
		}
	}
	return nil
}

// TestStaticdataStringOverridesShareFrozenL2GoIR verifies that applying
// different `-ldflags -X` StringOverrides ("A" vs "B") in Stage 6.1 staticdata
// on the EXACT SAME frozen L2 *goir.Package produces distinct backing data
// globals, relocation targets, and Go string header lengths across LP64,
// Wasm32, and ILP32 targets without mutating pkg.
func TestStaticdataStringOverridesShareFrozenL2GoIR(t *testing.T) {
	for _, tc := range []struct {
		name     string
		wordSize int64
		addrSize int64
	}{
		{"LP64", 8, 8},
		{"Wasm32", 8, 4},
		{"ILP32", 4, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pkg := goir.NewPackage("example.com/app", tc.wordSize, tc.addrSize)
			strT := pkg.AddBasicType(goir.TypeString)
			verG := goir.Global{Sym: "example.com/app.Version", TypeID: strT}
			verG.SetData([]byte("dev"))
			pkg.AddGlobal(verG)
			pkg.Freeze()

			cguA := lir.NewCGU("example.com/app", tc.addrSize)
			if err := staticdata.Lower(pkg, cguA, staticdata.Options{
				StringOverrides: map[string]string{"example.com/app.Version": "v1.0.0-alpha"},
			}); err != nil {
				t.Fatalf("Lower(A): %v", err)
			}
			if err := cguA.Verify(); err != nil {
				t.Fatalf("cguA.Verify(): %v", err)
			}

			cguB := lir.NewCGU("example.com/app", tc.addrSize)
			if err := staticdata.Lower(pkg, cguB, staticdata.Options{
				StringOverrides: map[string]string{"example.com/app.Version": "v2"},
			}); err != nil {
				t.Fatalf("Lower(B): %v", err)
			}
			if err := cguB.Verify(); err != nil {
				t.Fatalf("cguB.Verify(): %v", err)
			}

			// Verify frozen L2 GoIR was NOT mutated.
			if got := string(pkg.Global(0).DataCopy()); got != "dev" {
				t.Fatalf("frozen goir.Package global data mutated: got %q, want %q", got, "dev")
			}

			// Verify backing data globals and 2-word string headers.
			checkStr := func(cgu *lir.CGU, want string) {
				hdr := findGlobal(cgu, "example.com/app.Version")
				if hdr == nil {
					t.Fatal("missing string header global")
				}
				if int64(len(hdr.Data)) != 2*tc.wordSize {
					t.Fatalf("string header len = %d, want %d", len(hdr.Data), 2*tc.wordSize)
				}
				if len(hdr.Relocs) != 1 || hdr.Relocs[0].Offset != 0 || hdr.Relocs[0].Kind != lir.RelocAbsPtr {
					t.Fatalf("unexpected string header relocs: %+v", hdr.Relocs)
				}
				var gotLen uint64
				if tc.wordSize == 8 {
					gotLen = binary.LittleEndian.Uint64(hdr.Data[8:16])
				} else {
					gotLen = uint64(binary.LittleEndian.Uint32(hdr.Data[4:8]))
				}
				if gotLen != uint64(len(want)) {
					t.Fatalf("string header len field = %d, want %d", gotLen, len(want))
				}
				dataG := findGlobal(cgu, hdr.Relocs[0].Sym)
				if dataG == nil || !dataG.Const || string(dataG.Data) != want {
					t.Fatalf("backing data global = %+v, want Const data %q", dataG, want)
				}
			}
			checkStr(cguA, "v1.0.0-alpha")
			checkStr(cguB, "v2")

			hdrA := findGlobal(cguA, "example.com/app.Version")
			hdrB := findGlobal(cguB, "example.com/app.Version")
			if bytes.Equal(hdrA.Data, hdrB.Data) {
				t.Fatal("distinct -X overrides produced identical string header bytes")
			}
		})
	}
}

func TestStaticdataGlobalsTLSGLSEmbedAndInitPruning(t *testing.T) {
	pkg := goir.NewPackage("example.com/rt", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	u8 := pkg.AddBasicType(goir.TypeUint8)
	sliceU8 := pkg.AddSliceType(u8)

	// 1. TLS global (//llgointernal:tls)
	pkg.AddGlobal(goir.Global{
		Sym:     "example.com/rt.tlsSlot",
		TypeID:  i64,
		Storage: types.StorageTLS,
		Align:   8,
	})
	// 2. GLS global (//llgointernal:gls)
	pkg.AddGlobal(goir.Global{
		Sym:     "example.com/rt.glsSlot",
		TypeID:  i64,
		Storage: types.StorageGLS,
		Align:   8,
	})
	// 3. Static slice global with backing data
	slG := goir.Global{
		Sym:    "example.com/rt.table",
		TypeID: sliceU8,
		Const:  true,
	}
	slG.SetData([]byte{1, 2, 3, 4, 5})
	pkg.AddGlobal(slG)

	// 4. //go:embed blob
	eb := goir.EmbedBlob{Sym: "example.com/rt.embed$0", Name: "hello.txt"}
	eb.SetData([]byte("embedded payload"))
	pkg.AddEmbed(eb)

	// 5. Three package init symbols
	s0 := pkg.AddSymbol("example.com/rt.init.0")
	s1 := pkg.AddSymbol("example.com/rt.init.1")
	s2 := pkg.AddSymbol("example.com/rt.init.2")
	pkg.AddInitSym(s0)
	pkg.AddInitSym(s1)
	pkg.AddInitSym(s2)
	pkg.Freeze()

	// Case 1: Prune init stmt 1, keep 0 and 2.
	cgu := lir.NewCGU("example.com/rt", 8)
	if err := staticdata.Lower(pkg, cgu, staticdata.Options{
		PrunedInitStmts: []uint32{1},
	}); err != nil {
		t.Fatalf("Lower failed: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify failed: %v", err)
	}

	tlsG := findGlobal(cgu, "example.com/rt.tlsSlot")
	if tlsG == nil || !tlsG.IsTLS() {
		t.Fatalf("expected TLS global, got %+v", tlsG)
	}
	glsG := findGlobal(cgu, "example.com/rt.glsSlot")
	if glsG == nil || glsG.IsTLS() || glsG.Section != ".llgo.gls" {
		t.Fatalf("expected GLS global in .llgo.gls, got %+v", glsG)
	}
	slHdr := findGlobal(cgu, "example.com/rt.table")
	if slHdr == nil || len(slHdr.Relocs) != 1 {
		t.Fatalf("expected slice header global with backing reloc, got %+v", slHdr)
	}
	if gotLen := binary.LittleEndian.Uint64(slHdr.Data[8:16]); gotLen != 5 {
		t.Fatalf("slice len = %d, want 5", gotLen)
	}
	if slBack := findGlobal(cgu, slHdr.Relocs[0].Sym); slBack == nil || !bytes.Equal(slBack.Data, []byte{1, 2, 3, 4, 5}) {
		t.Fatalf("unexpected slice backing global: %+v", slBack)
	}
	embG := findGlobal(cgu, "example.com/rt.embed$0")
	if embG == nil || !embG.Const || string(embG.Data) != "embedded payload" {
		t.Fatalf("unexpected embed global: %+v", embG)
	}
	initTask := findGlobal(cgu, "example.com/rt..inittask")
	if initTask == nil {
		t.Fatal("missing ..inittask global")
	}
	if gotCount := binary.LittleEndian.Uint32(initTask.Data[4:8]); gotCount != 2 {
		t.Fatalf("inittask count = %d, want 2 (init.1 pruned)", gotCount)
	}
	if len(initTask.Relocs) != 2 || initTask.Relocs[0].Sym != "example.com/rt.init.0" || initTask.Relocs[1].Sym != "example.com/rt.init.2" {
		t.Fatalf("unexpected inittask relocs: %+v", initTask.Relocs)
	}

	// Case 2: SkipInit omits ..inittask completely.
	cguSkip := lir.NewCGU("example.com/rt", 8)
	if err := staticdata.Lower(pkg, cguSkip, staticdata.Options{SkipInit: true}); err != nil {
		t.Fatalf("Lower(SkipInit) failed: %v", err)
	}
	if err := cguSkip.Verify(); err != nil {
		t.Fatalf("cguSkip.Verify failed: %v", err)
	}
	if findGlobal(cguSkip, "example.com/rt..inittask") != nil {
		t.Fatal("SkipInit=true must omit ..inittask global")
	}

	// Case 3: Overriding a non-string global with -X returns an error.
	cguBad := lir.NewCGU("example.com/rt", 8)
	if err := staticdata.Lower(pkg, cguBad, staticdata.Options{
		StringOverrides: map[string]string{"example.com/rt.tlsSlot": "oops"},
	}); err == nil {
		t.Fatal("expected error when -X StringOverrides targets non-string global")
	}

	// Case 4: Empty string -X override emits zero-initialized string header with 0 relocs,
	// and HostLayout structs with custom padding lower with exact byte size.
	pkgHL := goir.NewPackage("example.com/hl", 8, 8)
	strT := pkgHL.AddBasicType(goir.TypeString)
	u8T := pkgHL.AddBasicType(goir.TypeUint8)
	u32T := pkgHL.AddBasicType(goir.TypeUint32)
	hlStruct := pkgHL.AddHostStructType("example.com/hl.Reg", 16, 8, []goir.FieldDesc{
		{Name: "Tag", TypeID: u8T, Offset: 0},
		{Name: "Val", TypeID: u32T, Offset: 8},
	})
	gEmpty := goir.Global{Sym: "example.com/hl.Banner", TypeID: strT}
	gEmpty.SetData([]byte("non-empty-default"))
	pkgHL.AddGlobal(gEmpty)
	gReg := goir.Global{Sym: "example.com/hl.Reg0", TypeID: hlStruct, Const: true}
	gReg.SetData(make([]byte, 16))
	pkgHL.AddGlobal(gReg)
	pkgHL.Freeze()

	cguHL := lir.NewCGU("example.com/hl", 8)
	if err := staticdata.Lower(pkgHL, cguHL, staticdata.Options{
		StringOverrides: map[string]string{"example.com/hl.Banner": ""},
	}); err != nil {
		t.Fatalf("Lower(HostLayout + empty -X): %v", err)
	}
	if err := cguHL.Verify(); err != nil {
		t.Fatalf("cguHL.Verify(): %v", err)
	}
	if bHdr := findGlobal(cguHL, "example.com/hl.Banner"); bHdr == nil || len(bHdr.Relocs) != 0 || len(bHdr.Data) != 0 {
		t.Fatalf("empty -X override expected zero-init string header, got %+v", bHdr)
	}
	if rG := findGlobal(cguHL, "example.com/hl.Reg0"); rG == nil || cguHL.Type(rG.TypeID).Size() != 16 {
		t.Fatalf("HostLayout global size mismatch: %+v", rG)
	}
}

func TestStaticdataInitTaskStrideAcrossTargetsAndAddrSizeCheck(t *testing.T) {
	for _, tc := range []struct {
		name      string
		wordSize  int64
		addrSize  int64
		wantSize  int64
		wantOff0  int64
		wantOff1  int64
		wantAlign int32
	}{
		{"LP64", 8, 8, 24, 8, 16, 8},
		{"Wasm32", 8, 4, 24, 8, 16, 8},
		{"ILP32", 4, 4, 16, 8, 12, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pkg := goir.NewPackage("example.com/init", tc.wordSize, tc.addrSize)
			pkg.AddInitSym(pkg.AddSymbol("example.com/init.0"))
			pkg.AddInitSym(pkg.AddSymbol("example.com/init.1"))
			pkg.Freeze()

			cgu := lir.NewCGU("example.com/init", tc.addrSize)
			if err := staticdata.Lower(pkg, cgu, staticdata.Options{}); err != nil {
				t.Fatalf("Lower(%s): %v", tc.name, err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify(%s): %v", tc.name, err)
			}
			it := findGlobal(cgu, "example.com/init..inittask")
			if it == nil {
				t.Fatal("missing ..inittask global")
			}
			if got := cgu.Type(it.TypeID).Size(); got != tc.wantSize {
				t.Fatalf("inittask type size = %d, want %d", got, tc.wantSize)
			}
			if it.Align != tc.wantAlign {
				t.Fatalf("inittask align = %d, want %d", it.Align, tc.wantAlign)
			}
			if len(it.Relocs) != 2 || it.Relocs[0].Offset != tc.wantOff0 || it.Relocs[1].Offset != tc.wantOff1 {
				t.Fatalf("inittask relocs = %+v, want offsets (%d, %d)", it.Relocs, tc.wantOff0, tc.wantOff1)
			}
		})
	}

	// Mismatched pkg.AddrSize vs CGU.AddrSize must return an error.
	pkg4 := goir.NewPackage("example.com/mismatch", 8, 4)
	pkg4.Freeze()
	cgu8 := lir.NewCGU("example.com/mismatch", 8)
	if err := staticdata.Lower(pkg4, cgu8, staticdata.Options{}); err == nil {
		t.Fatal("expected error when pkg.AddrSize (4) disagrees with CGU.AddrSize (8)")
	}
}

func TestLowerDisableTLS(t *testing.T) {
	pkg := goir.NewPackage("runtime", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	pkg.AddGlobal(goir.Global{
		Sym:     "runtime.gTLS",
		TypeID:  i64T,
		Storage: types.StorageTLS,
	})
	pkg.Freeze()

	cguNative := lir.NewCGU("runtime", 8)
	if err := staticdata.Lower(pkg, cguNative, staticdata.Options{DisableTLS: false}); err != nil {
		t.Fatalf("Lower(DisableTLS=false): %v", err)
	}
	gNative := findGlobal(cguNative, "runtime.gTLS")
	if gNative == nil || gNative.TLSModel != lir.TLSInitialExec {
		t.Fatalf("expected TLSInitialExec when DisableTLS=false, got %+v", gNative)
	}

	cguNoTLS := lir.NewCGU("runtime", 8)
	if err := staticdata.Lower(pkg, cguNoTLS, staticdata.Options{DisableTLS: true}); err != nil {
		t.Fatalf("Lower(DisableTLS=true): %v", err)
	}
	gNoTLS := findGlobal(cguNoTLS, "runtime.gTLS")
	if gNoTLS == nil || gNoTLS.TLSModel != lir.TLSNone {
		t.Fatalf("expected TLSNone when DisableTLS=true, got %+v", gNoTLS)
	}

	// Cross-package //go:linkname alias to runtime.gTLS must emit an external
	// TLS declaration (never a non-TLS weak definition that causes ELF ld.lld
	// TLS attribute mismatch).
	mainPkg := goir.NewPackage("main", 8, 8)
	mI64 := mainPkg.AddBasicType(goir.TypeInt64)
	mainPkg.AddGlobal(goir.Global{
		Sym:    "runtime.gTLS",
		TypeID: mI64,
	})
	mainPkg.Freeze()

	cguMainNative := lir.NewCGU("main", 8)
	if err := staticdata.Lower(mainPkg, cguMainNative, staticdata.Options{DisableTLS: false}); err != nil {
		t.Fatalf("Lower(main, DisableTLS=false): %v", err)
	}
	gMainNative := findGlobal(cguMainNative, "runtime.gTLS")
	if gMainNative == nil || !gMainNative.ExternDecl || gMainNative.Linkage != lir.LinkExternal || gMainNative.TLSModel != lir.TLSInitialExec {
		t.Fatalf("main linkname runtime.gTLS (native) = %+v, want ExternDecl+LinkExternal+TLSInitialExec", gMainNative)
	}

	// Static relocations targeting runtime.gTLS must be rejected even on slice
	// header globals (before emitSliceGlobal early returns).
	badSlicePkg := goir.NewPackage("main", 8, 8)
	u8T := badSlicePkg.AddBasicType(goir.TypeUint8)
	slT := badSlicePkg.AddSliceType(u8T)
	gSl := goir.Global{Sym: "main.badSlice", TypeID: slT}
	gSl.SetData(make([]byte, 24))
	gSl.SetRelocs([]goir.GlobalReloc{{Offset: 0, Sym: "runtime.gTLS"}})
	badSlicePkg.AddGlobal(gSl)
	badSlicePkg.Freeze()
	cguBadSlice := lir.NewCGU("main", 8)
	if err := staticdata.Lower(badSlicePkg, cguBadSlice, staticdata.Options{DisableTLS: false}); err == nil {
		t.Fatal("staticdata.Lower must reject slice global with static runtime.gTLS reloc")
	} else if !bytes.Contains([]byte(err.Error()), []byte("runtime.gTLS")) {
		t.Fatalf("unexpected error for slice runtime.gTLS reloc: %v", err)
	}

	cguMainNoTLS := lir.NewCGU("main", 8)
	if err := staticdata.Lower(mainPkg, cguMainNoTLS, staticdata.Options{DisableTLS: true}); err != nil {
		t.Fatalf("Lower(main, DisableTLS=true): %v", err)
	}
	gMainNoTLS := findGlobal(cguMainNoTLS, "runtime.gTLS")
	if gMainNoTLS == nil || !gMainNoTLS.ExternDecl || gMainNoTLS.Linkage != lir.LinkExternal || gMainNoTLS.TLSModel != lir.TLSNone {
		t.Fatalf("main linkname runtime.gTLS (DisableTLS) = %+v, want ExternDecl+LinkExternal+TLSNone", gMainNoTLS)
	}
}

func TestStaticdataElemCountInternalAndPreEncodedSliceAcrossTargets(t *testing.T) {
	for _, tc := range []struct {
		name     string
		wordSize int64
		addrSize int64
	}{
		{"LP64", 8, 8},
		{"Wasm32", 8, 4},
		{"ILP32", 4, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pkg := goir.NewPackage("example.com/comp", tc.wordSize, tc.addrSize)
			u16T := pkg.AddBasicType(goir.TypeUint16)
			sliceU16T := pkg.AddSliceType(u16T)
			ptrU16T := pkg.AddPointerType(u16T)

			arrG := goir.Global{
				Sym:       "example.com/comp.$static.0",
				TypeID:    u16T,
				ElemCount: 3,
				Internal:  true,
			}
			arrG.SetData([]byte{1, 0, 2, 0, 3, 0})
			pkg.AddGlobal(arrG)

			// Pre-encoded 3-word slice header relocating to the ElemCount backing global.
			slData := make([]byte, 3*tc.wordSize)
			if tc.wordSize == 8 {
				binary.LittleEndian.PutUint64(slData[8:16], 3)
				binary.LittleEndian.PutUint64(slData[16:24], 3)
			} else {
				binary.LittleEndian.PutUint32(slData[4:8], 3)
				binary.LittleEndian.PutUint32(slData[8:12], 3)
			}
			slG := goir.Global{Sym: "example.com/comp.Items", TypeID: sliceU16T}
			slG.SetData(slData)
			slG.SetRelocs([]goir.GlobalReloc{{Offset: 0, Sym: arrG.Sym}})
			pkg.AddGlobal(slG)

			ptrG := goir.Global{Sym: "example.com/comp.Second", TypeID: ptrU16T}
			ptrG.SetData(make([]byte, tc.wordSize))
			ptrG.SetRelocs([]goir.GlobalReloc{{Offset: 0, Sym: arrG.Sym, Addend: 2}})
			pkg.AddGlobal(ptrG)
			pkg.Freeze()

			cgu := lir.NewCGU("example.com/comp", tc.addrSize)
			if err := staticdata.Lower(pkg, cgu, staticdata.Options{}); err != nil {
				t.Fatalf("Lower(%s): %v", tc.name, err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify(%s): %v", tc.name, err)
			}
			lgArr := findGlobal(cgu, arrG.Sym)
			if lgArr == nil || lgArr.Linkage != lir.LinkPrivate || lgArr.Vis != lir.VisHidden || lgArr.Const {
				t.Fatalf("backing array global mismatch: %+v", lgArr)
			}
			if gotSz := cgu.Type(lgArr.TypeID).Size(); gotSz != 6 {
				t.Fatalf("backing array LIR type size = %d, want 6", gotSz)
			}
			lgSl := findGlobal(cgu, slG.Sym)
			if lgSl == nil || len(lgSl.Relocs) != 1 || lgSl.Relocs[0].Sym != arrG.Sym {
				t.Fatalf("pre-encoded slice global mismatch: %+v", lgSl)
			}
			if findGlobal(cgu, slG.Sym+"$slicedata") != nil {
				t.Fatal("pre-encoded slice header must not synthesize duplicate $slicedata")
			}
		})
	}

	// Negative ElemCount must be rejected by staticdata.Lower.
	pkgNeg := goir.NewPackage("example.com/neg", 8, 8)
	u8T := pkgNeg.AddBasicType(goir.TypeUint8)
	pkgNeg.AddGlobal(goir.Global{Sym: "example.com/neg.Bad", TypeID: u8T, ElemCount: -2})
	if err := staticdata.Lower(pkgNeg, lir.NewCGU("example.com/neg", 8), staticdata.Options{}); err == nil {
		t.Fatal("expected staticdata.Lower to reject negative ElemCount")
	}
}

func TestStaticdataInternalPreEncodedStringAndSliceBoxes(t *testing.T) {
	pkg := goir.NewPackage("example.com/ibox", 8, 8)
	u8T := pkg.AddBasicType(goir.TypeUint8)
	strT := pkg.AddBasicType(goir.TypeString)
	slU8T := pkg.AddSliceType(u8T)

	// Backing UTF-8 bytes for boxed errorString("send on closed channel").
	const msg = "send on closed channel"
	msgBytes := goir.Global{
		Sym:       "example.com/ibox.$static.0",
		TypeID:    u8T,
		ElemCount: int64(len(msg)),
		Const:     true,
		Internal:  true,
		Align:     1,
	}
	msgBytes.SetData([]byte(msg))
	pkg.AddGlobal(msgBytes)

	// Synthetic Internal boxed errorString holding pre-encoded 16B header + reloc.
	hdrNonEmpty := make([]byte, 16)
	binary.LittleEndian.PutUint64(hdrNonEmpty[8:16], uint64(len(msg)))
	boxNonEmpty := goir.Global{
		Sym:      "example.com/ibox.$static.1",
		TypeID:   strT,
		Const:    true,
		Internal: true,
		Align:    8,
	}
	boxNonEmpty.SetData(hdrNonEmpty)
	boxNonEmpty.SetRelocs([]goir.GlobalReloc{{Offset: 0, Sym: msgBytes.Sym}})
	pkg.AddGlobal(boxNonEmpty)

	// Synthetic Internal boxed empty string holding 16 zero bytes and 0 relocs.
	boxEmpty := goir.Global{
		Sym:      "example.com/ibox.$static.2",
		TypeID:   strT,
		Const:    true,
		Internal: true,
		Align:    8,
	}
	boxEmpty.SetData(make([]byte, 16))
	pkg.AddGlobal(boxEmpty)

	// Synthetic Internal boxed nil slice holding 24 zero bytes and 0 relocs.
	boxNilSlice := goir.Global{
		Sym:      "example.com/ibox.$static.3",
		TypeID:   slU8T,
		Const:    true,
		Internal: true,
		Align:    8,
	}
	boxNilSlice.SetData(make([]byte, 24))
	pkg.AddGlobal(boxNilSlice)
	pkg.Freeze()

	cgu := lir.NewCGU("example.com/ibox", 8)
	if err := staticdata.Lower(pkg, cgu, staticdata.Options{}); err != nil {
		t.Fatalf("staticdata.Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	gNE := findGlobal(cgu, boxNonEmpty.Sym)
	if gNE == nil || gNE.Linkage != lir.LinkPrivate || !gNE.Const || len(gNE.Data) != 16 || len(gNE.Relocs) != 1 || gNE.Relocs[0].Sym != msgBytes.Sym {
		t.Fatalf("boxed non-empty errorString lowered wrongly: %+v", gNE)
	}
	if gotLen := binary.LittleEndian.Uint64(gNE.Data[8:16]); gotLen != uint64(len(msg)) {
		t.Fatalf("boxed errorString len = %d, want %d", gotLen, len(msg))
	}
	if findGlobal(cgu, boxNonEmpty.Sym+"$strdata") != nil {
		t.Fatal("Internal boxed string must not be re-wrapped by emitStringGlobal ($strdata)")
	}

	gEmp := findGlobal(cgu, boxEmpty.Sym)
	if gEmp == nil || gEmp.Linkage != lir.LinkPrivate || len(gEmp.Data) != 16 || len(gEmp.Relocs) != 0 {
		t.Fatalf("boxed empty string lowered wrongly: %+v", gEmp)
	}
	if !bytes.Equal(gEmp.Data, make([]byte, 16)) || findGlobal(cgu, boxEmpty.Sym+"$strdata") != nil {
		t.Fatalf("boxed empty string must remain 16 zero bytes with no $strdata: %+v", gEmp)
	}

	gNilSl := findGlobal(cgu, boxNilSlice.Sym)
	if gNilSl == nil || gNilSl.Linkage != lir.LinkPrivate || len(gNilSl.Data) != 24 || len(gNilSl.Relocs) != 0 {
		t.Fatalf("boxed nil slice lowered wrongly: %+v", gNilSl)
	}
	if !bytes.Equal(gNilSl.Data, make([]byte, 24)) || findGlobal(cgu, boxNilSlice.Sym+"$slicedata") != nil {
		t.Fatalf("boxed nil slice must remain 24 zero bytes with no $slicedata: %+v", gNilSl)
	}
}
