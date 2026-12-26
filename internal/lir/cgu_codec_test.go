package lir

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"reflect"
	"testing"
)

func TestCGUCodecRoundTrip(t *testing.T) {
	c := NewCGU("p", 8)
	i1 := c.AddType(PhysI1, 1, 1)
	i32 := c.AddType(PhysI32, 4, 4)
	ptr := c.AddType(PhysPtr, 8, 8)
	pad := c.AddArrayType(c.AddType(PhysI8, 1, 1), 4)
	record := c.AddStructTypeWithPadding(16, 8, true, []TypeID{i32, pad, ptr}, []bool{false, true, false})
	c.AddVecType(i32, 4)
	c.Globals = []Global{{
		Sym: "p.Table", TypeID: record, TLSModel: TLSInitialExec, Align: 8,
		Data:   []byte{0xff, 1, 2, 3, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
		Relocs: []Reloc{{Kind: RelocAbsPtr, Offset: 8, Sym: "p.F", Addend: -4}},
	}}
	sig := FuncSig{
		CallConv: CCC, Params: []ParamSpec{{TypeID: i32, Sign: SignUnsigned}},
		Results: []TypeID{i32}, ResultSpecs: []ResultSpec{{TypeID: i32, Sign: SignSigned}},
	}
	c.AddFunc(FuncSpec{Sym: "external", Sig: sig})
	f := c.AddFunc(FuncSpec{
		Sym: "p.F", Sig: FuncSig{Results: []TypeID{i32}},
		Attr: AttrNoInline, Section: SectionAttr{Kind: 3, Name: ".text.f"},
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

	loc := SrcLoc{FileIdx: c.InternSrcFile("p/f.go"), Line: 5, Col: 2}
	dt := c.AddDebugType(DebugType{Kind: DebugTypeBasic, Name: "int32", SizeBytes: 4, AlignBytes: 4, Encoding: DWATESigned})
	sites := []DebugInlSite{{CalleeSym: "p.g", CallLoc: loc, CallVal: x, Parent: -1}}
	f.Value(x).SetLoc(loc)
	f.Value(x).SetInlSite(1)
	f.Block(right).SetTermLoc(loc)
	f.Block(right).SetTermInlSite(1)
	v := FuncVarMeta{Name: "result", TypeID: i32, DebugType: dt, ValueID: phi, Loc: loc}
	f.DebugMeta = &FuncDebugMeta{Name: "F", Loc: loc, RetDebugType: dt, Vars: []FuncVarMeta{v}, InlSites: sites}
	c.Debug = &DebugInfo{
		DWARFVersion: 5, AddrSize: 8, Files: c.SrcFiles, Types: c.DebugTypes,
		Subprograms: []DebugSubprogram{{
			Sym: "p.F", IsDefined: true, Loc: loc, RetDebugType: dt,
			Vars: []DebugVar{DebugVar(v)}, InlSites: sites,
		}},
	}
	c.Hash = c.ComputeHash()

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
	if got.InternSrcFile("p/f.go") != loc.FileIdx || !reflect.DeepEqual(got, c) {
		t.Fatal("CGU arenas or metadata changed across the round trip")
	}
	fn := got.Func("p.F")
	if fn.Block(join).Pred(0) != right || fn.Value(phi).Arg(0) != fn.Value(x) || fn.Value(x).Block() != fn.Block(right) {
		t.Fatal("incorrect predecessor order or stale SSA owner pointers")
	}
	opts := ShardOptions{SoloFuncWeight: 1}
	shards, err := ShardCGU(got, opts)
	if err != nil || len(shards) < 2 {
		t.Fatalf("shard decoded CGU: got %d shards, err %v", len(shards), err)
	}
	want, err := ShardCGU(c, opts)
	if err != nil || len(want) != len(shards) {
		t.Fatalf("shard original CGU: got %d shards, err %v", len(want), err)
	}
	for i, sc := range shards {
		if sc.Hash != want[i].Hash {
			t.Fatalf("shard %s changed its content hash", sc.ID)
		}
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
	typeCount := len(cguHeader) + 3 + len(c.Hash)
	reject(seal(binary.AppendVarint(bytes.Clone(payload[:typeCount]), 1<<32)))
}
