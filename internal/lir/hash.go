package lir

import (
	"crypto/sha256"
	"encoding/binary"
	"hash"
	"slices"

	"github.com/xgo-dev/llgo/internal/ssa"
)

type bufferedHasher struct {
	h   hash.Hash
	buf [4096]byte
	n   int
}

func (b *bufferedHasher) flush() {
	if b.n > 0 {
		_, _ = b.h.Write(b.buf[:b.n])
		b.n = 0
	}
}

func (b *bufferedHasher) writeBytes(p []byte) {
	if len(p) == 0 {
		return
	}
	if b.n+len(p) <= len(b.buf) {
		copy(b.buf[b.n:], p)
		b.n += len(p)
		return
	}
	b.flush()
	if len(p) >= len(b.buf) {
		_, _ = b.h.Write(p)
		return
	}
	copy(b.buf[:], p)
	b.n = len(p)
}

func (b *bufferedHasher) writeU64(v uint64) {
	if b.n+8 > len(b.buf) {
		b.flush()
	}
	binary.LittleEndian.PutUint64(b.buf[b.n:], v)
	b.n += 8
}

func (b *bufferedHasher) writeBool(v bool) {
	if v {
		b.writeU64(1)
	} else {
		b.writeU64(0)
	}
}

func (b *bufferedHasher) writeStr(s string) {
	b.writeU64(uint64(len(s)))
	if len(s) == 0 {
		return
	}
	if b.n+len(s) <= len(b.buf) {
		copy(b.buf[b.n:], s)
		b.n += len(s)
		return
	}
	b.flush()
	for len(s) > 0 {
		n := copy(b.buf[:], s)
		b.n = n
		s = s[n:]
		if b.n == len(b.buf) {
			b.flush()
		}
	}
}

// cguHashDomainTag versions the canonical CGU digest wire format.
// IMPORTANT: ComputeHash (here) and hashPlannedShard (shard_plan_hash.go) MUST
// stay bit-for-bit in sync; any field addition, reordering, or format change
// must be mirrored in both functions and bump this tag.
const cguHashDomainTag = "llgo-lir-cgu-v7\x00"

// ComputeHash computes the canonical SHA-256 content digest of c (covering ID,
// AddrSize, physical types, globals, relocs, function signatures/bodies, and
// optional DWARF DebugInfo).
// Must stay bit-for-bit in sync with hashPlannedShard in shard_plan_hash.go.
func (c *CGU) ComputeHash() [32]byte {
	bh := bufferedHasher{h: sha256.New()}
	writeFuncSig := func(sig FuncSig) {
		bh.writeU64(uint64(sig.CallConv))
		bh.writeBool(sig.Variadic)
		bh.writeU64(uint64(len(sig.Params)))
		for _, p := range sig.Params {
			bh.writeU64(uint64(p.TypeID))
			bh.writeU64(uint64(p.LogicalType))
			bh.writeU64(uint64(p.Attr))
			bh.writeU64(uint64(p.Sign))
			bh.writeU64(uint64(p.ByValSize))
			bh.writeU64(uint64(p.DerefBytes))
		}
		bh.writeU64(uint64(len(sig.Results)))
		for _, r := range sig.Results {
			bh.writeU64(uint64(r))
		}
		bh.writeU64(uint64(len(sig.ResultSpecs)))
		for _, rs := range sig.ResultSpecs {
			bh.writeU64(uint64(rs.TypeID))
			bh.writeU64(uint64(rs.LogicalType))
			bh.writeU64(uint64(rs.Sign))
		}
	}

	bh.writeBytes([]byte(cguHashDomainTag))
	bh.writeStr(c.ID)
	bh.writeU64(uint64(c.AddrSize))
	bh.writeU64(uint64(len(c.types)))
	for ti := range len(c.types) {
		r := &c.types[ti]
		bh.writeU64(uint64(r.kind))
		bh.writeU64(uint64(r.size))
		bh.writeU64(uint64(r.align))
		bh.writeU64(uint64(r.elemID))
		bh.writeU64(uint64(r.arrayLen))
		bh.writeBool(r.packed)
		bh.writeU64(uint64(len(r.fields)))
		for _, fid := range r.fields {
			bh.writeU64(uint64(fid))
		}
		bh.writeU64(uint64(len(r.padFields)))
		for _, isPad := range r.padFields {
			bh.writeBool(isPad)
		}
	}
	bh.writeU64(uint64(len(c.Globals)))
	for i := range c.Globals {
		g := &c.Globals[i]
		bh.writeStr(g.Sym)
		bh.writeU64(uint64(g.TypeID))
		bh.writeU64(uint64(g.Linkage))
		bh.writeU64(uint64(g.Vis))
		bh.writeU64(uint64(g.TLSModel))
		bh.writeBool(g.ExternDecl)
		bh.writeU64(uint64(g.Align))
		bh.writeBool(g.Const)
		bh.writeBool(g.UnnamedAddr)
		bh.writeStr(g.Section)
		bh.writeU64(uint64(len(g.Data)))
		bh.writeBytes(g.Data)
		bh.writeU64(uint64(len(g.Relocs)))
		for _, rel := range g.Relocs {
			bh.writeU64(uint64(rel.Offset))
			bh.writeStr(rel.Sym)
			bh.writeU64(uint64(rel.Addend))
			bh.writeU64(uint64(rel.Kind))
		}
	}
	bh.writeU64(uint64(len(c.Funcs)))
	for _, f := range c.Funcs {
		bh.writeStr(f.Spec.Sym)
		bh.writeStr(f.Spec.OwnerSym)
		bh.writeU64(uint64(f.Spec.Linkage))
		bh.writeU64(uint64(f.Spec.Vis))
		bh.writeU64(uint64(f.Spec.Attr))
		bh.writeU64(uint64(f.Spec.Section.Kind))
		bh.writeU64(uint64(f.Spec.Section.Priority))
		bh.writeStr(f.Spec.Section.Name)
		bh.writeStr(f.Spec.Platform.WasmImportMod)
		bh.writeStr(f.Spec.Platform.WasmImportName)
		bh.writeStr(f.Spec.Platform.WasmExportName)
		bh.writeStr(f.Spec.Platform.TargetFeatures)
		writeFuncSig(f.Spec.Sig)
		bh.writeU64(uint64(f.NumBlocks()))
		for bi := range f.NumBlocks() {
			b := f.Block(ssa.BlockID(bi))
			bh.writeU64(uint64(b.Kind()))
			bh.writeU64(uint64(b.NumValues()))
			for vi := range b.NumValues() {
				v := f.Value(b.ValueID(vi))
				bh.writeU64(uint64(v.Op))
				bh.writeU64(uint64(v.TypeID))
				bh.writeU64(uint64(v.AuxInt))
				bh.writeStr(v.AuxSym)
				bh.writeU64(uint64(v.Flags))
				if c.Debug != nil {
					bh.writeU64(uint64(v.Loc.FileIdx))
					bh.writeU64(uint64(v.Loc.Line))
					bh.writeU64(uint64(v.Loc.Col))
					bh.writeU64(uint64(v.InlSite))
				}
				bh.writeU64(uint64(v.NumArgs()))
				for ai := range v.NumArgs() {
					bh.writeU64(uint64(v.ArgID(ai)))
				}
			}
			bh.writeU64(uint64(b.NumControls()))
			for ci := range b.NumControls() {
				bh.writeU64(uint64(b.Control(ci)))
			}
			bh.writeU64(uint64(b.NumSuccs()))
			for si := range b.NumSuccs() {
				bh.writeU64(uint64(b.Succ(si)))
			}
			bh.writeU64(uint64(b.NumSwitchCases()))
			for ci := range b.NumSwitchCases() {
				bh.writeU64(uint64(b.SwitchCase(ci)))
			}
			if c.Debug != nil {
				tl := b.TermLoc()
				bh.writeU64(uint64(tl.FileIdx))
				bh.writeU64(uint64(tl.Line))
				bh.writeU64(uint64(tl.Col))
				bh.writeU64(uint64(b.TermInlSite()))
			}
		}
		bh.writeU64(uint64(len(f.callSigs)))
		if len(f.callSigs) > 0 {
			ids := make([]ssa.ValueID, 0, len(f.callSigs))
			for id := range f.callSigs {
				ids = append(ids, id)
			}
			slices.Sort(ids)
			for _, id := range ids {
				csig := f.callSigs[id]
				bh.writeU64(uint64(id))
				writeFuncSig(csig)
			}
		}
	}
	if c.Debug == nil {
		bh.writeU64(0)
	} else {
		d := c.Debug
		bh.writeU64(1)
		bh.writeStr(d.Producer)
		bh.writeStr(d.UnitName)
		bh.writeStr(d.Triple)
		bh.writeStr(d.GOOS)
		bh.writeStr(d.GOARCH)
		bh.writeU64(uint64(d.AddrSize))
		bh.writeU64(uint64(d.DWARFVersion))
		bh.writeBool(d.SplitDWARF)
		bh.writeBool(d.UseDWARFEH)
		bh.writeU64(uint64(len(d.Files)))
		for _, fpath := range d.Files {
			bh.writeStr(fpath)
		}
		bh.writeU64(uint64(len(d.Types)))
		for ti := range d.Types {
			dt := &d.Types[ti]
			bh.writeU64(uint64(dt.Kind))
			bh.writeStr(dt.Name)
			bh.writeU64(uint64(dt.SizeBytes))
			bh.writeU64(uint64(dt.AlignBytes))
			bh.writeU64(uint64(dt.Encoding))
			bh.writeU64(uint64(dt.Elem))
			bh.writeU64(uint64(dt.Count))
			bh.writeU64(uint64(len(dt.Fields)))
			for _, fld := range dt.Fields {
				bh.writeStr(fld.Name)
				bh.writeU64(uint64(fld.Type))
				bh.writeU64(uint64(fld.OffsetBytes))
			}
		}
		bh.writeU64(uint64(len(d.Subprograms)))
		for i := range d.Subprograms {
			sp := &d.Subprograms[i]
			bh.writeStr(sp.Sym)
			bh.writeStr(sp.Name)
			bh.writeStr(sp.LinkageName)
			bh.writeBool(sp.IsDefined)
			bh.writeBool(sp.IsArtificial)
			bh.writeBool(sp.UsesCoroFrame)
			bh.writeU64(uint64(sp.Loc.FileIdx))
			bh.writeU64(uint64(sp.Loc.Line))
			bh.writeU64(uint64(sp.Loc.Col))
			bh.writeU64(uint64(sp.Line))
			bh.writeU64(uint64(sp.RetDebugType))
			bh.writeU64(uint64(len(sp.Vars)))
			for _, dv := range sp.Vars {
				bh.writeStr(dv.Name)
				bh.writeU64(uint64(dv.TypeID))
				bh.writeU64(uint64(dv.DebugType))
				bh.writeU64(uint64(dv.ArgIdx))
				bh.writeU64(uint64(dv.Loc.FileIdx))
				bh.writeU64(uint64(dv.Loc.Line))
				bh.writeU64(uint64(dv.Loc.Col))
				bh.writeU64(uint64(dv.LocKind))
				bh.writeU64(uint64(dv.ValueID))
				bh.writeU64(uint64(dv.Offset))
			}
			bh.writeU64(uint64(len(sp.InlSites)))
			for _, inl := range sp.InlSites {
				bh.writeStr(inl.CalleeSym)
				bh.writeU64(uint64(inl.CalleeLoc.FileIdx))
				bh.writeU64(uint64(inl.CalleeLoc.Line))
				bh.writeU64(uint64(inl.CalleeLoc.Col))
				bh.writeU64(uint64(inl.CallLoc.FileIdx))
				bh.writeU64(uint64(inl.CallLoc.Line))
				bh.writeU64(uint64(inl.CallLoc.Col))
				bh.writeU64(uint64(inl.Parent))
				bh.writeU64(uint64(inl.CallVal))
				bh.writeU64(uint64(inl.Line))
			}
		}
	}
	bh.flush()
	var out [32]byte
	bh.h.Sum(out[:0])
	return out
}
