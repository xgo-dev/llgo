package goir

import (
	"math"

	"github.com/xgo-dev/llgo/internal/bincodec"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func decodeFuncBody(
	d *bincodec.Decoder,
	p *Package,
	rec *funcData,
	checkTypeID func(uint64) TypeID,
) error {
	maxFile := uint32(len(p.srcFiles))
	nScopes := d.ReadCount(1<<16, 4)
	if d.Err() != nil {
		return d.Err()
	}
	if nScopes > 0 {
		rec.scopes = make([]LexicalScope, nScopes)
		for i := range nScopes {
			parent := d.ReadVarint()
			loc := readSrcLoc(d, maxFile)
			if d.Err() == nil && (parent < 0 || parent > int64(nScopes) || parent == int64(i+1)) {
				d.Failf("lexical scope parent %d out of range", parent)
			}
			if d.Err() != nil {
				return d.Err()
			}
			rec.scopes[i] = LexicalScope{Parent: int32(parent), Loc: loc}
		}
	}
	hasScopes := nScopes > 0

	if nArgs := d.ReadCount(1<<22, 1); nArgs > 0 {
		rec.args = make([]ssa.ValueID, nArgs)
		for i := range nArgs {
			rec.args[i] = ssa.ValueID(d.ReadUvarint())
			if d.Err() != nil {
				return d.Err()
			}
		}
	}
	if d.Err() != nil {
		return d.Err()
	}

	nVals := d.ReadCount(1<<20, 4)
	if d.Err() != nil {
		return d.Err()
	}
	rec.values = make([]valueData, nVals+1)
	for i := 1; i <= nVals; i++ {
		bid := d.ReadUvarint()
		opRaw := d.ReadUvarint()
		tid := checkTypeID(d.ReadUvarint())
		mask := d.ReadUint8()
		if d.Err() != nil {
			return d.Err()
		}
		vd := valueData{
			id:      ssa.ValueID(i),
			blockID: ssa.BlockID(bid),
			op:      Op(opRaw),
			typeID:  tid,
			mem:     ssa.NoValue,
		}
		if mask&(1<<0) != 0 {
			m := d.ReadUvarint()
			if d.Err() == nil && m > uint64(nVals) {
				d.Failf("mem ValueID %d out of range", m)
			}
			vd.mem = ssa.ValueID(m)
		}
		if mask&(1<<1) != 0 {
			off := d.ReadUvarint()
			ln := d.ReadUvarint()
			if d.Err() == nil && (off > uint64(len(rec.args)) || ln > uint64(len(rec.args))-off || ln > 0xffff) {
				d.Failf("arg slice [%d:+%d] out of range %d", off, ln, len(rec.args))
			}
			vd.argOff = uint32(off)
			vd.argLen = uint16(ln)
		}
		if mask&(1<<2) != 0 {
			vd.flags = ValueFlags(d.ReadUvarint())
		}
		if mask&(1<<3) != 0 {
			vd.auxInt = d.ReadVarint()
		}
		if mask&(1<<4) != 0 {
			asRaw := d.ReadUvarint()
			if d.Err() == nil && asRaw >= uint64(len(p.symbols)) {
				d.Failf("SymID %d out of range", asRaw)
			}
			vd.auxSym = SymID(asRaw)
		}
		if mask&(1<<5) != 0 {
			vd.auxType = checkTypeID(d.ReadUvarint())
		}
		if mask&(1<<6) != 0 {
			vd.loc = readSrcLoc(d, maxFile)
		}
		if mask&(1<<7) != 0 {
			vd.inlSite = int32(d.ReadUvarint())
		}
		if hasScopes {
			sc := d.ReadUvarint()
			if d.Err() == nil && sc > uint64(nScopes) {
				d.Failf("value scope %d out of range", sc)
			}
			vd.scope = int32(sc)
		}
		if d.Err() != nil {
			return d.Err()
		}
		rec.values[i] = vd
	}
	for _, a := range rec.args {
		if uint64(a) >= uint64(len(rec.values)) {
			d.Failf("arg ValueID %d out of range", a)
			return d.Err()
		}
	}

	nBlocks := d.ReadCount(1<<18, 6)
	if d.Err() != nil {
		return d.Err()
	}
	readEdges := func(kind string) []Edge {
		n := d.ReadCount(1<<18, 2)
		if d.Err() != nil || n == 0 {
			return nil
		}
		out := make([]Edge, n)
		for i := range n {
			eb, ei := d.ReadUvarint(), d.ReadUvarint()
			if d.Err() == nil && (eb >= uint64(nBlocks) || ei > math.MaxInt32) {
				d.Failf("%s edge (%d,%d) out of range", kind, eb, ei)
			}
			if d.Err() != nil {
				return nil
			}
			out[i] = Edge{b: ssa.BlockID(eb), i: int32(ei)}
		}
		return out
	}
	readValueIDs := func(limit int, kind string) []ssa.ValueID {
		n := d.ReadCount(limit, 1)
		if d.Err() != nil || n == 0 {
			return nil
		}
		out := make([]ssa.ValueID, n)
		for i := range n {
			vid := d.ReadUvarint()
			if d.Err() == nil && vid >= uint64(len(rec.values)) {
				d.Failf("%s ValueID %d out of range", kind, vid)
			}
			if d.Err() != nil {
				return nil
			}
			out[i] = ssa.ValueID(vid)
		}
		return out
	}

	rec.blocks = make([]blockData, nBlocks)
	for bi := range nBlocks {
		b := blockData{
			id:       ssa.BlockID(bi),
			kind:     BlockKind(d.ReadUint8()),
			preds:    readEdges("pred"),
			succs:    readEdges("succ"),
			values:   readValueIDs(1<<20, "block"),
			controls: readValueIDs(1<<16, "control"),
		}
		if nsw := d.ReadCount(1<<16, 1); nsw > 0 {
			b.swCases = make([]int64, nsw)
			for i := range nsw {
				b.swCases[i] = d.ReadVarint()
				if d.Err() != nil {
					return d.Err()
				}
			}
		}
		b.termLoc = readSrcLoc(d, maxFile)
		b.termInl = int32(d.ReadUvarint())
		if hasScopes {
			sc := d.ReadUvarint()
			if d.Err() == nil && sc > uint64(nScopes) {
				d.Failf("block termScope %d out of range", sc)
			}
			b.termScope = int32(sc)
		}
		if d.Err() != nil {
			return d.Err()
		}
		rec.blocks[bi] = b
	}
	for i := 1; i < len(rec.values); i++ {
		if uint64(rec.values[i].blockID) >= uint64(nBlocks) {
			d.Failf("value block %d out of range", rec.values[i].blockID)
			return d.Err()
		}
	}
	return decodeFuncDebug(d, p, rec, checkTypeID)
}

func decodeFuncDebug(
	d *bincodec.Decoder,
	p *Package,
	rec *funcData,
	checkTypeID func(uint64) TypeID,
) error {
	maxFile := uint32(len(p.srcFiles))
	nScopes := uint64(len(rec.scopes))
	if nVars := d.ReadCount(1<<16, 5); nVars > 0 {
		rec.vars = make([]VarDebug, nVars)
		for i := range nVars {
			name := d.ReadString(0)
			tid := checkTypeID(d.ReadUvarint())
			argIdx := d.ReadVarint()
			loc := readSrcLoc(d, maxFile)
			sc := d.ReadUvarint()
			if d.Err() == nil && sc > nScopes {
				d.Failf("var scope %d out of range", sc)
			}
			vid := d.ReadUvarint()
			if d.Err() == nil && vid >= uint64(len(rec.values)) {
				d.Failf("var ValueID %d out of range", vid)
			}
			isAddr := d.ReadBool()
			var updates []VarUpdate
			if nUp := d.ReadCount(1<<16, 6); nUp > 0 {
				updates = make([]VarUpdate, nUp)
				for ui := range nUp {
					uvid := d.ReadUvarint()
					uflags := d.ReadUint8()
					if d.Err() == nil && uflags&^0x3 != 0 {
						d.Failf("var update flags %#x invalid", uflags)
					}
					ubef := uflags&(1<<0) != 0
					uatEnd := uflags&(1<<1) != 0
					uanc := d.ReadUvarint()
					uloc := readSrcLoc(d, maxFile)
					usc := d.ReadUvarint()
					if d.Err() == nil {
						if uvid >= uint64(len(rec.values)) || usc > nScopes {
							d.Failf("var update (%d,%d) out of range", uvid, usc)
						} else if uatEnd {
							if uanc >= uint64(len(rec.blocks)) {
								d.Failf("var update block %d out of range", uanc)
							}
						} else if uanc >= uint64(len(rec.values)) {
							d.Failf("var update anchor %d out of range", uanc)
						}
					}
					if d.Err() != nil {
						return d.Err()
					}
					up := VarUpdate{
						ValueID:    ssa.ValueID(uvid),
						Before:     ubef,
						AtBlockEnd: uatEnd,
						Loc:        uloc,
						Scope:      int32(usc),
					}
					if uatEnd {
						up.AnchorBlk = ssa.BlockID(uanc)
					} else {
						up.AnchorID = ssa.ValueID(uanc)
						up.AnchorBlk = ssa.NoBlock
					}
					updates[ui] = up
				}
			}
			if d.Err() != nil {
				return d.Err()
			}
			rec.vars[i] = VarDebug{
				Name:    name,
				TypeID:  tid,
				ArgIdx:  int32(argIdx),
				Loc:     loc,
				Scope:   int32(sc),
				ValueID: ssa.ValueID(vid),
				IsAddr:  isAddr,
				Updates: updates,
			}
		}
	}
	if d.Err() != nil {
		return d.Err()
	}
	if nInl := d.ReadCount(1<<16, 5); nInl > 0 {
		rec.inlSites = make([]InlSite, nInl)
		for i := range nInl {
			csym := d.ReadString(0)
			calleeLoc := readSrcLoc(d, maxFile)
			callLoc := readSrcLoc(d, maxFile)
			parent := d.ReadVarint()
			callScope := d.ReadUvarint()
			if d.Err() == nil && (parent < -1 || parent >= int64(nInl)) {
				d.Failf("inlSite parent %d out of range", parent)
			}
			if d.Err() == nil && (callScope > nScopes || (parent >= 0 && callScope != 0)) {
				d.Failf("inlSite callScope %d out of range", callScope)
			}
			if d.Err() != nil {
				return d.Err()
			}
			rec.inlSites[i] = InlSite{
				CalleeSym: csym,
				CalleeLoc: calleeLoc,
				CallLoc:   callLoc,
				Parent:    int32(parent),
				CallScope: int32(callScope),
			}
		}
	}
	if d.Err() != nil {
		return d.Err()
	}
	for i := 1; i < len(rec.values); i++ {
		if s := rec.values[i].inlSite; s < 0 || int(s) > len(rec.inlSites) {
			d.Failf("value inlSite %d out of range", s)
			return d.Err()
		}
	}
	for bi := range rec.blocks {
		if s := rec.blocks[bi].termInl; s < 0 || int(s) > len(rec.inlSites) {
			d.Failf("block termInl %d out of range", s)
			return d.Err()
		}
	}
	return nil
}

func readSrcLoc(d *bincodec.Decoder, maxFile uint32) SrcLoc {
	fidx := d.ReadUvarint()
	line := d.ReadUvarint()
	col := d.ReadUvarint()
	if d.Err() != nil {
		return SrcLoc{}
	}
	if fidx > uint64(maxFile) {
		d.Failf("FileIdx %d out of range [0,%d]", fidx, maxFile)
		return SrcLoc{}
	}
	return SrcLoc{FileIdx: uint32(fidx), Line: uint32(line), Col: uint32(col)}
}
