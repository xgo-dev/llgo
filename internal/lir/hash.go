package lir

import (
	"crypto/sha256"
	"encoding/binary"
	"slices"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// ComputeHash computes the canonical SHA-256 content digest of c (covering ID,
// AddrSize, physical types, globals, relocs, function signatures/bodies, and
// optional DWARF DebugInfo).
func (c *CGU) ComputeHash() [32]byte {
	h := sha256.New()
	var buf [8]byte
	writeU64 := func(v uint64) {
		binary.LittleEndian.PutUint64(buf[:], v)
		h.Write(buf[:])
	}
	writeBool := func(b bool) {
		if b {
			writeU64(1)
		} else {
			writeU64(0)
		}
	}
	writeStr := func(s string) {
		writeU64(uint64(len(s)))
		h.Write([]byte(s))
	}

	writeFuncSig := func(sig FuncSig) {
		writeU64(uint64(sig.CallConv))
		writeBool(sig.Variadic)
		writeU64(uint64(len(sig.Params)))
		for _, p := range sig.Params {
			writeU64(uint64(p.TypeID))
			writeU64(uint64(p.LogicalType))
			writeU64(uint64(p.Attr))
			writeU64(uint64(p.Sign))
			writeU64(uint64(p.ByValSize))
		}
		writeU64(uint64(len(sig.Results)))
		for _, r := range sig.Results {
			writeU64(uint64(r))
		}
		writeU64(uint64(len(sig.ResultSpecs)))
		for _, rs := range sig.ResultSpecs {
			writeU64(uint64(rs.TypeID))
			writeU64(uint64(rs.LogicalType))
			writeU64(uint64(rs.Sign))
		}
	}

	h.Write([]byte("llgo-lir-cgu-v5\x00"))
	writeStr(c.ID)
	writeU64(uint64(c.AddrSize))
	writeU64(uint64(len(c.types)))
	for ti := range len(c.types) {
		r := &c.types[ti]
		writeU64(uint64(r.kind))
		writeU64(uint64(r.size))
		writeU64(uint64(r.align))
		writeU64(uint64(r.elemID))
		writeU64(uint64(r.arrayLen))
		writeBool(r.packed)
		writeU64(uint64(len(r.fields)))
		for _, fid := range r.fields {
			writeU64(uint64(fid))
		}
		writeU64(uint64(len(r.padFields)))
		for _, isPad := range r.padFields {
			writeBool(isPad)
		}
	}
	writeU64(uint64(len(c.Globals)))
	for i := range c.Globals {
		g := &c.Globals[i]
		writeStr(g.Sym)
		writeU64(uint64(g.TypeID))
		writeU64(uint64(g.Linkage))
		writeU64(uint64(g.Vis))
		writeU64(uint64(g.TLSModel))
		writeBool(g.ExternDecl)
		writeU64(uint64(g.Align))
		writeBool(g.Const)
		writeStr(g.Section)
		writeU64(uint64(len(g.Data)))
		h.Write(g.Data)
		writeU64(uint64(len(g.Relocs)))
		for _, rel := range g.Relocs {
			writeU64(uint64(rel.Offset))
			writeStr(rel.Sym)
			writeU64(uint64(rel.Addend))
			writeU64(uint64(rel.Kind))
		}
	}
	writeU64(uint64(len(c.Funcs)))
	for _, f := range c.Funcs {
		writeStr(f.Spec.Sym)
		writeU64(uint64(f.Spec.Linkage))
		writeU64(uint64(f.Spec.Vis))
		writeU64(uint64(f.Spec.Attr))
		writeU64(uint64(f.Spec.Section.Kind))
		writeU64(uint64(f.Spec.Section.Priority))
		writeStr(f.Spec.Section.Name)
		writeStr(f.Spec.Platform.WasmImportMod)
		writeStr(f.Spec.Platform.WasmImportName)
		writeStr(f.Spec.Platform.WasmExportName)
		writeStr(f.Spec.Platform.TargetFeatures)
		writeStr(f.Spec.Platform.Interrupt)
		writeFuncSig(f.Spec.Sig)
		writeU64(uint64(f.NumBlocks()))
		for bi := range f.NumBlocks() {
			b := f.Block(ssa.BlockID(bi))
			writeU64(uint64(b.Kind()))
			writeU64(uint64(b.NumValues()))
			for vi := range b.NumValues() {
				v := f.Value(b.ValueID(vi))
				writeU64(uint64(v.Op))
				writeU64(uint64(v.TypeID))
				writeU64(uint64(v.AuxInt))
				writeStr(v.AuxSym)
				writeU64(uint64(v.Flags))
				if c.Debug != nil {
					writeU64(uint64(v.Loc.FileIdx))
					writeU64(uint64(v.Loc.Line))
					writeU64(uint64(v.Loc.Col))
					writeU64(uint64(v.InlSite))
				}
				writeU64(uint64(v.NumArgs()))
				for ai := range v.NumArgs() {
					writeU64(uint64(v.ArgID(ai)))
				}
			}
			writeU64(uint64(b.NumControls()))
			for ci := range b.NumControls() {
				writeU64(uint64(b.Control(ci)))
			}
			writeU64(uint64(b.NumSuccs()))
			for si := range b.NumSuccs() {
				writeU64(uint64(b.Succ(si)))
			}
			writeU64(uint64(b.NumSwitchCases()))
			for ci := range b.NumSwitchCases() {
				writeU64(uint64(b.SwitchCase(ci)))
			}
			if c.Debug != nil {
				tl := b.TermLoc()
				writeU64(uint64(tl.FileIdx))
				writeU64(uint64(tl.Line))
				writeU64(uint64(tl.Col))
				writeU64(uint64(b.TermInlSite()))
			}
		}
		writeU64(uint64(len(f.callSigs)))
		if len(f.callSigs) > 0 {
			ids := make([]ssa.ValueID, 0, len(f.callSigs))
			for id := range f.callSigs {
				ids = append(ids, id)
			}
			slices.Sort(ids)
			for _, id := range ids {
				csig := f.callSigs[id]
				writeU64(uint64(id))
				writeFuncSig(csig)
			}
		}
	}
	if c.Debug == nil {
		writeU64(0)
	} else {
		d := c.Debug
		writeU64(1)
		writeStr(d.Producer)
		writeStr(d.UnitName)
		writeStr(d.Triple)
		writeStr(d.GOOS)
		writeStr(d.GOARCH)
		writeU64(uint64(d.AddrSize))
		writeU64(uint64(d.DWARFVersion))
		writeBool(d.SplitDWARF)
		writeBool(d.UseDWARFEH)
		writeU64(uint64(len(d.Files)))
		for _, fpath := range d.Files {
			writeStr(fpath)
		}
		writeU64(uint64(len(d.Types)))
		for ti := range d.Types {
			dt := &d.Types[ti]
			writeU64(uint64(dt.Kind))
			writeStr(dt.Name)
			writeU64(uint64(dt.SizeBytes))
			writeU64(uint64(dt.AlignBytes))
			writeU64(uint64(dt.Encoding))
			writeU64(uint64(dt.Elem))
			writeU64(uint64(dt.Count))
			writeU64(uint64(len(dt.Fields)))
			for _, fld := range dt.Fields {
				writeStr(fld.Name)
				writeU64(uint64(fld.Type))
				writeU64(uint64(fld.OffsetBytes))
			}
		}
		writeU64(uint64(len(d.Subprograms)))
		for i := range d.Subprograms {
			sp := &d.Subprograms[i]
			writeStr(sp.Sym)
			writeStr(sp.Name)
			writeStr(sp.LinkageName)
			writeBool(sp.IsDefined)
			writeBool(sp.IsArtificial)
			writeBool(sp.UsesCoroFrame)
			writeU64(uint64(sp.Loc.FileIdx))
			writeU64(uint64(sp.Loc.Line))
			writeU64(uint64(sp.Loc.Col))
			writeU64(uint64(sp.Line))
			writeU64(uint64(sp.RetDebugType))
			writeU64(uint64(len(sp.Vars)))
			for _, dv := range sp.Vars {
				writeStr(dv.Name)
				writeU64(uint64(dv.TypeID))
				writeU64(uint64(dv.DebugType))
				writeU64(uint64(dv.ArgIdx))
				writeU64(uint64(dv.Loc.FileIdx))
				writeU64(uint64(dv.Loc.Line))
				writeU64(uint64(dv.Loc.Col))
				writeU64(uint64(dv.LocKind))
				writeU64(uint64(dv.ValueID))
				writeU64(uint64(dv.Offset))
			}
			writeU64(uint64(len(sp.InlSites)))
			for _, inl := range sp.InlSites {
				writeStr(inl.CalleeSym)
				writeU64(uint64(inl.CalleeLoc.FileIdx))
				writeU64(uint64(inl.CalleeLoc.Line))
				writeU64(uint64(inl.CalleeLoc.Col))
				writeU64(uint64(inl.CallLoc.FileIdx))
				writeU64(uint64(inl.CallLoc.Line))
				writeU64(uint64(inl.CallLoc.Col))
				writeU64(uint64(inl.Parent))
				writeU64(uint64(inl.CallVal))
				writeU64(uint64(inl.Line))
			}
		}
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}
