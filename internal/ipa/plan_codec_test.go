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
				InlineCost:      12,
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
			InlineCost:        5,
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

func TestPlanCodecRichFlagsAndReaderWriterErrors(t *testing.T) {
	// Exercise every ProgramCaps/PkgFacts/FuncFacts/IfaceSlotFacts/FuncSummary/EscapeSummary
	// flag bit and map section during MarshalBinary + UnmarshalProgramFacts.
	bodyHash := sha256.Sum256([]byte("rich-body"))
	richFS := goir.FuncSummary{
		ReachUses: goir.ReachUses{
			UsesReflect:            true,
			UsesMethodMetadata:     true,
			UsesDynamicIfaceAssert: true,
			UsesTypeLinks:          true,
			UsesStructOf:           true,
			UsesDirectTypeLinks:    true,
			UsesReflectTypeSynth:   true,
			RuntimeInit:            goir.AllRuntimeInit,
		},
		Sym:              "example.com/p.Rich",
		MethodSlotKey:    "Rich()error",
		DataRefs:         []string{"example.com/p.g"},
		DirectCalls:      []string{"example.com/p.Callee"},
		IfaceCallSlots:   []string{"Read([]byte)(int,error)"},
		IfaceMethodNames: []string{"Read"},
		BoxedImpls: []goir.IfaceImpl{
			{SlotKey: "Read([]byte)(int,error)", ConcreteMethod: "(*example.com/p.R).Read", Receiver: "*example.com/p.R"},
		},
		BoxedTypes:      []string{"*example.com/p.R"},
		TypeAssertTypes: []string{"*example.com/p.R"},
		FuncValSigs: []goir.FuncSigTarget{
			{SigKey: "func(int)->(int)", TargetSym: "example.com/p.Callee"},
		},
		IndirectCallSigs: []string{"func(int)->(int)"},
		HasIndirectCall:  true,
		LocalSuspend:     true,
		LocalSafepoint:   true,
		LocalMayPanic:    true,
		HasLoop:          true,
		IsRoot:           true,
		Escape: goir.LocalEscape{
			NoEscapeParamMask:    0b101,
			ReadOnlyParamMask:    0b001,
			RetAliasParamMask:    0b010,
			EnvFieldNoEscapeMask: 0b111,
			RetSlotParamMasks:    []uint64{0b10, 0},
		},
		FactoryReturnType: "*example.com/p.R",
		InlineCost:        19,
		InlineCandidate:   true,
		InlineBodyHash:    bodyHash,
	}

	orig := &ProgramFacts{
		hasCCallback:     true,
		closedTypeDomain: true,
		caps: ProgramCaps{
			UsesReflect:                 true,
			UsesMethodMetadata:          true,
			UsesDynamicIfaceAssert:      true,
			UnboundedDynamicIfaceAssert: true,
			PluginHostOpenWorld:         true,
			NeedsTypeLinks:              true,
			UsesStructOf:                true,
			UsesDirectTypeLinks:         true,
			UsesReflectTypeSynth:        true,
			RuntimeInitFlags:            goir.AllRuntimeInit,
		},
		visibleTypes:    map[string]bool{"*example.com/p.R": true, "string": true},
		liveMethodNames: []string{"Read", "Write"},
		packages: map[string]PkgFacts{
			"example.com/p": {
				Reachable:       true,
				ReachableInit:   true,
				InitPure:        true,
				KeepAllSafeStd:  true,
				PrunedInitStmts: []uint32{0, 2},
				InitCalls:       []string{"example.com/p.init#0"},
			},
		},
		funcs: map[string]FuncFacts{
			"example.com/p.Rich": {
				reachable:         true,
				maySuspend:        true,
				maySafepoint:      true,
				mayPanic:          true,
				noNormalSafepoint: true,
				escape: EscapeSummary{
					known:                true,
					noEscapeParamMask:    0b11,
					readOnlyParamMask:    0b01,
					retAliasParamMask:    0b10,
					envFieldNoEscapeMask: 0b101,
					retSlotParamMasks:    []uint64{0b10},
				},
			},
		},
		ifaceSlots: map[string]IfaceSlotFacts{
			"Read([]byte)(int,error)": {
				monoTarget: "",
				biTargets:  [2]string{"(*example.com/p.A).Read", "(*example.com/p.B).Read"},
				hasBi:      true,
				noSuspend:  true,
				noPanic:    true,
				escape:     EscapeSummary{known: true, noEscapeParamMask: 0b1},
			},
		},
		funcSigNoSuspend: map[string]bool{"func(int)->(int)": true},
		funcSigNoPanic:   map[string]bool{"func(int)->(int)": true},
		factoryMethods: map[FactoryKey]string{
			{CallSym: "example.com/p.NewA", SlotKey: "Read([]byte)(int,error)"}:  "(*example.com/p.A).Read",
			{CallSym: "example.com/p.NewA", SlotKey: "Write([]byte)(int,error)"}: "(*example.com/p.A).Write",
			{CallSym: "example.com/p.NewB", SlotKey: "Read([]byte)(int,error)"}:  "(*example.com/p.B).Read",
		},
		inlineSummaries: map[string]goir.FuncSummary{
			"example.com/p.Rich": richFS,
		},
		pkgSliceHash: map[string][32]byte{
			"example.com/p": sha256.Sum256([]byte("slice")),
		},
	}

	var nilPF *ProgramFacts
	if _, err := nilPF.MarshalBinary(); err == nil {
		t.Fatal("expected error marshaling nil ProgramFacts")
	}

	bin, err := orig.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary(rich): %v", err)
	}
	dec, err := UnmarshalProgramFacts(bin)
	if err != nil {
		t.Fatalf("UnmarshalProgramFacts(rich): %v", err)
	}
	bin2, err := dec.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary(dec): %v", err)
	}
	if !bytes.Equal(bin, bin2) {
		t.Fatal("rich Plan round-trip binary mismatch")
	}

	// Truncating at every byte offset of the rich payload exercises every reader error path.
	for cut := range len(bin) {
		if _, err := UnmarshalProgramFacts(bin[:cut]); err == nil {
			t.Fatalf("expected error on truncated rich plan at offset %d/%d", cut, len(bin))
		}
	}

	// binWriter limit errors.
	var bw binWriter
	bw.init()
	bw.count(maxCodecItems + 1)
	if _, err := bw.finish(); err == nil {
		t.Fatal("expected binWriter count overflow error")
	}
	var bwStr binWriter
	bwStr.init()
	bwStr.strBlob = make([]byte, maxCodecStringByte)
	bwStr.str("overflow")
	if _, err := bwStr.finish(); err == nil {
		t.Fatal("expected binWriter string table overflow error")
	}

	// binReader error paths: invalid uvarint, svar, count > maxCodecItems, string table
	// zero/mismatch lengths, invalid escape/funcSummary flags, int32 inline cost overflow.
	rBadVar := binReader{buf: []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}}
	_ = rBadVar.uvar()
	if rBadVar.err == nil {
		t.Fatal("expected uvarint overflow error")
	}
	rBadSVar := binReader{buf: []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}}
	_ = rBadSVar.svar()
	if rBadSVar.err == nil {
		t.Fatal("expected varint overflow error")
	}
	rMaxCnt := binReader{buf: binary.AppendUvarint(nil, maxCodecItems+1)}
	_ = rMaxCnt.countMinBytes(0)
	if rMaxCnt.err == nil {
		t.Fatal("expected count > maxCodecItems error")
	}
	// String table entry length 0 and mismatch.
	for _, buf := range [][]byte{
		append(binary.AppendUvarint(binary.AppendUvarint(binary.AppendUvarint(nil, 1), 1), 0), 'a'),
		append(binary.AppendUvarint(binary.AppendUvarint(binary.AppendUvarint(nil, 1), 4), 2), "abcd"...),
	} {
		r := binReader{buf: buf}
		r.readStringTable()
		if r.err == nil {
			t.Fatal("expected readStringTable error")
		}
	}
	// Invalid escape mask & invalid FuncSummary flags & int32 inline cost overflow.
	rEsc := binReader{buf: []byte{0x80}}
	_ = rEsc.escapeSummary()
	if rEsc.err == nil {
		t.Fatal("expected invalid escape mask error")
	}
	rFSFlag := binReader{buf: []byte{0, 0, 0x80}}
	_ = rFSFlag.funcSummary()
	if rFSFlag.err == nil {
		t.Fatal("expected invalid FuncSummary flags error")
	}
	// Construct a minimal valid FuncSummary header + empty slices + overflowing InlineCost.
	var fsBuf []byte
	fsBuf = append(fsBuf, 0, 0, 0)             // rFlags, rtFlags, bFlags
	fsBuf = append(fsBuf, make([]byte, 13)...) // 11 empty strings/slices + 0 escape mask + 0 FactoryReturnType
	fsBuf = binary.AppendVarint(fsBuf, int64(1)<<33)
	rFSOver := binReader{buf: fsBuf, strs: []string{""}}
	_ = rFSOver.funcSummary()
	if rFSOver.err == nil {
		t.Fatal("expected inline cost overflow error")
	}

	// Corrupt header/pkg/func/slot flags in UnmarshalProgramFacts.
	prefix := append(append([]byte{}, planCodecMagic[:]...), byte(planCodecVersion), 0, 0, 0, 0, 0)
	for _, tail := range [][]byte{
		binary.AppendUvarint(nil, 1<<12), // invalid hdrFlags
	} {
		if _, err := UnmarshalProgramFacts(append(bytes.Clone(prefix), tail...)); err == nil {
			t.Fatal("expected invalid header flags error")
		}
	}
}
