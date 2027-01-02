package summary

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
				UsesDynamicIfaceMethod: true,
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
			GlobalBoxedTypeRoots: map[string][]uint32{
				"example.com/pkg.palette": {0},
			},
			GlobalBoxedTypes: map[string][]string{
				"example.com/pkg.palette": {repeatedType},
			},
			InitStmts: []InitStmtSummary{
				{
					ReachUses:   ReachUses{UsesTypeLinks: true, RuntimeInit: UsesAlloc},
					Pure:        true,
					InitFuncSym: "example.com/pkg.init$v0",
					Defines:     []string{"example.com/pkg.tbl"},
					Refs:        []string{repeatedSym},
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
					{SlotKey: "Close()error", Receiver: repeatedType, EmbeddedSlot: "Close()error"},
				},
				BoxedTypeRoots:  []uint32{0},
				BoxedTypes:      []string{repeatedType, "string"},
				TypeAssertTypes: []string{repeatedType},
				FuncValSigs: []FuncSigTarget{
					{SigKey: "func(int)->(error)", TargetSym: repeatedSym},
				},
				ScopedFuncValSigs: []ScopedFuncSigTarget{
					{SigKey: "func()->()", TargetSym: "example.com/pkg.cb", Callee: "example.com/pkg.withCB", ParamIdx: 1},
					{SigKey: "func(string)->(bool)", TargetSym: "example.com/pkg.yield", Callee: "example.com/pkg.iter", ParamIdx: 0, ViaFactoryRet: true},
				},
				IndirectCallSigs: []string{"func(int)->(error)"},
				ParamCallMask:    0b10,
				ParamCallSigs:    []ParamSig{{ParamIdx: 1, SigKey: "func()->()"}},
				ParamIfaceCalls: []ParamIfaceCall{
					{ParamIdx: 2, SlotKey: "Write([]uint8)(int,error)"},
					{ParamIdx: 2, SlotKey: "WriteString(string)(int,error)", ViaTypeAssert: true},
					{ParamIdx: 3, SlotKey: "String()string", ViaTypeAssert: true, ViaSliceElem: true},
					{ParamIdx: 4, SlotKey: "String()string", ViaTypeAssert: true, FieldIdxPlus1: 2},
				},
				ParamCallEdges: []ParamCallEdge{{
					Callee: "example.com/pkg.withCB",
					StaticArgs: []ParamStaticArg{
						{ParamIdx: 1, TargetSym: "example.com/pkg.cb"},
						{ParamIdx: 2, TargetSym: "example.com/pkg.iter", IsFactoryRet: true},
						{ParamIdx: 3, FieldIdxPlus1: 1, TargetSym: "example.com/pkg.cb"},
						{ParamIdx: 4, FieldIdxPlus1: 2, IsGlobalSlot: true, TargetSym: "example.com/pkg.pool#1"},
					},
					ForwardParams: []ParamForward{
						{CallerParam: 0, CalleeParam: 0},
						{CallerParam: 3, CalleeParam: 1, ViaSliceElem: true, CalleeFieldP1: 2},
						{CallerParam: 4, CalleeParam: 2, FieldIdxPlus1: 1},
					},
					IfaceArgs: []ParamIfaceArg{
						{ParamIdx: 3, ConcreteRecv: "*bytes.Buffer"},
						{ParamIdx: 4, IfaceSetHash: "12345678"},
						{ParamIdx: 5, IsSliceLit: true, ElemRecvs: []string{"int", "string"}},
						{ParamIdx: 6, ConcreteRecv: "string", FieldIdxPlus1: 2},
					},
				}},
				ParamInvokeEdges: []ParamInvokeEdge{{
					ParamIdx: 1,
					CallArgs: ParamCallEdge{
						Callee:     "func(func(string)->(bool))->()",
						StaticArgs: []ParamStaticArg{{ParamIdx: 0, TargetSym: "example.com/pkg.yield"}},
					},
				}},
				ParamInvokeIncompleteMask: 0b100,
				FactoryClosureSym:         "example.com/pkg.make$func1",
				FactoryClosureParamMask:   0b01,
				FactoryClosureCalls: []FactoryCallSite{{
					FactoryEdge: ParamCallEdge{
						Callee:     "example.com/pkg.make",
						StaticArgs: []ParamStaticArg{{ParamIdx: 0, TargetSym: "example.com/pkg.cb"}},
					},
					CallArgs: ParamCallEdge{
						Callee:     "func(func(string)->(bool))->()",
						StaticArgs: []ParamStaticArg{{ParamIdx: 0, TargetSym: "example.com/pkg.yield"}},
					},
				}},
				FactoryOwnerSym:          "example.com/pkg.make",
				FactoryOwnerParamMask:    0b01,
				MakeFuncInParamMask:      0b01,
				WrittenUnexportedGlobals: []string{"example.com/pkg.hook"},
				GlobalFuncCalls: []GlobalFuncCall{{
					GlobalSym: "example.com/pkg.onceFn",
					SigKey:    "func()->()",
					CallArgs:  ParamCallEdge{Callee: "func()->()"},
				}},
				GlobalIfaceCalls: []GlobalIfaceCall{{
					GlobalSym: "example.com/pkg.testReader",
					SlotKey:   "Read([]uint8)(int,error)",
				}},
				FieldFuncCalls: []FieldFuncCall{
					{
						FieldKey:      `N("example.com/pkg.Node")#1`,
						SigKey:        "func()->(any)",
						ParamIdx:      0,
						FieldIdxPlus1: 2,
						CallArgs:      ParamCallEdge{Callee: "func()->(any)"},
					},
					{
						FieldKey: `N("example.com/pkg.Node")#2`,
						SigKey:   "func()->()",
						CallArgs: ParamCallEdge{Callee: "func()->()"},
					},
				},
				FuncSlotStores: []FuncSlotStore{
					{SlotKey: "example.com/pkg.hook", Kind: FuncStoreStatic, TargetSym: ""},
					{SlotKey: `N("example.com/pkg.Node")#1`, Kind: FuncStoreStatic, TargetSym: repeatedSym},
					{SlotKey: `N("example.com/pkg.Node")#2`, Kind: FuncStoreParam, ParamIdx: 1},
					{
						SlotKey: "example.com/pkg.onceFn",
						Kind:    FuncStoreFactory,
						FactoryEdge: ParamCallEdge{
							Callee:     "example.com/pkg.make",
							StaticArgs: []ParamStaticArg{{ParamIdx: 0, TargetSym: "example.com/pkg.cb"}},
						},
					},
				},
				OpenStructFuncFields: []string{`N("example.com/pkg.Node")#3`},
				GlobalAddrCallEdges: []GlobalAddrCallEdge{
					{GlobalSym: "example.com/pkg.pool", Callee: repeatedSym, ParamIdx: 0},
				},
				HasIndirectCall:              true,
				LocalSuspend:                 true,
				LocalSafepoint:               true,
				LocalMayPanic:                true,
				LocalMayNilFault:             true,
				LocalRecover:                 true,
				LocalBareRecover:             true,
				HasDefer:                     true,
				DeferOnlyDirectCalls:         []string{"example.com/pkg.helper"},
				DeferOnlyIndirectSigs:        []string{"func(int)->(error)"},
				DeferOnlyParamMask:           0b10,
				DeferOnlyHasIndirectCall:     true,
				LocalNilPanicParamMask:       0b01,
				NonNilDirectCalls:            []NonNilCallArgs{{Callee: "example.com/pkg.helper", NonNilArgMask: 0b01}},
				LocalAlloc:                   true,
				HasLoop:                      true,
				SuppressLoopPreempt:          true,
				LoopsNoSuspend:               true,
				LoopsNoSuspendIfNoAtomicCall: true,
				LoopExitDynamic:              true,
				LoopExitDirectCalls:          []string{"example.com/pkg.helper"},
				LoopExitParamMask:            0b10,
				HasAtomicOp:                  true,
				IsNoSplit:                    true,
				IsNoRace:                     true,
				ParamCount:                   5,
				IsRoot:                       true,
				IsDecl:                       false,
				NoInterface:                  true,
				Escape: LocalEscape{
					NoEscapeParamMask:      0b101,
					ReadOnlyParamMask:      0b001,
					RetAliasParamMask:      0b010,
					RetSlotParamMasks:      []uint64{0b010, 0},
					EnvFieldNoEscapeMask:   0b1111,
					ContentEscapeParamMask: 0b001,
					BaseNoEscapeMask:       0b111,
					BaseReadOnlyMask:       0b011,
					BaseRetAliasMask:       0b100,
					BaseRetSlotMasks:       []uint64{0b100},
					BaseContentEscapeMask:  0b010,
					CallEdges: []EscapeCallEdge{
						{
							Callee:             "example.com/pkg.helper",
							ArgParamMasks:      []uint64{0b01, 0b10},
							ArgDerefParamMasks: []uint64{0b10, 0},
							ArgElemParamMasks:  []uint64{0b01},
							RetEscapes:         true,
							RetMutated:         true,
							RetSlotMask:        0b1,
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
				InlineCandidate:   true,
				InlineBodyHash:    bh,
			},
			{
				Sym:    "example.com/pkg.externDecl",
				IsDecl: true,
			},
		},
		BoxedImpls: []IfaceImpl{
			{SlotKey: "Process(int)error", ConcreteMethod: repeatedSym, Receiver: repeatedType},
		},
		BoxedTypeNodes: []BoxedTypeNode{
			{
				Impls:    []IfaceImpl{{SlotKey: "Process(int)error", ConcreteMethod: repeatedSym, Receiver: repeatedType}},
				Children: []uint32{1},
			},
			{
				Impls: []IfaceImpl{{SlotKey: "Close()error", Receiver: repeatedType, EmbeddedSlot: "Close()error"}},
			},
		},
		IfaceMethodSets: map[string][]string{
			"iface{Process(int)error}": {"Process(int)error"},
		},
		TypeChildren: map[string][]string{
			repeatedType: {"string", "*N(\"example.com/pkg.Node\")"},
		},
		EmbeddedFields: map[string][]string{
			repeatedType: {`N("example.com/pkg.Inner")`},
		},
		MethodTypeChildren: []MethodTypeEdge{
			{Receiver: repeatedType, MethodKey: "Process(int)error", Types: []string{"int", "error"}},
		},
		FuncTypes: []FuncTypeMeta{
			{
				TypeKey:   `N("example.com/pkg.Iter")`,
				SigKey:    "func(func(int)->(bool))->()",
				ParamSigs: []ParamSig{{ParamIdx: 0, SigKey: "func(int)->(bool)"}},
			},
		},
		ExportedMethodSigs: []MethodFuncSig{
			{
				Receiver:     repeatedType,
				NoRecvSigKey: "func(int)->(error)",
				RecvSigKey:   "func(*example.com/pkg.Node,int)->(error)",
				TargetSym:    repeatedSym,
				ParamSigs:    []ParamSig{{ParamIdx: 0, SigKey: "func(int)->(bool)"}},
			},
		},
		StructTypes:       []string{repeatedType},
		TypelinkLeafTypes: []string{`N("example.com/pkg.Node")`, `iface{Process(int)error}`},
		ImmutableGlobals: []ImmutableGlobalBinding{
			{Sym: "example.com/pkg.testReader", Kind: ImmutableGlobalNil, IsIface: true},
			{Sym: "example.com/pkg.fixedWriter", Kind: ImmutableGlobalIfaceConcrete, IsIface: true, StaticSym: "*bytes.Buffer"},
			{Sym: "example.com/pkg.staticFn", Kind: ImmutableGlobalFunc, StaticSym: repeatedSym},
			{Sym: "example.com/pkg.fnList", Kind: ImmutableGlobalFuncSet, StaticSyms: []string{"example.com/pkg.cb", repeatedSym}},
			{
				Sym:  "example.com/pkg.onceFn",
				Kind: ImmutableGlobalFactory,
				FactoryEdge: ParamCallEdge{
					Callee:     "example.com/pkg.make",
					StaticArgs: []ParamStaticArg{{ParamIdx: 0, TargetSym: "example.com/pkg.cb"}},
				},
			},
		},
		StructFuncFields: []StructFuncFieldMeta{
			{FieldKey: `N("example.com/pkg.Node")#1`, Exported: true, InitSyms: []string{"example.com/pkg.cb"}},
			{FieldKey: `N("example.com/pkg.Node")#2`, Exported: false},
		},
		HasTypelinks: true,
	}
}

func TestRawSummaryCodecCoversAllFields(t *testing.T) {
	orig := buildRichRawSummary()
	// Guard against newly added RawSummary fields silently missing from the
	// binary codec: every exported field on RawSummary must be non-zero in
	// buildRichRawSummary and survive Encode -> Decode.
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
	// stay in sync with codec.go.
	if got := reflect.TypeOf(RawSummary{}).NumField(); got != 19 {
		t.Fatalf("RawSummary field count changed (%d != 19); update codec.go", got)
	}
	if got := reflect.TypeOf(ReachSummary{}).NumField(); got != 9 {
		t.Fatalf("ReachSummary field count changed (%d != 9); update codec.go", got)
	}
	if got := reflect.TypeOf(FuncSummary{}).NumField(); got != 66 {
		t.Fatalf("FuncSummary field count changed (%d != 66); update codec.go", got)
	}
	if got := reflect.TypeOf(ReachUses{}).NumField(); got != 9 {
		t.Fatalf("ReachUses field count changed (%d != 9); update codec.go", got)
	}
	if got := reflect.TypeOf(LocalEscape{}).NumField(); got != 12 {
		t.Fatalf("LocalEscape field count changed (%d != 12); update codec.go", got)
	}
	if got := reflect.TypeOf(InitStmtSummary{}).NumField(); got != 5 {
		t.Fatalf("InitStmtSummary field count changed (%d != 5); update codec.go", got)
	}
}

func TestRawSummaryBinaryRoundTripAndDeterminism(t *testing.T) {
	orig := buildRichRawSummary()

	bin1, err := Encode(orig)
	if err != nil {
		t.Fatalf("Encode(1): %v", err)
	}
	bin2, err := Encode(orig)
	if err != nil {
		t.Fatalf("Encode(2): %v", err)
	}
	if !bytes.Equal(bin1, bin2) {
		t.Fatalf("Encode is not deterministic")
	}

	// Verify binary representation is substantially smaller than JSON due to string interning.
	jsonBytes, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if len(bin1) >= len(jsonBytes)/2 {
		t.Fatalf("expected binary RawSummary (%d B) < 50%% of JSON (%d B)", len(bin1), len(jsonBytes))
	}

	decoded, err := Decode(bin1)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if !reflect.DeepEqual(decoded, orig) {
		t.Fatalf("round-trip RawSummary mismatch:\ngot:  %#v\nwant: %#v", decoded, orig)
	}
	if decoded.Digest() != orig.Digest() {
		t.Fatalf("round-trip Digest mismatch: got %x want %x", decoded.Digest(), orig.Digest())
	}
	mut := orig.Clone()
	mut.Reach.InitStmts[0].InitFuncSym = "example.com/pkg.init$v9"
	if mut.Digest() == orig.Digest() {
		t.Fatal("Digest must depend on InitStmtSummary.InitFuncSym")
	}

	// Re-encoding decoded must yield identical bytes.
	bin3, err := Encode(decoded)
	if err != nil {
		t.Fatalf("Encode(decoded): %v", err)
	}
	if !bytes.Equal(bin1, bin3) {
		t.Fatalf("re-encoded RawSummary differs from original")
	}

	// Empty / nil-Reach summary round-trip.
	minimal := &RawSummary{PkgPath: "example.com/min"}
	minBin, err := Encode(minimal)
	if err != nil {
		t.Fatalf("Encode(minimal): %v", err)
	}
	minDec, err := Decode(minBin)
	if err != nil {
		t.Fatalf("Decode(minimal): %v", err)
	}
	if !reflect.DeepEqual(minDec, minimal) {
		t.Fatalf("minimal round-trip mismatch: got %#v want %#v", minDec, minimal)
	}
}

func TestRawSummaryBinaryErrorsAndCorruption(t *testing.T) {
	if _, err := Encode(nil); err == nil {
		t.Fatal("expected error encoding nil RawSummary")
	}
	if _, err := Decode(nil); err == nil {
		t.Fatal("expected error decoding nil")
	}
	if _, err := Decode([]byte("BADMAGIC0000")); err == nil {
		t.Fatal("expected error decoding bad magic")
	}

	// Unsupported version.
	var badVer []byte
	badVer = append(badVer, rawSummaryCodecMagic[:]...)
	badVer = binary.LittleEndian.AppendUint32(badVer, 999)
	if _, err := Decode(badVer); err == nil {
		t.Fatal("expected error decoding unsupported version")
	}

	// Truncating at EVERY prefix position must return an error without panicking.
	orig := buildRichRawSummary()
	full, err := Encode(orig)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	for cut := range len(full) {
		if _, err := Decode(full[:cut]); err == nil {
			t.Fatalf("expected error on truncated payload at offset %d/%d", cut, len(full))
		}
	}

	// Trailing bytes must fail.
	if _, err := Decode(append(bytes.Clone(full), 0x00)); err == nil {
		t.Fatal("expected error on trailing bytes")
	}

	// Hostile string count exceeding remaining bytes must fail before allocating.
	var hostile []byte
	hostile = append(hostile, rawSummaryCodecMagic[:]...)
	hostile = binary.LittleEndian.AppendUint32(hostile, rawSummaryCodecVersion)
	hostile = binary.AppendUvarint(hostile, 1<<20) // 1M strings in tiny buffer
	if _, err := Decode(hostile); err == nil {
		t.Fatal("expected error on hostile string table count")
	}

	// Hostile blob length.
	var hostileBlob []byte
	hostileBlob = append(hostileBlob, rawSummaryCodecMagic[:]...)
	hostileBlob = binary.LittleEndian.AppendUint32(hostileBlob, rawSummaryCodecVersion)
	hostileBlob = binary.AppendUvarint(hostileBlob, 1)
	hostileBlob = binary.AppendUvarint(hostileBlob, 1<<30)
	if _, err := Decode(hostileBlob); err == nil {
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
	if _, err := Decode(badSum); err == nil {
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
	if _, err := Decode(zeroEntry); err == nil {
		t.Fatal("expected error on zero-length string table entry")
	}

	// Invalid top flags bit (bit 8 set beyond 0xff).
	var badTop []byte
	badTop = append(badTop, rawSummaryCodecMagic[:]...)
	badTop = binary.LittleEndian.AppendUint32(badTop, rawSummaryCodecVersion)
	badTop = binary.AppendUvarint(badTop, 0) // 0 strings
	badTop = binary.AppendUvarint(badTop, 0) // 0 blob bytes
	badTop = binary.AppendUvarint(badTop, 0) // PkgPath = ""
	badTop = append(badTop, make([]byte, 32)...)
	badTop = binary.AppendUvarint(badTop, 1<<8) // invalid top flag
	if _, err := Decode(badTop); err == nil {
		t.Fatal("expected error on invalid top flags")
	}

	// Out-of-range string ID in body.
	var badStrID []byte
	badStrID = append(badStrID, rawSummaryCodecMagic[:]...)
	badStrID = binary.LittleEndian.AppendUint32(badStrID, rawSummaryCodecVersion)
	badStrID = binary.AppendUvarint(badStrID, 0) // 0 strings
	badStrID = binary.AppendUvarint(badStrID, 0) // 0 blob bytes
	badStrID = binary.AppendUvarint(badStrID, 5) // string id 5 out of range
	if _, err := Decode(badStrID); err == nil {
		t.Fatal("expected error on out-of-range string ID")
	}

	// Invalid FuncSummary flags (bit 31 set beyond 0x7fffffff) must fail.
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
	badFF = binary.AppendUvarint(badFF, 1<<31)
	badFF = append(badFF, make([]byte, 20)...)
	if _, err := Decode(badFF); err == nil {
		t.Fatal("expected error on invalid FuncSummary flags")
	}
}
