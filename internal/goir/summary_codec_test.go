package goir

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"reflect"
	"testing"
)

func buildRichRawSummary() *RawSummary {
	h1 := sha256.Sum256([]byte("pkg-hash"))
	bh := sha256.Sum256([]byte("inline-body-hash"))
	repeatedType := `struct{"Name":"":0:"json:\"name\"":string;"Next":"":0:"":*N("example.com/pkg.Node")}`
	repeatedSym := "(*example.com/pkg.Node).Process"

	return &RawSummary{
		PkgPath:           "example.com/pkg",
		Hash:              h1,
		HasFuncBoxedImpls: true,
		HasCCallback:      true,
		Reach: &ReachSummary{
			ReachUses: ReachUses{
				UsesReflect:            true,
				UsesMethodMetadata:     true,
				UsesDynamicIfaceAssert: true,
				UsesTypeLinks:          true,
				UsesStructOf:           true,
				UsesDirectTypeLinks:    true,
				UsesReflectTypeSynth:   true,
				RuntimeInit:            AllRuntimeInit,
			},
			Imports:  []string{"fmt", "os", "reflect"},
			AsmRefs:  []string{"example.com/pkg.asmHelper"},
			InitPure: true,
			SymbolRefs: map[string][]string{
				"example.com/pkg.tbl":  {repeatedSym, "example.com/pkg.helper"},
				"example.com/pkg.zero": nil,
			},
			GlobalFuncValSigs: map[string][]FuncSigTarget{
				"example.com/pkg.dispatch": {
					{SigKey: "func(int)->(error)", TargetSym: repeatedSym},
				},
			},
			InitStmts: []InitStmtSummary{
				{
					ReachUses: ReachUses{UsesTypeLinks: true, RuntimeInit: UsesAlloc},
					Pure:      true,
					Defines:   []string{"example.com/pkg.tbl"},
					Refs:      []string{repeatedSym},
				},
				{
					ReachUses: ReachUses{RuntimeInit: UsesPanic},
					Pure:      false,
					Defines:   []string{"example.com/pkg.flag"},
					Refs:      []string{"fmt.Println"},
				},
			},
		},
		Funcs: []FuncSummary{
			{
				ReachUses: ReachUses{
					UsesReflect:          true,
					UsesMethodMetadata:   true,
					UsesReflectTypeSynth: true,
					RuntimeInit:          UsesAlloc | UsesConcurrency,
				},
				Sym:              repeatedSym,
				MethodSlotKey:    "Process(int)error",
				DataRefs:         []string{"example.com/pkg.tbl"},
				DirectCalls:      []string{"example.com/pkg.helper", repeatedSym},
				IfaceCallSlots:   []string{"Process(int)error"},
				IfaceMethodNames: []string{"Process"},
				BoxedImpls: []IfaceImpl{
					{SlotKey: "Process(int)error", ConcreteMethod: repeatedSym, Receiver: repeatedType},
				},
				BoxedTypes:      []string{repeatedType, "string"},
				TypeAssertTypes: []string{repeatedType},
				FuncValSigs: []FuncSigTarget{
					{SigKey: "func(int)->(error)", TargetSym: repeatedSym},
				},
				IndirectCallSigs:    []string{"func(int)->(error)"},
				HasIndirectCall:     true,
				LocalSuspend:        true,
				LocalSafepoint:      true,
				LocalMayPanic:       true,
				HasLoop:             true,
				SuppressLoopPreempt: true,
				LoopsNoSuspend:      true,
				IsRoot:              true,
				IsDecl:              false,
				Escape: LocalEscape{
					NoEscapeParamMask:    0b101,
					ReadOnlyParamMask:    0b001,
					RetAliasParamMask:    0b010,
					RetSlotParamMasks:    []uint64{0b010, 0},
					EnvFieldNoEscapeMask: 0b1111,
					BaseNoEscapeMask:     0b111,
					BaseReadOnlyMask:     0b011,
					BaseRetAliasMask:     0b100,
					BaseRetSlotMasks:     []uint64{0b100},
					CallEdges: []EscapeCallEdge{
						{
							Callee:        "example.com/pkg.helper",
							ArgParamMasks: []uint64{0b01, 0b10},
							RetEscapes:    true,
							RetMutated:    true,
							RetSlotMask:   0b1,
						},
						{
							Callee:        repeatedSym,
							ArgParamMasks: nil,
							RetEscapes:    false,
							RetMutated:    false,
							RetSlotMask:   0,
						},
					},
				},
				FactoryReturnType: repeatedType,
				InlineCost:        42,
				InlineCandidate:   true,
				InlineBodyHash:    bh,
			},
			{
				Sym:        "example.com/pkg.externDecl",
				IsDecl:     true,
				InlineCost: -1,
			},
		},
		BoxedImpls: []IfaceImpl{
			{SlotKey: "Process(int)error", ConcreteMethod: repeatedSym, Receiver: repeatedType},
		},
		IfaceMethodSets: map[string][]string{
			"iface{Process(int)error}": {"Process(int)error"},
		},
		TypeChildren: map[string][]string{
			repeatedType: {"string", "*N(\"example.com/pkg.Node\")"},
		},
		MethodTypeChildren: []MethodTypeEdge{
			{Receiver: repeatedType, MethodKey: "Process(int)error", Types: []string{"int", "error"}},
		},
		StructTypes:       []string{repeatedType},
		TypelinkLeafTypes: []string{`N("example.com/pkg.Node")`, `iface{Process(int)error}`},
		HasTypelinks:      true,
	}
}

func TestRawSummaryCodecCoversAllFields(t *testing.T) {
	orig := buildRichRawSummary()
	// Guard against newly added RawSummary fields silently missing from the
	// binary codec: every exported field on RawSummary must be non-zero in
	// buildRichRawSummary and survive EncodeRawSummary -> DecodeRawSummary.
	v := reflect.ValueOf(*orig)
	rt := v.Type()
	for i := range rt.NumField() {
		f := rt.Field(i)
		if !f.IsExported() {
			continue
		}
		if v.Field(i).IsZero() {
			t.Fatalf("buildRichRawSummary left RawSummary.%s zero; update codec and test", f.Name)
		}
	}
	// Also verify nested FuncSummary, ReachSummary, and LocalEscape field counts
	// stay in sync with summary_codec.go.
	if got := reflect.TypeOf(RawSummary{}).NumField(); got != 13 {
		t.Fatalf("RawSummary field count changed (%d != 13); update summary_codec.go", got)
	}
	if got := reflect.TypeOf(ReachSummary{}).NumField(); got != 7 {
		t.Fatalf("ReachSummary field count changed (%d != 7); update summary_codec.go", got)
	}
	if got := reflect.TypeOf(FuncSummary{}).NumField(); got != 26 {
		t.Fatalf("FuncSummary field count changed (%d != 26); update summary_codec.go", got)
	}
	if got := reflect.TypeOf(ReachUses{}).NumField(); got != 8 {
		t.Fatalf("ReachUses field count changed (%d != 8); update summary_codec.go", got)
	}
	if got := reflect.TypeOf(LocalEscape{}).NumField(); got != 10 {
		t.Fatalf("LocalEscape field count changed (%d != 10); update summary_codec.go", got)
	}
}

func TestRawSummaryBinaryRoundTripAndDeterminism(t *testing.T) {
	orig := buildRichRawSummary()

	bin1, err := EncodeRawSummary(orig)
	if err != nil {
		t.Fatalf("EncodeRawSummary(1): %v", err)
	}
	bin2, err := EncodeRawSummary(orig)
	if err != nil {
		t.Fatalf("EncodeRawSummary(2): %v", err)
	}
	if !bytes.Equal(bin1, bin2) {
		t.Fatalf("EncodeRawSummary is not deterministic")
	}

	// Verify binary representation is substantially smaller than JSON due to string interning.
	jsonBytes, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if len(bin1) >= len(jsonBytes)/2 {
		t.Fatalf("expected binary RawSummary (%d B) < 50%% of JSON (%d B)", len(bin1), len(jsonBytes))
	}

	decoded, err := DecodeRawSummary(bin1)
	if err != nil {
		t.Fatalf("DecodeRawSummary: %v", err)
	}
	if !reflect.DeepEqual(decoded, orig) {
		t.Fatalf("round-trip RawSummary mismatch:\ngot:  %#v\nwant: %#v", decoded, orig)
	}
	if decoded.Digest() != orig.Digest() {
		t.Fatalf("round-trip Digest mismatch: got %x want %x", decoded.Digest(), orig.Digest())
	}

	// Re-encoding decoded must yield identical bytes.
	bin3, err := EncodeRawSummary(decoded)
	if err != nil {
		t.Fatalf("EncodeRawSummary(decoded): %v", err)
	}
	if !bytes.Equal(bin1, bin3) {
		t.Fatalf("re-encoded RawSummary differs from original")
	}

	// Empty / nil-Reach summary round-trip.
	minimal := &RawSummary{PkgPath: "example.com/min"}
	minBin, err := EncodeRawSummary(minimal)
	if err != nil {
		t.Fatalf("EncodeRawSummary(minimal): %v", err)
	}
	minDec, err := DecodeRawSummary(minBin)
	if err != nil {
		t.Fatalf("DecodeRawSummary(minimal): %v", err)
	}
	if !reflect.DeepEqual(minDec, minimal) {
		t.Fatalf("minimal round-trip mismatch: got %#v want %#v", minDec, minimal)
	}
}

func TestRawSummaryBinaryErrorsAndCorruption(t *testing.T) {
	if _, err := EncodeRawSummary(nil); err == nil {
		t.Fatal("expected error encoding nil RawSummary")
	}
	if _, err := DecodeRawSummary(nil); err == nil {
		t.Fatal("expected error decoding nil")
	}
	if _, err := DecodeRawSummary([]byte("BADMAGIC0000")); err == nil {
		t.Fatal("expected error decoding bad magic")
	}

	// Unsupported version.
	var badVer []byte
	badVer = append(badVer, rawSummaryCodecMagic[:]...)
	badVer = binary.LittleEndian.AppendUint32(badVer, 999)
	if _, err := DecodeRawSummary(badVer); err == nil {
		t.Fatal("expected error decoding unsupported version")
	}

	// Truncating at EVERY prefix position must return an error without panicking.
	orig := buildRichRawSummary()
	full, err := EncodeRawSummary(orig)
	if err != nil {
		t.Fatalf("EncodeRawSummary: %v", err)
	}
	for cut := range len(full) {
		if _, err := DecodeRawSummary(full[:cut]); err == nil {
			t.Fatalf("expected error on truncated payload at offset %d/%d", cut, len(full))
		}
	}

	// Trailing bytes must fail.
	if _, err := DecodeRawSummary(append(bytes.Clone(full), 0x00)); err == nil {
		t.Fatal("expected error on trailing bytes")
	}

	// Hostile string count exceeding remaining bytes must fail before allocating.
	var hostile []byte
	hostile = append(hostile, rawSummaryCodecMagic[:]...)
	hostile = binary.LittleEndian.AppendUint32(hostile, rawSummaryCodecVersion)
	hostile = binary.AppendUvarint(hostile, 1<<20) // 1M strings in tiny buffer
	if _, err := DecodeRawSummary(hostile); err == nil {
		t.Fatal("expected error on hostile string table count")
	}

	// Hostile blob length.
	var hostileBlob []byte
	hostileBlob = append(hostileBlob, rawSummaryCodecMagic[:]...)
	hostileBlob = binary.LittleEndian.AppendUint32(hostileBlob, rawSummaryCodecVersion)
	hostileBlob = binary.AppendUvarint(hostileBlob, 1)
	hostileBlob = binary.AppendUvarint(hostileBlob, 1<<30)
	if _, err := DecodeRawSummary(hostileBlob); err == nil {
		t.Fatal("expected error on hostile string blob length")
	}

	// Mismatched string table sum vs blob length.
	var badSum []byte
	badSum = append(badSum, rawSummaryCodecMagic[:]...)
	badSum = binary.LittleEndian.AppendUint32(badSum, rawSummaryCodecVersion)
	badSum = binary.AppendUvarint(badSum, 1) // 1 string
	badSum = binary.AppendUvarint(badSum, 5) // blobLen = 5
	badSum = binary.AppendUvarint(badSum, 3) // entry len = 3 != 5
	badSum = append(badSum, "abcde"...)
	if _, err := DecodeRawSummary(badSum); err == nil {
		t.Fatal("expected error on string table length mismatch")
	}

	// Invalid zero-length string table entry.
	var zeroEntry []byte
	zeroEntry = append(zeroEntry, rawSummaryCodecMagic[:]...)
	zeroEntry = binary.LittleEndian.AppendUint32(zeroEntry, rawSummaryCodecVersion)
	zeroEntry = binary.AppendUvarint(zeroEntry, 1)
	zeroEntry = binary.AppendUvarint(zeroEntry, 1)
	zeroEntry = binary.AppendUvarint(zeroEntry, 0)
	zeroEntry = append(zeroEntry, 'a')
	if _, err := DecodeRawSummary(zeroEntry); err == nil {
		t.Fatal("expected error on zero-length string table entry")
	}

	// Invalid top flags bit (bit 7 set).
	var badTop []byte
	badTop = append(badTop, rawSummaryCodecMagic[:]...)
	badTop = binary.LittleEndian.AppendUint32(badTop, rawSummaryCodecVersion)
	badTop = binary.AppendUvarint(badTop, 0) // 0 strings
	badTop = binary.AppendUvarint(badTop, 0) // 0 blob bytes
	badTop = binary.AppendUvarint(badTop, 0) // PkgPath = ""
	badTop = append(badTop, make([]byte, 32)...)
	badTop = append(badTop, 0x80) // invalid top flag
	if _, err := DecodeRawSummary(badTop); err == nil {
		t.Fatal("expected error on invalid top flags")
	}

	// Out-of-range string ID in body.
	var badStrID []byte
	badStrID = append(badStrID, rawSummaryCodecMagic[:]...)
	badStrID = binary.LittleEndian.AppendUint32(badStrID, rawSummaryCodecVersion)
	badStrID = binary.AppendUvarint(badStrID, 0) // 0 strings
	badStrID = binary.AppendUvarint(badStrID, 0) // 0 blob bytes
	badStrID = binary.AppendUvarint(badStrID, 5) // string id 5 out of range
	if _, err := DecodeRawSummary(badStrID); err == nil {
		t.Fatal("expected error on out-of-range string ID")
	}

	// Invalid FuncSummary flags (bit 10 set beyond 0x3ff) must fail.
	var badFF []byte
	badFF = append(badFF, rawSummaryCodecMagic[:]...)
	badFF = binary.LittleEndian.AppendUint32(badFF, rawSummaryCodecVersion)
	badFF = binary.AppendUvarint(badFF, 0) // 0 strings
	badFF = binary.AppendUvarint(badFF, 0) // 0 blob bytes
	badFF = binary.AppendUvarint(badFF, 0) // PkgPath = ""
	badFF = append(badFF, make([]byte, 32)...)
	badFF = append(badFF, 0)               // topFlags = 0 (no Reach)
	badFF = binary.AppendUvarint(badFF, 1) // 1 FuncSummary
	badFF = append(badFF, 0, 0)            // reachUses, runtimeInit
	badFF = binary.AppendUvarint(badFF, 1<<10)
	badFF = append(badFF, make([]byte, 20)...)
	if _, err := DecodeRawSummary(badFF); err == nil {
		t.Fatal("expected error on invalid FuncSummary flags")
	}
}
