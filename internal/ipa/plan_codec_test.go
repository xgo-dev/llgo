package ipa

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"reflect"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

func TestProgramFactsBinaryRoundTrip(t *testing.T) {
	bodyHash := sha256.Sum256([]byte("dep.Add-body"))
	depSum := &goir.RawSummary{
		PkgPath: "example.com/dep",
		Funcs: []goir.FuncSummary{
			{
				Sym:             "example.com/dep.Add",
				InlineCandidate: true,
				InlineBodyHash:  bodyHash,
				Escape: goir.LocalEscape{
					NoEscapeParamMask: 0b11,
					ReadOnlyParamMask: 0b01,
					RetAliasParamMask: 0b10,
					RetSlotParamMasks: []uint64{0b10, 0},
				},
			},
			{
				Sym:               "example.com/dep.NewReader",
				FactoryReturnType: "*example.com/dep.Buf",
				LocalSafepoint:    true,
			},
			{
				Sym: "(*example.com/dep.Buf).Read",
			},
		},
		BoxedImpls: []goir.IfaceImpl{
			{SlotKey: "Read([]byte)(int,error)", ConcreteMethod: "(*example.com/dep.Buf).Read"},
		},
		Reach: &goir.ReachSummary{
			InitPure: true,
			InitStmts: []goir.InitStmtSummary{
				{Pure: true, Defines: []string{"example.com/dep.tbl"}},
			},
		},
	}
	mainSum := &goir.RawSummary{
		PkgPath: "main",
		Funcs: []goir.FuncSummary{
			{
				Sym:            "main.main",
				IsRoot:         true,
				DirectCalls:    []string{"example.com/dep.Add", "example.com/dep.NewReader"},
				IfaceCallSlots: []string{"Read([]byte)(int,error)"},
				ReachUses: goir.ReachUses{
					RuntimeInit: goir.UsesAlloc | goir.UsesPanic,
				},
			},
		},
		Reach: &goir.ReachSummary{
			Imports: []string{"example.com/dep"},
		},
	}

	opts := PlanOptions{
		EntryID:         "main",
		BuildConfigSalt: sha256.Sum256([]byte("salt")),
	}
	orig := Analyze([]*goir.RawSummary{depSum, mainSum}, opts)

	bin1, err := orig.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}
	bin2, err := orig.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary(2): %v", err)
	}
	if !bytes.Equal(bin1, bin2) {
		t.Fatalf("MarshalBinary is not deterministic")
	}

	decoded, err := UnmarshalProgramFacts(bin1)
	if err != nil {
		t.Fatalf("UnmarshalProgramFacts: %v", err)
	}
	bin3, err := decoded.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary(decoded): %v", err)
	}
	if !bytes.Equal(bin1, bin3) {
		t.Fatalf("round-trip MarshalBinary mismatch")
	}

	if decoded.ProgramCaps() != orig.ProgramCaps() {
		t.Fatalf("ProgramCaps mismatch: got %+v want %+v", decoded.ProgramCaps(), orig.ProgramCaps())
	}
	if decoded.HasCCallback() != orig.HasCCallback() {
		t.Fatalf("HasCCallback mismatch")
	}
	if decoded.HasPanicOnFault() != orig.HasPanicOnFault() {
		t.Fatalf("HasPanicOnFault mismatch")
	}
	if decoded.UsesMemProfile() != orig.UsesMemProfile() {
		t.Fatalf("UsesMemProfile mismatch")
	}
	if decoded.UsesNumCgoCall() != orig.UsesNumCgoCall() {
		t.Fatalf("UsesNumCgoCall mismatch")
	}
	for _, pkg := range []string{"main", "example.com/dep"} {
		pf1, ok1 := orig.PkgFacts(pkg)
		pf2, ok2 := decoded.PkgFacts(pkg)
		if ok1 != ok2 || !reflect.DeepEqual(pf1, pf2) {
			t.Fatalf("PkgFacts(%s) mismatch: got (%+v,%v) want (%+v,%v)", pkg, pf2, ok2, pf1, ok1)
		}
		if decoded.SliceHash(pkg) != orig.SliceHash(pkg) {
			t.Fatalf("SliceHash(%s) mismatch", pkg)
		}
	}
	for _, sym := range []string{"main.main", "example.com/dep.Add", "example.com/dep.NewReader", "(*example.com/dep.Buf).Read", "missing.Fn"} {
		f1 := orig.Func(sym)
		f2 := decoded.Func(sym)
		if !reflect.DeepEqual(f1, f2) {
			t.Fatalf("Func(%s) mismatch: got %+v want %+v", sym, f2, f1)
		}
	}
	s1 := orig.IfaceSlot("Read([]byte)(int,error)")
	s2 := decoded.IfaceSlot("Read([]byte)(int,error)")
	if !reflect.DeepEqual(s1, s2) {
		t.Fatalf("IfaceSlot mismatch: got %+v want %+v", s2, s1)
	}
	inl1, ok1 := orig.InlineCandidate("example.com/dep.Add")
	inl2, ok2 := decoded.InlineCandidate("example.com/dep.Add")
	if ok1 != ok2 || !reflect.DeepEqual(inl1, inl2) {
		t.Fatalf("InlineCandidate mismatch: got (%+v,%v) want (%+v,%v)", inl2, ok2, inl1, ok1)
	}
	if orig.ComputeSliceHash(mainSum, opts.BuildConfigSalt) != decoded.ComputeSliceHash(mainSum, opts.BuildConfigSalt) {
		t.Fatalf("recomputed SliceHash mismatch")
	}
}

func TestUnmarshalProgramFactsRejectsCorrupt(t *testing.T) {
	if _, err := UnmarshalProgramFacts(nil); err == nil {
		t.Fatalf("expected error on nil input")
	}
	if _, err := UnmarshalProgramFacts([]byte("BADMAGIC0000")); err == nil {
		t.Fatalf("expected error on bad magic")
	}
	f := Analyze([]*goir.RawSummary{{PkgPath: "main"}}, PlanOptions{EntryID: "main"})
	bin, err := f.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}
	if _, err := UnmarshalProgramFacts(bin[:len(bin)-1]); err == nil {
		t.Fatalf("expected error on truncated payload")
	}
	if _, err := UnmarshalProgramFacts(append(bytes.Clone(bin), 0x42)); err == nil {
		t.Fatalf("expected error on trailing bytes")
	}

	// Tiny payload claiming 1M packages must fail before pre-allocating a huge map.
	var hostile []byte
	hostile = append(hostile, planCodecMagic[:]...)
	hostile = binary.LittleEndian.AppendUint32(hostile, planCodecVersion)
	hostile = binary.AppendUvarint(hostile, 1<<20) // 1M interned strings in tiny buffer
	if _, err := UnmarshalProgramFacts(hostile); err == nil {
		t.Fatalf("expected error on hostile string count exceeding remaining payload bytes")
	}

	// Hostile blob length on current codec version.
	var hostileBlob []byte
	hostileBlob = append(hostileBlob, planCodecMagic[:]...)
	hostileBlob = binary.LittleEndian.AppendUint32(hostileBlob, planCodecVersion)
	hostileBlob = binary.AppendUvarint(hostileBlob, 1)
	hostileBlob = binary.AppendUvarint(hostileBlob, 1<<30)
	if _, err := UnmarshalProgramFacts(hostileBlob); err == nil {
		t.Fatalf("expected error on hostile string blob length")
	}

	// Truncating at every single byte offset must fail without panicking.
	for cut := range len(bin) {
		if _, err := UnmarshalProgramFacts(bin[:cut]); err == nil {
			t.Fatalf("expected error on truncated payload at offset %d/%d", cut, len(bin))
		}
	}

	// Unsupported old version must fail.
	var oldVer []byte
	oldVer = append(oldVer, planCodecMagic[:]...)
	oldVer = binary.LittleEndian.AppendUint32(oldVer, planCodecVersion-1)
	if _, err := UnmarshalProgramFacts(oldVer); err == nil {
		t.Fatalf("expected error on old plan codec version")
	}

	// Out-of-range string ID in body must fail.
	var badStrID []byte
	badStrID = append(badStrID, planCodecMagic[:]...)
	badStrID = binary.LittleEndian.AppendUint32(badStrID, planCodecVersion)
	badStrID = binary.AppendUvarint(badStrID, 0) // 0 strings
	badStrID = binary.AppendUvarint(badStrID, 0) // 0 blob bytes
	badStrID = binary.AppendUvarint(badStrID, 0) // hdrFlags
	badStrID = append(badStrID, 0)               // RuntimeInitFlags
	badStrID = binary.AppendUvarint(badStrID, 1) // 1 visibleType
	badStrID = binary.AppendUvarint(badStrID, 9) // invalid string id 9
	if _, err := UnmarshalProgramFacts(badStrID); err == nil {
		t.Fatalf("expected error on out-of-range string ID")
	}
}

func TestProgramFactsStringInternDeduplication(t *testing.T) {
	// Construct a summary where a long canonical type string is repeated across
	// dozens of inline summaries and visible types; string interning must store
	// the long string only once in the serialized payload.
	longType := `struct{"Alpha":"":0:"json:\"alpha\"":*N("example.com/very/long/package/path/subpkg.VeryLongStructTypeName");"Beta":"":0:"":[]string}`
	funcs := make([]goir.FuncSummary, 0, 32)
	calls := make([]string, 0, 32)
	for i := range 30 {
		sym := "example.com/dep.Helper" + string(rune('A'+i%26)) + string(rune('0'+i/26))
		calls = append(calls, sym)
		funcs = append(funcs, goir.FuncSummary{
			Sym:               sym,
			InlineCandidate:   true,
			InlineBodyHash:    sha256.Sum256([]byte(sym)),
			BoxedTypes:        []string{longType},
			TypeAssertTypes:   []string{longType},
			FactoryReturnType: longType,
			IfaceCallSlots:    []string{"Handle(" + longType + ")error"},
		})
	}
	dep := &goir.RawSummary{
		PkgPath:     "example.com/dep",
		Funcs:       funcs,
		StructTypes: []string{longType},
	}
	main := &goir.RawSummary{
		PkgPath: "main",
		Funcs: []goir.FuncSummary{{
			Sym:         "main.main",
			IsRoot:      true,
			DirectCalls: calls,
		}},
		Reach: &goir.ReachSummary{Imports: []string{"example.com/dep"}},
	}

	orig := Analyze([]*goir.RawSummary{dep, main}, PlanOptions{EntryID: "main"})
	bin, err := orig.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}
	// Long type string (~135 bytes) appears ~120 times across structures; if stored
	// verbatim it would exceed 16 KiB, whereas string-interned must stay tiny.
	if got := bytes.Count(bin, []byte("VeryLongStructTypeName")); got > 2 {
		t.Fatalf("expected long type string deduplicated in string table, found %d occurrences (total=%d B)", got, len(bin))
	}
	dec, err := UnmarshalProgramFacts(bin)
	if err != nil {
		t.Fatalf("UnmarshalProgramFacts: %v", err)
	}
	bin2, err := dec.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary(decoded): %v", err)
	}
	if !bytes.Equal(bin, bin2) {
		t.Fatalf("round-trip binary mismatch on interned plan")
	}
}

func TestHasPanicOnFaultRoundTripAndSliceHash(t *testing.T) {
	dep := &goir.RawSummary{
		PkgPath: "example.com/dep",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/dep.Helper"},
		},
		Reach: &goir.ReachSummary{},
	}
	plainMain := &goir.RawSummary{
		PkgPath: "main",
		Funcs: []goir.FuncSummary{{
			Sym:         "main.main",
			IsRoot:      true,
			DirectCalls: []string{"example.com/dep.Helper"},
		}},
		Reach: &goir.ReachSummary{Imports: []string{"example.com/dep"}},
	}
	faultMain := &goir.RawSummary{
		PkgPath: "main",
		Funcs: []goir.FuncSummary{{
			Sym:         "main.main",
			IsRoot:      true,
			DirectCalls: []string{"example.com/dep.Helper", "runtime/debug.SetPanicOnFault"},
		}},
		Reach: &goir.ReachSummary{Imports: []string{"example.com/dep"}},
	}
	salt := sha256.Sum256([]byte("salt"))
	opts := PlanOptions{EntryID: "main", BuildConfigSalt: salt}

	plain := Analyze([]*goir.RawSummary{dep, plainMain}, opts)
	if plain.HasPanicOnFault() {
		t.Fatalf("plain program unexpectedly has HasPanicOnFault=true")
	}

	// Missing reach summary must stay conservative.
	depNoReach := &goir.RawSummary{
		PkgPath: "example.com/dep",
		Funcs:   []goir.FuncSummary{{Sym: "example.com/dep.Helper"}},
	}
	if !Analyze([]*goir.RawSummary{depNoReach, plainMain}, opts).HasPanicOnFault() {
		t.Fatalf("missing ReachSummary must conservatively set HasPanicOnFault=true")
	}

	withFault := Analyze([]*goir.RawSummary{dep, faultMain}, opts)
	if !withFault.HasPanicOnFault() {
		t.Fatalf("program calling runtime/debug.SetPanicOnFault must have HasPanicOnFault=true")
	}
	if plain.ComputeSliceHash(dep, salt) == withFault.ComputeSliceHash(dep, salt) {
		t.Fatalf("dep SliceHash must change when HasPanicOnFault flips")
	}

	bin, err := withFault.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}
	dec, err := UnmarshalProgramFacts(bin)
	if err != nil {
		t.Fatalf("UnmarshalProgramFacts: %v", err)
	}
	if !dec.HasPanicOnFault() {
		t.Fatalf("UnmarshalProgramFacts lost HasPanicOnFault=true")
	}
	if dec.ComputeSliceHash(dep, salt) != withFault.ComputeSliceHash(dep, salt) {
		t.Fatalf("decoded SliceHash mismatch for HasPanicOnFault=true")
	}

	lazy, err := UnmarshalProgramFactsLazy(bin)
	if err != nil {
		t.Fatalf("UnmarshalProgramFactsLazy: %v", err)
	}
	if len(lazy.detailRaw) == 0 {
		t.Fatal("expected UnmarshalProgramFactsLazy to retain detailRaw before ensureDetails")
	}
	_ = lazy.Func("dep.F")
	if lazy.detailRaw != nil {
		t.Fatal("expected ensureDetails/decodeDetails to release detailRaw")
	}
	if lazy.EstimatedBytes() != dec.EstimatedBytes() {
		t.Fatalf("EstimatedBytes mismatch after lazy decode: got %d, want %d", lazy.EstimatedBytes(), dec.EstimatedBytes())
	}
}

func TestIsPureStdIntrinsicAndParseMethodSymParity(t *testing.T) {
	for _, sym := range []string{
		"internal/abi.NoEscape", "runtime.gcTrailingZeros64", "internal/runtime/sys.OnesCount16",
		"math.Sqrt", "math.Floor", "math.Round", "math.FMA", "math.archFloor", "math.archLog",
		"math/bits.Mul64", "math/bits.TrailingZeros", "internal/runtime/sys.Bswap64",
	} {
		if !isPureStdIntrinsic(sym) {
			t.Errorf("isPureStdIntrinsic(%q) = false, want true", sym)
		}
	}
	for _, sym := range []string{
		"runtime.memmove", "runtime.memclrNoHeapPointers", "sync/atomic.AddInt32",
		"internal/runtime/atomic.Load", "runtime.rtProcPause", "math.Sin",
	} {
		if isPureStdIntrinsic(sym) {
			t.Errorf("isPureStdIntrinsic(%q) = true, want false", sym)
		}
	}
	if recv, name, isPtr, paren, ok := parseMethodSym("(*pkg.T).Foo"); !ok || !isPtr || !paren || recv != "*pkg.T" || name != "Foo" {
		t.Errorf("parseMethodSym((*pkg.T).Foo) = (%q,%q,%v,%v,%v)", recv, name, isPtr, paren, ok)
	}
	if recv, name, isPtr, paren, ok := parseMethodSym("pkg.T.Foo"); !ok || isPtr || paren || recv != "pkg.T" || name != "Foo" {
		t.Errorf("parseMethodSym(pkg.T.Foo) = (%q,%q,%v,%v,%v)", recv, name, isPtr, paren, ok)
	}
	if isMethodFuncSym("pkg.T.Foo") || isMethodFuncSym("(*pkg.T).Foo$bound") || !isMethodFuncSym("(*pkg.T).Foo") {
		t.Errorf("isMethodFuncSym classification mismatch")
	}
}
