package goir

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/xgo-dev/llgo/internal/ssa"
)

func decodeFuncBody(
	r *exportReader,
	p *Package,
	rec *funcData,
	checkTypeID func(uint64) (TypeID, error),
) error {
	nArgs, err := r.count(1<<22, 1)
	if err != nil {
		return err
	}
	if nArgs > 0 {
		rec.args = make([]ssa.ValueID, nArgs)
		for i := range nArgs {
			a, err := r.uvarint()
			if err != nil {
				return err
			}
			rec.args[i] = ssa.ValueID(a)
		}
	}

	nVals, err := r.count(1<<20, 4)
	if err != nil {
		return err
	}
	rec.values = make([]valueData, nVals+1)
	for i := 1; i <= nVals; i++ {
		bid, err := r.uvarint()
		if err != nil {
			return err
		}
		opRaw, err := r.uvarint()
		if err != nil {
			return err
		}
		tidRaw, err := r.uvarint()
		if err != nil {
			return err
		}
		tid, err := checkTypeID(tidRaw)
		if err != nil {
			return err
		}
		mask, err := r.byte()
		if err != nil {
			return err
		}
		vd := valueData{
			id:      ssa.ValueID(i),
			blockID: ssa.BlockID(bid),
			op:      Op(opRaw),
			typeID:  tid,
			mem:     ssa.NoValue,
		}
		if mask&(1<<0) != 0 {
			m, err := r.uvarint()
			if err != nil {
				return err
			}
			if m > uint64(nVals) {
				return fmt.Errorf("goir: exported IR mem ValueID %d out of range", m)
			}
			vd.mem = ssa.ValueID(m)
		}
		if mask&(1<<1) != 0 {
			off, err := r.uvarint()
			if err != nil {
				return err
			}
			ln, err := r.uvarint()
			if err != nil {
				return err
			}
			if off > uint64(len(rec.args)) || ln > uint64(len(rec.args))-off || ln > 0xffff {
				return fmt.Errorf("goir: exported IR arg slice [%d:+%d] out of range %d", off, ln, len(rec.args))
			}
			vd.argOff = uint32(off)
			vd.argLen = uint16(ln)
		}
		if mask&(1<<2) != 0 {
			fl, err := r.uvarint()
			if err != nil {
				return err
			}
			vd.flags = ValueFlags(fl)
		}
		if mask&(1<<3) != 0 {
			ai, err := r.varint()
			if err != nil {
				return err
			}
			vd.auxInt = ai
		}
		if mask&(1<<4) != 0 {
			asRaw, err := r.uvarint()
			if err != nil {
				return err
			}
			if asRaw >= uint64(len(p.symbols)) {
				return fmt.Errorf("goir: exported IR SymID %d out of range", asRaw)
			}
			vd.auxSym = SymID(asRaw)
		}
		if mask&(1<<5) != 0 {
			atRaw, err := r.uvarint()
			if err != nil {
				return err
			}
			if vd.auxType, err = checkTypeID(atRaw); err != nil {
				return err
			}
		}
		if mask&(1<<6) != 0 {
			loc, err := r.srcLoc(uint32(len(p.srcFiles)))
			if err != nil {
				return err
			}
			vd.loc = loc
		}
		if mask&(1<<7) != 0 {
			site, err := r.uvarint()
			if err != nil {
				return err
			}
			vd.inlSite = int32(site)
		}
		rec.values[i] = vd
	}
	for _, a := range rec.args {
		if uint64(a) >= uint64(len(rec.values)) {
			return fmt.Errorf("goir: exported IR arg ValueID %d out of range", a)
		}
	}

	nBlocks, err := r.count(1<<18, 6)
	if err != nil {
		return err
	}
	rec.blocks = make([]blockData, nBlocks)
	for bi := range nBlocks {
		kindB, err := r.byte()
		if err != nil {
			return err
		}
		b := blockData{
			id:   ssa.BlockID(bi),
			kind: BlockKind(kindB),
		}
		np, err := r.count(1<<18, 2)
		if err != nil {
			return err
		}
		if np > 0 {
			b.preds = make([]Edge, np)
			for i := range np {
				eb, err := r.uvarint()
				if err != nil {
					return err
				}
				ei, err := r.uvarint()
				if err != nil {
					return err
				}
				if eb >= uint64(nBlocks) {
					return fmt.Errorf("goir: exported IR pred block %d out of range", eb)
				}
				b.preds[i] = Edge{b: ssa.BlockID(eb), i: int(ei)}
			}
		}
		ns, err := r.count(1<<18, 2)
		if err != nil {
			return err
		}
		if ns > 0 {
			b.succs = make([]Edge, ns)
			for i := range ns {
				eb, err := r.uvarint()
				if err != nil {
					return err
				}
				ei, err := r.uvarint()
				if err != nil {
					return err
				}
				if eb >= uint64(nBlocks) {
					return fmt.Errorf("goir: exported IR succ block %d out of range", eb)
				}
				b.succs[i] = Edge{b: ssa.BlockID(eb), i: int(ei)}
			}
		}
		nv, err := r.count(1<<20, 1)
		if err != nil {
			return err
		}
		if nv > 0 {
			b.values = make([]ssa.ValueID, nv)
			for i := range nv {
				vid, err := r.uvarint()
				if err != nil {
					return err
				}
				if vid >= uint64(len(rec.values)) {
					return fmt.Errorf("goir: exported IR block ValueID %d out of range", vid)
				}
				b.values[i] = ssa.ValueID(vid)
			}
		}
		nc, err := r.count(1<<16, 1)
		if err != nil {
			return err
		}
		if nc > 0 {
			b.controls = make([]ssa.ValueID, nc)
			for i := range nc {
				cid, err := r.uvarint()
				if err != nil {
					return err
				}
				if cid >= uint64(len(rec.values)) {
					return fmt.Errorf("goir: exported IR control ValueID %d out of range", cid)
				}
				b.controls[i] = ssa.ValueID(cid)
			}
		}
		nsw, err := r.count(1<<16, 1)
		if err != nil {
			return err
		}
		if nsw > 0 {
			b.swCases = make([]int64, nsw)
			for i := range nsw {
				sc, err := r.varint()
				if err != nil {
					return err
				}
				b.swCases[i] = sc
			}
		}
		tLoc, err := r.srcLoc(uint32(len(p.srcFiles)))
		if err != nil {
			return err
		}
		tInl, err := r.uvarint()
		if err != nil {
			return err
		}
		b.termLoc = tLoc
		b.termInl = int32(tInl)
		rec.blocks[bi] = b
	}
	for i := 1; i < len(rec.values); i++ {
		if uint64(rec.values[i].blockID) >= uint64(nBlocks) {
			return fmt.Errorf("goir: exported IR value block %d out of range", rec.values[i].blockID)
		}
	}
	return decodeFuncDebug(r, p, rec, checkTypeID)
}

func decodeFuncDebug(
	r *exportReader,
	p *Package,
	rec *funcData,
	checkTypeID func(uint64) (TypeID, error),
) error {
	maxFile := uint32(len(p.srcFiles))
	nVars, err := r.count(1<<16, 5)
	if err != nil {
		return err
	}
	if nVars > 0 {
		rec.vars = make([]VarDebug, nVars)
		for i := range nVars {
			name, err := r.str()
			if err != nil {
				return err
			}
			tidRaw, err := r.uvarint()
			if err != nil {
				return err
			}
			tid, err := checkTypeID(tidRaw)
			if err != nil {
				return err
			}
			argIdx, err := r.varint()
			if err != nil {
				return err
			}
			loc, err := r.srcLoc(maxFile)
			if err != nil {
				return err
			}
			vid, err := r.uvarint()
			if err != nil {
				return err
			}
			if vid >= uint64(len(rec.values)) {
				return fmt.Errorf("goir: exported IR var ValueID %d out of range", vid)
			}
			isAddr, err := r.byte()
			if err != nil {
				return err
			}
			rec.vars[i] = VarDebug{
				Name:    name,
				TypeID:  tid,
				ArgIdx:  int32(argIdx),
				Loc:     loc,
				ValueID: ssa.ValueID(vid),
				IsAddr:  isAddr != 0,
			}
		}
	}
	nInl, err := r.count(1<<16, 4)
	if err != nil {
		return err
	}
	if nInl > 0 {
		rec.inlSites = make([]InlSite, nInl)
		for i := range nInl {
			csym, err := r.str()
			if err != nil {
				return err
			}
			calleeLoc, err := r.srcLoc(maxFile)
			if err != nil {
				return err
			}
			callLoc, err := r.srcLoc(maxFile)
			if err != nil {
				return err
			}
			parent, err := r.varint()
			if err != nil {
				return err
			}
			if parent < -1 || parent >= int64(nInl) {
				return fmt.Errorf("goir: exported IR inlSite parent %d out of range", parent)
			}
			rec.inlSites[i] = InlSite{
				CalleeSym: csym,
				CalleeLoc: calleeLoc,
				CallLoc:   callLoc,
				Parent:    int32(parent),
			}
		}
	}
	for i := 1; i < len(rec.values); i++ {
		if s := rec.values[i].inlSite; s < 0 || int(s) > len(rec.inlSites) {
			return fmt.Errorf("goir: exported IR value inlSite %d out of range", s)
		}
	}
	for bi := range rec.blocks {
		if s := rec.blocks[bi].termInl; s < 0 || int(s) > len(rec.inlSites) {
			return fmt.Errorf("goir: exported IR block termInl %d out of range", s)
		}
	}
	return nil
}

type exportReader struct {
	b   []byte
	off int
}

func (r *exportReader) byte() (byte, error) {
	if r.off >= len(r.b) {
		return 0, errors.New("goir: unexpected EOF in exported IR")
	}
	v := r.b[r.off]
	r.off++
	return v, nil
}

func (r *exportReader) uvarint() (uint64, error) {
	v, n := binary.Uvarint(r.b[r.off:])
	if n <= 0 {
		return 0, errors.New("goir: invalid uvarint in exported IR")
	}
	r.off += n
	return v, nil
}

func (r *exportReader) varint() (int64, error) {
	v, n := binary.Varint(r.b[r.off:])
	if n <= 0 {
		return 0, errors.New("goir: invalid varint in exported IR")
	}
	r.off += n
	return v, nil
}

func (r *exportReader) remaining() int {
	return len(r.b) - r.off
}

func (r *exportReader) count(limit, minRecordBytes int) (int, error) {
	v, err := r.uvarint()
	if err != nil {
		return 0, err
	}
	if v > uint64(limit) {
		return 0, fmt.Errorf("goir: exported IR count %d exceeds limit %d", v, limit)
	}
	if minRecordBytes < 1 {
		minRecordBytes = 1
	}
	if maxAvail := uint64(r.remaining() / minRecordBytes); v > maxAvail {
		return 0, fmt.Errorf("goir: exported IR count %d exceeds remaining input (%d bytes)", v, r.remaining())
	}
	return int(v), nil
}

func (r *exportReader) srcLoc(maxFile uint32) (SrcLoc, error) {
	fidx, err := r.uvarint()
	if err != nil {
		return SrcLoc{}, err
	}
	if fidx > uint64(maxFile) {
		return SrcLoc{}, fmt.Errorf("goir: exported IR FileIdx %d out of range [0,%d]", fidx, maxFile)
	}
	line, err := r.uvarint()
	if err != nil {
		return SrcLoc{}, err
	}
	col, err := r.uvarint()
	if err != nil {
		return SrcLoc{}, err
	}
	return SrcLoc{FileIdx: uint32(fidx), Line: uint32(line), Col: uint32(col)}, nil
}

func (r *exportReader) str() (string, error) {
	n, err := r.uvarint()
	if err != nil {
		return "", err
	}
	if n > uint64(len(r.b)-r.off) {
		return "", errors.New("goir: truncated string in exported IR")
	}
	s := string(r.b[r.off : r.off+int(n)])
	r.off += int(n)
	return s, nil
}
