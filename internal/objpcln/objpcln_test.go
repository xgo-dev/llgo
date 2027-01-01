package objpcln

import (
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"debug/pe"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

func TestFormatGoFuncNameAndClassifyFlags(t *testing.T) {
	for _, tc := range []struct {
		cguID, sym, want string
	}{
		{"llgo.entry.main", "main", "runtime.main"},
		{"main", "(*example.com/pkg.Box).Record", "example.com/pkg.(*Box).Record"},
		{"main", "(example.com/pkg.Box).Val", "example.com/pkg.Box.Val"},
		{"main", "main.main$func1", "main.main.func1"},
		{"main", "main.main$func1$func2", "main.main.func1.2"},
		{"main", "example.com/pkg.Run$resume", "example.com/pkg.Run"},
		{"main", "example.com/pkg.Run$coro$rescoro", "example.com/pkg.Run"},
		{"main", "example.com/pkg.Kernel.__llgo_fmv_guard_avx2", "example.com/pkg.Kernel"},
		{"main", "(*example.com/pkg.Box).Eval.__llgo_fmv_guard_base", "example.com/pkg.(*Box).Eval"},
		{"main", "example.com/pkg.Big$outline#0", "example.com/pkg.Big"},
		{"main", "example.com/pkg.Big$outline#12$resume", "example.com/pkg.Big"},
		{"main", "(*example.com/pkg.Box).Big$outline#3", "example.com/pkg.(*Box).Big"},
		{"main", "main.main$func1$outline#2", "main.main.func1"},
		{"main", "example.com/pkg.init$p0", "example.com/pkg.init"},
		{"main", "example.com/pkg.init$p14", "example.com/pkg.init"},
	} {
		if got := FormatGoFuncName(tc.cguID, tc.sym); got != tc.want {
			t.Errorf("FormatGoFuncName(%q, %q) = %q, want %q", tc.cguID, tc.sym, got, tc.want)
		}
	}

	if got := ClassifyFlags("llgo.entry.main", "main"); got != FlagMainEntry {
		t.Fatalf("ClassifyFlags(main entry) = %#x, want %#x", got, FlagMainEntry)
	}
	for _, skipSym := range []string{
		"runtime.ehRaisePanicVal",
		"runtime.rtCallRawFn0",
		"runtime.rtCallRawFn1",
		"runtime.rtCallFuncVal0",
		"runtime.rtCallResume",
		"runtime.rtStepGRunInitial",
		"runtime.rtStepGResume",
		"runtime.rtRunCoroChain",
		"runtime.rtStepG",
		"runtime.rtRunMain",
	} {
		if got := ClassifyFlags("pkg", skipSym); got != FlagSkip {
			t.Fatalf("ClassifyFlags(%q) = %#x, want FlagSkip", skipSym, got)
		}
	}
	for _, nonSkipSym := range []string{
		"runtime.rtWorkerLoop",
		"runtime.rtWorkerEntry",
		"main.worker.$deferChain",
		"main.worker.$deferChain$resume",
		"main.f$deferUnwind",
		"main.g$resumeUnwind",
		"main.f$deferUnwind$resume",
	} {
		if got := ClassifyFlags("runtime", nonSkipSym); got&FlagSkip != 0 {
			t.Fatalf("ClassifyFlags(%q) = %#x, must not set FlagSkip", nonSkipSym, got)
		}
	}
	if got := ClassifyFlags("runtime", "runtime.rtCoroRunInitial"); got != FlagCoroBoundary {
		t.Fatalf("ClassifyFlags(runtime, rtCoroRunInitial) = %#x, want FlagCoroBoundary", got)
	}
	if got := ClassifyFlags("main", "runtime.rtCoroRunInitial$sb$resume"); got&FlagCoroBoundary != 0 {
		t.Fatalf("ClassifyFlags(main, runtime.rtCoroRunInitial$sb$resume) = %#x, must not set FlagCoroBoundary", got)
	}
}

func TestBuildCGUFuncMapWrapperFlags(t *testing.T) {
	cgu := lir.NewCGU("example.com/pkg", 8)
	cgu.Debug = &lir.DebugInfo{}
	voidSig := lir.FuncSig{}

	addFn := func(sym string, line uint32, attr lir.FuncAttr) {
		fn := cgu.AddFunc(lir.FuncSpec{Sym: sym, Sig: voidSig, Attr: attr})
		b0 := fn.AddBlock()
		fn.SetBlock(b0, lir.BlockRet, nil, nil)
		if line > 0 {
			fn.DebugMeta = &lir.FuncDebugMeta{Loc: lir.SrcLoc{Line: line}}
		}
	}
	addFn("rtti.promoted.example.com/pkg.Wrap.Catch", 0, lir.AttrWrapper)
	addFn("rtti.promoted.fake", 0, 0)
	addFn("(*example.com/pkg.Wrap).Catch", 0, 0)
	addFn("example.com/pkg.SingleBody$sb$resume", 10, lir.AttrWrapper)
	addFn("example.com/pkg.WrapThunk$mval1$resume", 10, lir.AttrWrapper)
	addFn("example.com/pkg.Real.$deferChain", 0, lir.AttrWrapper)
	addFn("example.com/pkg.Fake.$deferChain", 10, 0)
	addFn("example.com/pkg.Real$deferUnwind$resume", 0, lir.AttrWrapper)
	addFn("example.com/pkg.Fake$deferUnwind$resume", 10, 0)
	addFn("example.com/pkg.DualBody$resume", 10, 0)
	addFn("(*example.com/pkg.Wrap).UserMethod", 42, 0)
	addFn("(*example.com/pkg.Wrap).UserMethod$func1", 0, 0)
	addFn("example.com/pkg.Big$outline#0", 25, lir.AttrNoInline)
	addFn("example.com/pkg.Big$outline#0$sb$resume", 25, lir.AttrWrapper)
	addFn("example.com/pkg.init$p0", 12, lir.AttrNoInline)
	fnOutRes := cgu.AddFunc(lir.FuncSpec{Sym: "example.com/pkg.Big$outline#1$resume", OwnerSym: "example.com/pkg.Big$outline#1", Sig: voidSig})
	fnOutRes.SetBlock(fnOutRes.AddBlock(), lir.BlockRet, nil, nil)
	// Renamed defer-unwind resume companion (F$deferUnwind$c1$resume) gets FlagSkip via OwnerSym + AttrWrapper.
	fnUnwC1 := cgu.AddFunc(lir.FuncSpec{Sym: "example.com/pkg.F$deferUnwind$c1$resume", OwnerSym: "example.com/pkg.F$deferUnwind", Sig: voidSig, Attr: lir.AttrWrapper})
	fnUnwC1.SetBlock(fnUnwC1.AddBlock(), lir.BlockRet, nil, nil)
	// Dual-body resume of user linknamed "example.com/pkg.F$sb": OwnerSym
	// preserves "example.com/pkg.F$sb" instead of suffix-guessing "example.com/pkg.F".
	fnSB := cgu.AddFunc(lir.FuncSpec{Sym: "example.com/pkg.F$sb$resume", OwnerSym: "example.com/pkg.F$sb", Sig: voidSig})
	fnSB.SetBlock(fnSB.AddBlock(), lir.BlockRet, nil, nil)

	m := buildCGUFuncMap(FormatMachO, 8, cgu)
	if meta, ok := m["_example.com/pkg.F$sb$resume"]; !ok || meta.goName != "example.com/pkg.F$sb" || meta.flags&(FlagWrapper|FlagSkip) != 0 {
		t.Fatalf("F$sb$resume meta = (%+v, ok=%v), want goName=example.com/pkg.F$sb without FlagWrapper/FlagSkip", meta, ok)
	}
	if meta, ok := m["_rtti.promoted.fake"]; !ok || meta.flags&FlagWrapper != 0 {
		t.Fatalf("unmarked rtti.promoted.fake meta = (%+v, ok=%v), must not set FlagWrapper", meta, ok)
	}
	if meta, ok := m["_example.com/pkg.Real.$deferChain"]; !ok || meta.flags&(FlagWrapper|FlagSkip) != (FlagWrapper|FlagSkip) {
		t.Fatalf("compiler Real.$deferChain meta = (%+v, ok=%v), want FlagWrapper|FlagSkip", meta, ok)
	}
	if meta, ok := m["_example.com/pkg.Fake.$deferChain"]; !ok || meta.flags&(FlagWrapper|FlagSkip) != 0 {
		t.Fatalf("unmarked Fake.$deferChain meta = (%+v, ok=%v), must not set FlagWrapper or FlagSkip", meta, ok)
	}
	if meta, ok := m["_example.com/pkg.Real$deferUnwind$resume"]; !ok || meta.flags&(FlagWrapper|FlagSkip) != (FlagWrapper|FlagSkip) {
		t.Fatalf("compiler Real$deferUnwind$resume meta = (%+v, ok=%v), want FlagWrapper|FlagSkip", meta, ok)
	}
	if meta, ok := m["_example.com/pkg.Fake$deferUnwind$resume"]; !ok || meta.flags&(FlagWrapper|FlagSkip) != 0 {
		t.Fatalf("unmarked Fake$deferUnwind$resume meta = (%+v, ok=%v), must not set FlagWrapper or FlagSkip", meta, ok)
	}
	if meta, ok := m["_example.com/pkg.F$deferUnwind$c1$resume"]; !ok || meta.flags&(FlagWrapper|FlagSkip) != (FlagWrapper|FlagSkip) {
		t.Fatalf("renamed F$deferUnwind$c1$resume meta = (%+v, ok=%v), want FlagWrapper|FlagSkip", meta, ok)
	}
	for _, sym := range []string{"_rtti.promoted.example.com/pkg.Wrap.Catch", "_(*example.com/pkg.Wrap).Catch", "_example.com/pkg.SingleBody$sb$resume", "_example.com/pkg.WrapThunk$mval1$resume"} {
		meta, ok := m[sym]
		if !ok {
			t.Fatalf("missing metadata for %s", sym)
		}
		if meta.flags&FlagWrapper == 0 {
			t.Fatalf("%s flags = %#x, want FlagWrapper set", sym, meta.flags)
		}
		if strings.HasSuffix(sym, "$sb$resume") && meta.flags&FlagSkip == 0 {
			t.Fatalf("%s flags = %#x, want FlagSkip set for single-body resume trampoline", sym, meta.flags)
		}
		if strings.HasSuffix(sym, "$mval1$resume") && meta.flags&FlagSkip != 0 {
			t.Fatalf("%s flags = %#x, want FlagSkip clear for dual-body wrapper continuation", sym, meta.flags)
		}
	}
	for _, sym := range []string{"_(*example.com/pkg.Wrap).UserMethod", "_(*example.com/pkg.Wrap).UserMethod$func1", "_example.com/pkg.DualBody$resume"} {
		meta, ok := m[sym]
		if !ok {
			t.Fatalf("missing metadata for %s", sym)
		}
		if meta.flags&FlagWrapper != 0 {
			t.Fatalf("%s flags = %#x, want FlagWrapper clear", sym, meta.flags)
		}
		if meta.flags&FlagSkip != 0 {
			t.Fatalf("%s flags = %#x, want FlagSkip clear", sym, meta.flags)
		}
		if meta.flags&FlagOutline != 0 {
			t.Fatalf("%s flags = %#x, want FlagOutline clear", sym, meta.flags)
		}
	}
	if meta, ok := m["_example.com/pkg.Big$outline#0"]; !ok || meta.goName != "example.com/pkg.Big" || meta.flags&FlagOutline == 0 || meta.flags&FlagSkip != 0 {
		t.Fatalf("Big$outline#0 meta = (%+v, ok=%v), want goName=example.com/pkg.Big with FlagOutline and without FlagSkip", meta, ok)
	}
	if meta, ok := m["_example.com/pkg.Big$outline#1$resume"]; !ok || meta.goName != "example.com/pkg.Big" || meta.flags&FlagOutline == 0 || meta.flags&FlagSkip != 0 {
		t.Fatalf("Big$outline#1$resume meta = (%+v, ok=%v), want goName=example.com/pkg.Big with FlagOutline and without FlagSkip", meta, ok)
	}
	if meta, ok := m["_example.com/pkg.Big$outline#0$sb$resume"]; !ok || meta.flags&FlagSkip == 0 || meta.flags&FlagOutline != 0 {
		t.Fatalf("Big$outline#0$sb$resume meta = (%+v, ok=%v), want FlagSkip without FlagOutline", meta, ok)
	}
	if meta, ok := m["_example.com/pkg.init$p0"]; !ok || meta.goName != "example.com/pkg.init" || meta.flags&FlagOutline == 0 {
		t.Fatalf("init$p0 meta = (%+v, ok=%v), want goName=example.com/pkg.init with FlagOutline", meta, ok)
	}

	// Verify Subprograms line fallback works identically after dwarfgen clears fn.DebugMeta.
	cguSub := lir.NewCGU("example.com/pkg", 8)
	cguSub.Debug = &lir.DebugInfo{
		Subprograms: []lir.DebugSubprogram{
			{Sym: "(*example.com/pkg.Wrap).UserMethod", IsDefined: true, Line: 42},
			{Sym: "(*example.com/pkg.Wrap).Catch", IsDefined: true, Line: 0},
		},
	}
	for _, sym := range []string{"(*example.com/pkg.Wrap).UserMethod", "(*example.com/pkg.Wrap).Catch"} {
		fn := cguSub.AddFunc(lir.FuncSpec{Sym: sym, Sig: voidSig})
		fn.SetBlock(fn.AddBlock(), lir.BlockRet, nil, nil)
	}
	mSub := buildCGUFuncMap(FormatMachO, 8, cguSub)
	if meta := mSub["_(*example.com/pkg.Wrap).UserMethod"]; meta.flags&FlagWrapper != 0 {
		t.Fatalf("UserMethod with Subprogram line=42 and nil DebugMeta unexpectedly got FlagWrapper: %+v", meta)
	}
	if meta := mSub["_(*example.com/pkg.Wrap).Catch"]; meta.flags&FlagWrapper == 0 {
		t.Fatalf("Catch wrapper with Subprogram line=0 and nil DebugMeta missing FlagWrapper: %+v", meta)
	}
}

func TestPayloadUnitAndExternalContainerRoundTrip(t *testing.T) {
	rec1 := &FuncRecord{
		AsmSym:  "_main.alpha",
		OrigSym: "main.alpha",
		GoName:  "main.alpha",
		FnSize:  0x40,
		Flags:   0,
	}
	f0 := rec1.InternFile("./main.go")
	rec1.Lines = []LineEntry{{PCOff: 0, FileIdx: f0, Line: 10}, {PCOff: 12, FileIdx: f0, Line: 10}, {PCOff: 24, FileIdx: f0, Line: 15}}
	inl0 := rec1.InternInlName("main.inlineLeaf")
	rec1.InlRanges = []InlinedSite{{StartOff: 8, EndOff: 20, NameIdx: inl0, CallFileIdx: f0, CallLine: 11, ParentIdx: -1}}

	rec2 := &FuncRecord{
		AsmSym:  "_main",
		OrigSym: "main",
		GoName:  "runtime.main",
		FnSize:  0x20,
		Flags:   FlagMainEntry,
	}

	p1 := EncodePayload(rec1)
	if err := ValidatePayload(p1); err != nil {
		t.Fatalf("ValidatePayload(rec1): %v", err)
	}
	if err := ValidatePayload(p1[:len(p1)-1]); err == nil {
		t.Fatal("expected ValidatePayload to reject truncated payload")
	}

	unit := EncodeUnit([]*FuncRecord{rec1, rec2})
	decoded, err := DecodeUnit(unit)
	if err != nil || len(decoded) != 2 || decoded[0].GoName != "main.alpha" || decoded[1].Flags != FlagMainEntry {
		t.Fatalf("DecodeUnit = (%+v, %v)", decoded, err)
	}

	fakeBin := []byte("fake-executable-bytes-v1")
	binFP := sha256.Sum256(fakeBin)
	linkedSyms := map[string]LinkedSymbol{
		"_main.alpha":         {Addr: 0x100004000, Size: 0x44},
		"_main":               {Addr: 0x100004100, Size: 0x20},
		"_" + AnchorSymbol:    {Addr: 0x100003f00, Size: 0x10},
		"_dead.stripped.func": {Addr: 0x100005000, Size: 0x10},
	}

	sidecar, err := BuildExternalPCLNWithFingerprint(binFP, linkedSyms, [][]byte{unit}, ExternalOptions{
		GOOS:    "darwin",
		GOARCH:  "arm64",
		PtrSize: 8,
	})
	if err != nil {
		t.Fatalf("BuildExternalPCLNWithFingerprint: %v", err)
	}

	hdr, entries, payloads, err := ParseAndVerifyExternalPCLN(sidecar, fakeBin)
	if err != nil {
		t.Fatalf("ParseAndVerifyExternalPCLN: %v", err)
	}
	if hdr.AnchorPC != 0x100003f00 || len(entries) != 2 || len(payloads) == 0 {
		t.Fatalf("unexpected parsed header/entries: hdr=%+v entries=%+v", hdr, entries)
	}
	if entries[0].LinkedPC != 0x100004000 || entries[0].FnSize != 0x44 || entries[1].LinkedPC != 0x100004100 {
		t.Fatalf("unexpected sorted entries: %+v", entries)
	}

	// Corrupt byte fails checksum.
	tampered := bytes.Clone(sidecar)
	tampered[ExternalHeaderSize+4] ^= 0xff
	if _, _, _, err := ParseAndVerifyExternalPCLN(tampered, fakeBin); err == nil {
		t.Fatal("expected tampered sidecar to fail verification")
	}
	// Stale binary fails fingerprint check.
	if _, _, _, err := ParseAndVerifyExternalPCLN(sidecar, []byte("different-binary")); err == nil {
		t.Fatal("expected stale sidecar to fail fingerprint verification")
	}
	// Truncated file fails.
	if _, _, _, err := ParseAndVerifyExternalPCLN(sidecar[:len(sidecar)-5], fakeBin); err == nil {
		t.Fatal("expected truncated sidecar to fail verification")
	}

	sidecarPath := filepath.Join(t.TempDir(), "app.pclntab")
	if err := WriteExternalPCLN(sidecarPath, sidecar); err != nil {
		t.Fatalf("WriteExternalPCLN: %v", err)
	}
	diskBytes, err := os.ReadFile(sidecarPath)
	if err != nil || !bytes.Equal(diskBytes, sidecar) {
		t.Fatalf("atomic WriteExternalPCLN round-trip failed: err=%v", err)
	}
}

func TestDecodeUnitRejectsOversizedCount(t *testing.T) {
	for _, count := range []uint32{0xFFFFFFFF, 1000, 2} {
		raw := make([]byte, 12+24)
		copy(raw[:8], unitMagic[:])
		binary.LittleEndian.PutUint32(raw[8:12], count)
		_, err := DecodeUnit(raw)
		if err == nil || !strings.Contains(err.Error(), "exceeds remaining") {
			t.Fatalf("DecodeUnit(count=%#x) err = %v, want bounds error", count, err)
		}
	}
}

func TestBinaryBuildIDFingerprints(t *testing.T) {
	le := binary.LittleEndian

	// Synthetic 64-bit Mach-O with LC_UUID.
	wantUUID := [16]byte{0x10, 0x20, 0x30, 0x40, 0x50, 0x60, 0x70, 0x80, 0x90, 0xa0, 0xb0, 0xc0, 0xd0, 0xe0, 0xf0, 0x01}
	machoBin := make([]byte, 32+24)
	le.PutUint32(machoBin[0:4], 0xfeedfacf)
	le.PutUint32(machoBin[16:20], 1)  // ncmds
	le.PutUint32(machoBin[20:24], 24) // sizeofcmds
	le.PutUint32(machoBin[32:36], 0x1b)
	le.PutUint32(machoBin[36:40], 24)
	copy(machoBin[40:56], wantUUID[:])

	gotUUID, ok := ExtractMachOUUID(machoBin)
	if !ok || gotUUID != wantUUID {
		t.Fatalf("ExtractMachOUUID = (%x, %v), want (%x, true)", gotUUID, ok, wantUUID)
	}
	machoPath := filepath.Join(t.TempDir(), "app_macho")
	if err := os.WriteFile(machoPath, machoBin, 0o600); err != nil {
		t.Fatal(err)
	}
	fp, fpKind, err := ReadBinaryFingerprint(machoPath)
	if err != nil || fpKind != ExternalFPMachOUUID || !bytes.Equal(fp[:16], wantUUID[:]) {
		t.Fatalf("ReadBinaryFingerprint(macho) = (%x, %d, %v)", fp, fpKind, err)
	}
	scMacho, err := BuildExternalPCLN(machoPath, nil, nil, ExternalOptions{GOOS: "darwin", GOARCH: "arm64", PtrSize: 8})
	if err != nil {
		t.Fatalf("BuildExternalPCLN(macho): %v", err)
	}
	hdrM, _, _, err := ParseAndVerifyExternalPCLN(scMacho, machoBin)
	if err != nil || ExternalFingerprintKind(hdrM.Flags) != ExternalFPMachOUUID {
		t.Fatalf("ParseAndVerifyExternalPCLN(macho) = (%+v, %v)", hdrM, err)
	}
	otherMacho := bytes.Clone(machoBin)
	otherMacho[40] ^= 0xff
	if _, _, _, err := ParseAndVerifyExternalPCLN(scMacho, otherMacho); err == nil {
		t.Fatal("expected Mach-O LC_UUID mismatch to fail verification")
	}

	// Synthetic 64-bit ELF with PT_NOTE containing NT_GNU_BUILD_ID.
	wantID := []byte{0xaa, 0xbb, 0xcc, 0xdd, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	noteOff := uint64(64 + 56)
	noteSize := uint64(16 + len(wantID))
	elfBin := make([]byte, noteOff+noteSize)
	copy(elfBin[0:4], []byte{0x7f, 'E', 'L', 'F'})
	elfBin[4] = 2 // ELFCLASS64
	elfBin[5] = 1 // ELFDATA2LSB
	le.PutUint64(elfBin[32:40], 64)
	le.PutUint16(elfBin[54:56], 56)
	le.PutUint16(elfBin[56:58], 1)
	le.PutUint32(elfBin[64:68], 4) // PT_NOTE
	le.PutUint64(elfBin[72:80], noteOff)
	le.PutUint64(elfBin[96:104], noteSize)
	le.PutUint64(elfBin[112:120], 4)
	le.PutUint32(elfBin[noteOff:noteOff+4], 4)
	le.PutUint32(elfBin[noteOff+4:noteOff+8], uint32(len(wantID)))
	le.PutUint32(elfBin[noteOff+8:noteOff+12], 3) // NT_GNU_BUILD_ID
	copy(elfBin[noteOff+12:noteOff+16], []byte("GNU\x00"))
	copy(elfBin[noteOff+16:], wantID)

	gotID, ok := ExtractELFBuildID(elfBin)
	if !ok || !bytes.Equal(gotID, wantID) {
		t.Fatalf("ExtractELFBuildID = (%x, %v), want (%x, true)", gotID, ok, wantID)
	}
	elfPath := filepath.Join(t.TempDir(), "app_elf")
	if err := os.WriteFile(elfPath, elfBin, 0o600); err != nil {
		t.Fatal(err)
	}
	fpE, fpKindE, err := ReadBinaryFingerprint(elfPath)
	if err != nil || fpKindE != ExternalFPELFBuildID || fpE != HashELFBuildID(wantID) {
		t.Fatalf("ReadBinaryFingerprint(elf) = (%x, %d, %v)", fpE, fpKindE, err)
	}
	scELF, err := BuildExternalPCLN(elfPath, nil, nil, ExternalOptions{GOOS: "linux", GOARCH: "amd64", PtrSize: 8})
	if err != nil {
		t.Fatalf("BuildExternalPCLN(elf): %v", err)
	}
	hdrE, _, _, err := ParseAndVerifyExternalPCLN(scELF, elfBin)
	if err != nil || ExternalFingerprintKind(hdrE.Flags) != ExternalFPELFBuildID {
		t.Fatalf("ParseAndVerifyExternalPCLN(elf) = (%+v, %v)", hdrE, err)
	}
	otherELF := bytes.Clone(elfBin)
	otherELF[noteOff+16] ^= 0xff
	if _, _, _, err := ParseAndVerifyExternalPCLN(scELF, otherELF); err == nil {
		t.Fatal("expected ELF NT_GNU_BUILD_ID mismatch to fail verification")
	}
}

func TestReadLinkedSymbolsFromDarwinMap(t *testing.T) {
	mapContent := `# Path: /tmp/app
# Arch: arm64
# Object files:
[  0] linker synthesized
[  1] /tmp/main.o
# Sections:
# Address	Size    	Segment	Section
0x100000300	0x00000100	__TEXT	__text
0x100000400	0x00000060	__TEXT	__unwind_info
# Symbols:
# Address	Size    	File  Name
0x100000000	0x00000000	[  0] __mh_execute_header
0x100000300	0x00000028	[  1] _main.work
0x100000328	0x00000018	[  1] _runtime.rtPCLNAnchor
0x100000340	0x00000020	[  1] _main
0x100000400	0x00000060	[  0] compact unwind info
# Dead Stripped Symbols:
#      Size    	File  Name
<<dead>> 	0x00000010	[  1] _main.deadFunc
`
	p := filepath.Join(t.TempDir(), "app.map")
	if err := os.WriteFile(p, []byte(mapContent), 0o600); err != nil {
		t.Fatal(err)
	}
	syms, err := ReadLinkedSymbolsFromDarwinMap(p)
	if err != nil {
		t.Fatalf("ReadLinkedSymbolsFromDarwinMap: %v", err)
	}
	if len(syms) != 3 {
		t.Fatalf("got %d symbols %+v, want 3 live __text symbols", len(syms), syms)
	}
	if got := syms["_main.work"]; got.Addr != 0x100000300 || got.Size != 0x28 {
		t.Fatalf("_main.work = %+v, want addr=0x100000300 size=0x28", got)
	}
	if got := syms["_runtime.rtPCLNAnchor"]; got.Addr != 0x100000328 || got.Size != 0x18 {
		t.Fatalf("_runtime.rtPCLNAnchor = %+v, want addr=0x100000328 size=0x18", got)
	}
	if _, dead := syms["_main.deadFunc"]; dead {
		t.Fatal("dead stripped symbol unexpectedly parsed")
	}
}

func TestExtractPatchAndStripRealObjects(t *testing.T) {
	clangPath, err := exec.LookPath("clang")
	if err != nil {
		t.Skip("clang not on PATH")
	}

	srcC := `
static inline int leaf(int x) { return x + 7; }
__attribute__((aligned(128))) const unsigned long long aligned_tbl[4] = {1, 2, 3, 4};
__attribute__((aligned(64))) int work(int x) {
	int a = leaf(x);
	return a * 2 + (int)aligned_tbl[x & 3];
}
`
	tmp := t.TempDir()
	cPath := filepath.Join(tmp, "work.c")
	if err := os.WriteFile(cPath, []byte(srcC), 0o600); err != nil {
		t.Fatal(err)
	}

	makeCGU := func(addrSize int64) *lir.CGU {
		cgu := lir.NewCGU("testpkg", addrSize)
		tyI32 := cgu.AddType(lir.PhysI32, 4, 4)
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "work",
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: tyI32}}, Results: []lir.TypeID{tyI32}},
			Linkage: lir.LinkExternal,
		})
		blk := fn.NewBlock()
		p := blk.AddValue(lir.OpParam, tyI32, 0, "")
		blk.Set(lir.BlockRet, []lir.ValueID{p.ID}, nil)
		return cgu
	}

	targets := []struct {
		name   string
		triple string
		spec   *target.Spec
	}{
		{"macho_arm64", "arm64-apple-macosx14.0", &target.Spec{GOOS: "darwin", GOARCH: "arm64"}},
		{"elf_amd64", "x86_64-unknown-linux-gnu", &target.Spec{GOOS: "linux", GOARCH: "amd64"}},
		{"coff_amd64", "x86_64-pc-windows-msvc", &target.Spec{GOOS: "windows", GOARCH: "amd64"}},
	}

	for _, tc := range targets {
		t.Run(tc.name, func(t *testing.T) {
			tc.spec.Finalize()
			format, ptrSize := FormatFromTarget(tc.spec, 8)
			objPath := filepath.Join(tmp, tc.name+".o")
			args := []string{"-target", tc.triple, "-g", "-O2", "-c", cPath, "-o", objPath}
			if format == FormatELF {
				args = append(args, "-ffunction-sections")
			} else if format == FormatCOFF {
				args = append(args, "-gdwarf")
			}
			if out, err := exec.Command(clangPath, args...).CombinedOutput(); err != nil {
				t.Skipf("clang cannot target %s: %v\n%s", tc.triple, err, out)
			}
			raw, err := os.ReadFile(objPath)
			if err != nil {
				t.Fatal(err)
			}
			cgu := makeCGU(ptrSize)

			funcs, err := ExtractFromBytes(raw, format, ptrSize, cgu)
			if err != nil {
				t.Fatalf("ExtractFromBytes: %v", err)
			}
			if len(funcs) != 1 || funcs[0].GoName != "work" || len(funcs[0].Lines) == 0 {
				t.Fatalf("unexpected extracted funcs: %+v", funcs)
			}

			// Embedded patch with stripDWARF=true and stripDWARF=false both preserve
			// valid container invariants (including Mach-O LC_SEGMENT_64 filesize<=vmsize).
			patched, err := PatchObject(raw, format, ptrSize, cgu, true)
			if err != nil {
				t.Fatalf("PatchObject(strip=true): %v", err)
			}
			patchedKeepDWARF, err := PatchObject(raw, format, ptrSize, cgu, false)
			if err != nil {
				t.Fatalf("PatchObject(strip=false): %v", err)
			}
			// External DWARF-only strip removes DWARF and injects NO PCLN section.
			strippedOnly, err := StripObjectDWARF(raw, format)
			if err != nil {
				t.Fatalf("StripObjectDWARF: %v", err)
			}

			switch format {
			case FormatMachO:
				mf := assertMachOSegmentInvariants(t, patched)
				if sec := mf.Section("__llgo_pcln"); sec == nil || sec.Seg != "__TEXT" || sec.Size != EmbeddedEntrySize || mf.Section("__debug_info") != nil {
					t.Fatalf("Mach-O patched(strip=true) sections unexpected: %+v", sec)
				}
				mf.Close()
				mk := assertMachOSegmentInvariants(t, patchedKeepDWARF)
				if sec := mk.Section("__llgo_pcln"); sec == nil || sec.Seg != "__TEXT" || mk.Section("__debug_info") == nil {
					t.Fatalf("Mach-O patched(strip=false) sections unexpected: %+v", sec)
				}
				mk.Close()
				ms := assertMachOSegmentInvariants(t, strippedOnly)
				if ms.Section("__llgo_pcln") != nil || ms.Section("__debug_info") != nil {
					t.Fatalf("Mach-O StripObjectDWARF sections unexpected")
				}
				ms.Close()
				if runtime.GOOS == "darwin" {
					if nmPath, nerr := exec.LookPath("nm"); nerr == nil {
						for label, blob := range map[string][]byte{
							"patched_strip":      patched,
							"patched_keep_dwarf": patchedKeepDWARF,
							"stripped_only":      strippedOnly,
						} {
							p := filepath.Join(tmp, tc.name+"_"+label+".o")
							if werr := os.WriteFile(p, blob, 0o600); werr != nil {
								t.Fatal(werr)
							}
							if out, merr := exec.Command(nmPath, "-gU", p).CombinedOutput(); merr != nil {
								t.Fatalf("nm -gU %s failed: %v\n%s", label, merr, out)
							}
						}
					}
				}
			case FormatELF:
				ef, err := elf.NewFile(bytes.NewReader(patched))
				if err != nil {
					t.Fatal(err)
				}
				if sec := ef.Section("llgo_pcln"); sec == nil || sec.Size != EmbeddedEntrySize || sec.Flags&elf.SHF_WRITE != 0 || ef.Section(".debug_info") != nil {
					t.Fatalf("ELF patched sections unexpected: %+v", sec)
				}
				ef.Close()
				es, err := elf.NewFile(bytes.NewReader(strippedOnly))
				if err != nil {
					t.Fatal(err)
				}
				if es.Section("llgo_pcln") != nil || es.Section(".debug_info") != nil {
					t.Fatalf("ELF StripObjectDWARF sections unexpected")
				}
				es.Close()
			case FormatCOFF:
				pf, err := pe.NewFile(bytes.NewReader(patched))
				if err != nil {
					t.Fatal(err)
				}
				if pf.Section(".llgo_pcln$m") == nil || pf.Section(".debug_info") != nil {
					t.Fatalf("COFF patched sections unexpected")
				}
				pf.Close()
				ps, err := pe.NewFile(bytes.NewReader(strippedOnly))
				if err != nil {
					t.Fatal(err)
				}
				if ps.Section(".llgo_pcln$m") != nil || ps.Section(".debug_info") != nil {
					t.Fatalf("COFF StripObjectDWARF sections unexpected")
				}
				ps.Close()
			}
		})
	}
}
