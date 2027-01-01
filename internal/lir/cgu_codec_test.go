package lir

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"reflect"
	"strings"
	"testing"
)

func TestCGUCodecRoundTrip(t *testing.T) {
	t.Run("with DWARF", func(t *testing.T) { testCGUCodecRoundTrip(t, true) })
	t.Run("without DWARF", func(t *testing.T) { testCGUCodecRoundTrip(t, false) })
}

func testCGUCodecRoundTrip(t *testing.T, dwarf bool) {
	c := NewCGU("p", 8)
	i1 := c.AddType(PhysI1, 1, 1)
	i32 := c.AddType(PhysI32, 4, 4)
	ptr := c.AddType(PhysPtr, 8, 8)
	pad := c.AddArrayType(c.AddType(PhysI8, 1, 1), 4)
	record := c.AddStructTypeWithPadding(16, 8, true, []TypeID{i32, pad, ptr}, []bool{false, true, false})
	c.AddVecType(i32, 4)
	c.Globals = []Global{{
		Sym: "p.Table", TypeID: record, TLSModel: TLSInitialExec, Align: 8,
		Data: []byte{0xff, 1, 2, 3, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
		Relocs: []Reloc{
			{Kind: RelocBaseRel32, Offset: 0, Sym: "p.Table"},
			{Kind: RelocBaseRel32Func, Offset: 4, Sym: "p.F"},
			{Kind: RelocAbsPtr, Offset: 8, Sym: "p.F", Addend: -4},
		},
	}}
	sig := FuncSig{
		CallConv: CCC, Params: []ParamSpec{{TypeID: i32, Sign: SignUnsigned}},
		Results: []TypeID{i32}, ResultSpecs: []ResultSpec{{TypeID: i32, Sign: SignSigned}},
	}
	c.AddFunc(FuncSpec{Sym: "external", Sig: sig})
	f := c.AddFunc(FuncSpec{
		Sym: "p.F", Sig: FuncSig{Params: []ParamSpec{}, Results: []TypeID{i32}},
		Attr: AttrNoInline | AttrNoRace, Section: SectionAttr{Kind: 3, Name: ".text.f"},
		Platform: PlatformAttr{TargetFeatures: "+simd128"},
	})
	entry, left, right, join := f.AddBlock(), f.AddBlock(), f.AddBlock(), f.AddBlock()
	flag := f.AddValue(entry, OpConstInt, i1, 1, "")
	f.SetBlock(entry, BlockIf, []ValueID{flag}, []BlockID{left, right})
	// Insert the edges in the opposite order to the blocks and the
	// incoming instructions after the Phi. The ID order matters for both.
	phi := f.AddValue(join, OpPhi, i32, 0, "")
	f.SetBlock(join, BlockRet, []ValueID{phi}, nil)
	call := func(block BlockID, val int64) ValueID {
		arg := f.AddValue(block, OpConstInt, i32, val, "")
		id := f.AddValue(block, OpCall, i32, int64(CCC), "external", arg)
		f.SetCallSig(id, sig)
		f.Value(id).SetFlags(FlagNoUnwind | FlagGuardedWPD)
		f.SetBlock(block, BlockPlain, nil, []BlockID{join})
		return id
	}
	x, y := call(right, -17), call(left, 42)
	f.SetValueArgs(phi, x, y)

	// OwnerSym keeps a synthesized companion with its parent even
	// when the name has no recognized suffix. A second root ensures
	// this fixture exercises a real split under the small-data policy.
	companion := c.AddFunc(FuncSpec{Sym: "p.companion", OwnerSym: "p.F", Attr: AttrWrapper})
	companion.SetBlock(companion.AddBlock(), BlockRet, nil, nil)
	other := c.AddFunc(FuncSpec{Sym: "p.other", Sig: FuncSig{Params: []ParamSpec{{
		TypeID: ptr, Attr: ParamNonNull, DerefBytes: 16,
	}}}})
	b := other.AddBlock()
	other.AddValue(b, OpParam, ptr, 0, "")
	other.SetBlock(b, BlockRet, nil, nil)

	c.SrcFiles = []string{"p/f.go"}
	loc := SrcLoc{FileIdx: 1, Line: 5, Col: 2}
	dt := c.AddDebugType(DebugType{Kind: DebugTypeBasic, Name: "int32", SizeBytes: 4, AlignBytes: 4, Encoding: DWATESigned})
	sites := []DebugInlSite{{CalleeSym: "p.g", CallLoc: loc, CallVal: x, Parent: -1}}
	f.Value(x).SetLoc(loc)
	f.Value(x).SetInlSite(1)
	f.Block(right).SetTermLoc(loc)
	f.Block(right).SetTermInlSite(1)
	v := FuncVarMeta{Name: "result", TypeID: i32, DebugType: dt, ValueID: phi, Loc: loc}
	f.DebugMeta = &FuncDebugMeta{Name: "F", Loc: loc, RetDebugType: dt, Vars: []FuncVarMeta{v}, InlSites: sites}
	if dwarf {
		c.Debug = &DebugInfo{
			DWARFVersion: 5, AddrSize: 8, Files: c.SrcFiles, Types: c.DebugTypes,
			Subprograms: []DebugSubprogram{{
				Sym: "p.F", IsDefined: true, Loc: loc, RetDebugType: dt,
				Vars: []DebugVar{DebugVar(v)}, InlSites: sites,
			}},
		}
	}
	c.Freeze()

	raw, err := EncodeCGU(c)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeCGU(raw)
	if err != nil {
		t.Fatal(err)
	}
	again, err := EncodeCGU(got)
	if err != nil || !bytes.Equal(raw, again) {
		t.Fatalf("re-encoding changed the snapshot: %v", err)
	}
	clear(raw)
	if !got.IsFrozen() || got.SrcFile(loc.FileIdx) != "p/f.go" || !reflect.DeepEqual(got, c) {
		t.Fatal("CGU arenas or metadata changed across the round trip")
	}
	fn := got.Func("p.F")
	if fn.Block(join).Pred(0) != right || fn.Value(phi).Arg(0) != fn.Value(x) || fn.Value(x).Block() != fn.Block(right) {
		t.Fatal("incorrect predecessor order or stale SSA owner pointers")
	}
	opts := ShardOptions{SoloFuncWeight: 1}
	want, err := PlanShards(c, opts)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := PlanShards(got, opts)
	if err != nil {
		t.Fatal(err)
	}
	if plan.NumShards() < 2 || plan.NumShards() != want.NumShards() {
		t.Fatalf("decoded CGU planned %d shards, original %d", plan.NumShards(), want.NumShards())
	}
	for i := range plan.NumShards() {
		sc, err := MaterializeShard(plan, i)
		if err != nil {
			t.Fatal(err)
		}
		if !sc.IsFrozen() || sc.Hash != want.ContentHash(i) || sc.Hash != sc.ComputeHash() {
			t.Fatalf("shard %s changed its content hash", sc.ID)
		}
		if sc.Func("p.companion") != nil && sc.Func("p.F") == nil {
			t.Fatal("companion separated from owner")
		}
	}
}

func TestCGUCodecUnsealedEntry(t *testing.T) {
	c := NewCGU("entry", 2)
	ptr := c.AddType(PhysPtr, 2, 1)
	c.Globals = []Global{{Sym: "handler", TypeID: ptr, Data: []byte{0, 0},
		Relocs: []Reloc{{Kind: RelocAbsFuncPtr, Sym: "entry"}}}}
	raw, err := EncodeCGU(c)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeCGU(raw)
	if err != nil {
		t.Fatal(err)
	}
	if c.IsFrozen() || c.Hash != ([32]byte{}) || !got.IsFrozen() || got.Hash != c.ComputeHash() {
		t.Fatal("expected a sealed copy without mutating the original")
	}
	got.ID = "tampered"
	if _, err := EncodeCGU(got); err == nil {
		t.Fatal("encoded a mutated frozen CGU")
	}
}

func TestCGUCodecRejectsInvalidInput(t *testing.T) {
	c := NewCGU("p", 8)
	i32 := c.AddType(PhysI32, 4, 4)
	f := c.AddFunc(FuncSpec{Sym: "p.f"})
	b := f.AddBlock()
	v := f.AddValue(b, OpConstInt, i32, 1, "")
	f.SetBlock(b, BlockRet, nil, nil)
	c.Hash = c.ComputeHash()
	f.Value(v).AuxInt = 2
	if _, err := EncodeCGU(c); err == nil || !strings.Contains(err.Error(), "stale content hash") {
		t.Fatalf("encoding with stale hash: %v", err)
	}

	f.Value(v).Op = numOps
	if err := c.Verify(); err == nil || !strings.Contains(err.Error(), "unknown opcode") {
		t.Fatalf("verifying unknown opcode: %v", err)
	}
	if _, err := EncodeCGU(c); err == nil || !strings.Contains(err.Error(), "unknown opcode") {
		t.Fatalf("encoding unknown opcode: %v", err)
	}
}

func TestCGUCodecRejectsCorruptInput(t *testing.T) {
	if _, err := EncodeCGU(nil); err == nil {
		t.Fatal("encoded nil CGU")
	}
	c := NewCGU("p", 4)
	c.AddType(PhysI32, 4, 4)
	c.Hash = c.ComputeHash()
	raw, err := EncodeCGU(c)
	if err != nil {
		t.Fatal(err)
	}
	reject := func(data []byte) {
		t.Helper()
		if _, err := DecodeCGU(data); err == nil {
			t.Fatalf("accepted corrupt snapshot %x", data)
		}
	}
	seal := func(b []byte) []byte {
		sum := sha256.Sum256(b)
		return append(bytes.Clone(b), sum[:]...)
	}
	payload := raw[:len(raw)-sha256.Size]
	for i := range len(payload) {
		reject(seal(payload[:i]))
	}
	reject(seal(append(bytes.Clone(payload), 0)))
	bad := bytes.Clone(payload)
	bad[len(cguHeader)-1]++
	reject(seal(bad))
	bad = bytes.Clone(raw)
	bad[len(bad)-1] ^= 1
	reject(bad)

	// A checksum alone cannot validate a stale hash, invalid LIR or an
	// oversized type table. Exercise the decoder past its envelope checks.
	bad = bytes.Clone(payload)
	bad[len(cguHeader)+1] = 'q'
	reject(seal(bad))
	bad = bytes.Clone(payload)
	bad[len(cguHeader)+2] = 2 // AddrSize = 1 (signed varint)
	reject(seal(bad))
	typeCount := len(cguHeader) + 4 + len(c.Hash) // ID("p")+AddrSize(1)+LLVMWideAlign(1)+Hash
	bad = bytes.Clone(payload)
	clear(bad[typeCount-len(c.Hash) : typeCount])
	reject(seal(bad))
	reject(seal(binary.AppendVarint(bytes.Clone(payload[:typeCount]), 1<<32)))
}

func TestCGUCodecPreservesLLVMWideAlign(t *testing.T) {
	c := NewCGU("wide", 4)
	c.SetLLVMWideAlign(8)
	i64 := c.AddType(PhysI64, 8, 4)
	f := c.AddFunc(FuncSpec{Sym: "wide.f", Sig: FuncSig{Results: []TypeID{i64}}})
	b := f.AddBlock()
	v := f.AddValue(b, OpConstInt, i64, 7, "")
	f.SetBlock(b, BlockRet, []ValueID{v}, nil)
	raw, err := EncodeCGU(c)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeCGU(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got.LLVMWideAlign() != 8 {
		t.Fatalf("decoded LLVMWideAlign = %d, want 8", got.LLVMWideAlign())
	}
	if got.Hash != c.ComputeHash() {
		t.Fatal("LLVMWideAlign did not participate in the canonical hash")
	}

	plain := NewCGU("wide", 4)
	plain.AddType(PhysI64, 8, 4)
	if plain.ComputeHash() == c.ComputeHash() {
		t.Fatal("hash ignored LLVMWideAlign")
	}

	for _, bad := range []int64{-1, 3} {
		c.llvmWideAlign = bad
		if err := c.Verify(); err == nil {
			t.Fatalf("Verify accepted LLVMWideAlign %d", bad)
		}
		if _, err := EncodeCGU(c); err == nil {
			t.Fatalf("EncodeCGU accepted LLVMWideAlign %d", bad)
		}
	}
}

func TestShardCGUPreservesLLVMWideAlign(t *testing.T) {
	c := NewCGU("wide.shards", 4)
	c.SetLLVMWideAlign(8)
	i32 := c.AddType(PhysI32, 4, 4)
	for _, sym := range []string{"wide.a", "wide.b"} {
		f := c.AddFunc(FuncSpec{Sym: sym, Sig: FuncSig{Results: []TypeID{i32}}})
		b := f.AddBlock()
		v := f.AddValue(b, OpConstInt, i32, 1, "")
		f.SetBlock(b, BlockRet, []ValueID{v}, nil)
	}
	shards, err := ShardCGU(c, ShardOptions{SoloFuncWeight: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(shards) < 2 {
		t.Fatalf("got %d shards, want at least 2", len(shards))
	}
	for _, sc := range shards {
		if sc.LLVMWideAlign() != 8 {
			t.Fatalf("shard %s LLVMWideAlign = %d, want 8", sc.ID, sc.LLVMWideAlign())
		}
	}
	if shards[0].Hash == shards[1].Hash {
		t.Fatal("shard hashes unexpectedly match")
	}
}
