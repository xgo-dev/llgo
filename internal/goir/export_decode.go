package goir

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// DecodeExportedBodies decodes a binary snapshot produced by
// EncodeExportedBodies into a frozen, read-only *Package safe for concurrent
// cross-package body and signature reads.
func DecodeExportedBodies(data []byte) (*Package, error) {
	if len(data) < len(exportIRMagic)+2 {
		return nil, errors.New("goir: exported IR snapshot truncated")
	}
	if !slices.Equal(data[:len(exportIRMagic)], exportIRMagic[:]) {
		return nil, errors.New("goir: invalid exported IR magic")
	}
	r := exportReader{b: data[len(exportIRMagic):]}

	pkgPath, err := r.str()
	if err != nil {
		return nil, err
	}
	wsByte, err := r.byte()
	if err != nil {
		return nil, err
	}
	asByte, err := r.byte()
	if err != nil {
		return nil, err
	}
	ws, as := int64(wsByte), int64(asByte)
	if (ws != 4 && ws != 8) || (as != 4 && as != 8) || as > ws {
		return nil, fmt.Errorf("goir: invalid exported IR widths (%d, %d)", ws, as)
	}

	p := NewPackage(pkgPath, ws, as)

	nTypes, err := r.count(1<<20, 7)
	if err != nil {
		return nil, err
	}
	p.types = make([]typeRecord, nTypes+1)
	p.types[0] = typeRecord{id: 0, kind: TypeMem, size: 0, align: 1}
	checkTypeID := func(id uint64) (TypeID, error) {
		if id >= uint64(len(p.types)) {
			return 0, fmt.Errorf("goir: exported IR TypeID %d out of range [0,%d)", id, len(p.types))
		}
		return TypeID(id), nil
	}

	for i := 1; i <= nTypes; i++ {
		kindB, err := r.byte()
		if err != nil {
			return nil, err
		}
		name, err := r.str()
		if err != nil {
			return nil, err
		}
		size, err := r.varint()
		if err != nil {
			return nil, err
		}
		align, err := r.varint()
		if err != nil {
			return nil, err
		}
		flags, err := r.byte()
		if err != nil {
			return nil, err
		}
		ccB, err := r.byte()
		if err != nil {
			return nil, err
		}
		chanDir, err := r.byte()
		if err != nil {
			return nil, err
		}
		tr := typeRecord{
			id:         TypeID(i),
			kind:       TypeKind(kindB),
			name:       name,
			size:       size,
			align:      align,
			hostLayout: flags&(1<<0) != 0,
			incomplete: flags&(1<<1) != 0,
			variadic:   flags&(1<<2) != 0,
			hasPtrs:    flags&(1<<3) != 0,
			callConv:   directive.CallConv(ccB),
			chanDir:    chanDir,
		}
		switch tr.kind {
		case TypePointer, TypeSlice, TypeChan:
			raw, err := r.uvarint()
			if err != nil {
				return nil, err
			}
			if tr.elemID, err = checkTypeID(raw); err != nil {
				return nil, err
			}
		case TypeArray, TypeVector:
			raw, err := r.uvarint()
			if err != nil {
				return nil, err
			}
			if tr.elemID, err = checkTypeID(raw); err != nil {
				return nil, err
			}
			if tr.arrayLen, err = r.varint(); err != nil {
				return nil, err
			}
		case TypeMap:
			kRaw, err := r.uvarint()
			if err != nil {
				return nil, err
			}
			eRaw, err := r.uvarint()
			if err != nil {
				return nil, err
			}
			if tr.keyID, err = checkTypeID(kRaw); err != nil {
				return nil, err
			}
			if tr.elemID, err = checkTypeID(eRaw); err != nil {
				return nil, err
			}
		case TypeStruct:
			nf, err := r.count(1<<16, 6)
			if err != nil {
				return nil, err
			}
			if nf > 0 {
				tr.fields = make([]FieldDesc, nf)
				for fi := range nf {
					fn, err := r.str()
					if err != nil {
						return nil, err
					}
					fp, err := r.str()
					if err != nil {
						return nil, err
					}
					ftRaw, err := r.uvarint()
					if err != nil {
						return nil, err
					}
					ft, err := checkTypeID(ftRaw)
					if err != nil {
						return nil, err
					}
					off, err := r.varint()
					if err != nil {
						return nil, err
					}
					emb, err := r.byte()
					if err != nil {
						return nil, err
					}
					tag, err := r.str()
					if err != nil {
						return nil, err
					}
					tr.fields[fi] = FieldDesc{
						Name:     fn,
						PkgPath:  fp,
						TypeID:   ft,
						Offset:   off,
						Embedded: emb != 0,
						Tag:      tag,
					}
				}
			}
		case TypeInterface:
			nm, err := r.count(1<<16, 3)
			if err != nil {
				return nil, err
			}
			if nm > 0 {
				tr.methods = make([]MethodDesc, nm)
				for mi := range nm {
					mn, err := r.str()
					if err != nil {
						return nil, err
					}
					mp, err := r.str()
					if err != nil {
						return nil, err
					}
					msRaw, err := r.uvarint()
					if err != nil {
						return nil, err
					}
					ms, err := checkTypeID(msRaw)
					if err != nil {
						return nil, err
					}
					tr.methods[mi] = MethodDesc{Name: mn, PkgPath: mp, SigID: ms}
				}
			}
		case TypeFunc:
			np, err := r.count(1<<16, 1)
			if err != nil {
				return nil, err
			}
			if np > 0 {
				tr.params = make([]TypeID, np)
				for pi := range np {
					raw, err := r.uvarint()
					if err != nil {
						return nil, err
					}
					if tr.params[pi], err = checkTypeID(raw); err != nil {
						return nil, err
					}
				}
			}
			nr, err := r.count(1<<16, 1)
			if err != nil {
				return nil, err
			}
			if nr > 0 {
				tr.results = make([]TypeID, nr)
				for ri := range nr {
					raw, err := r.uvarint()
					if err != nil {
						return nil, err
					}
					if tr.results[ri], err = checkTypeID(raw); err != nil {
						return nil, err
					}
				}
			}
		case TypeTuple:
			ne, err := r.count(1<<16, 1)
			if err != nil {
				return nil, err
			}
			if ne > 0 {
				tr.tupleElems = make([]TypeID, ne)
				for ei := range ne {
					raw, err := r.uvarint()
					if err != nil {
						return nil, err
					}
					if tr.tupleElems[ei], err = checkTypeID(raw); err != nil {
						return nil, err
					}
				}
			}
		}
		p.types[i] = tr
	}

	nSyms, err := r.count(1<<20, 1)
	if err != nil {
		return nil, err
	}
	p.symbols = make([]string, nSyms+1)
	for i := 1; i <= nSyms; i++ {
		s, err := r.str()
		if err != nil {
			return nil, err
		}
		p.symbols[i] = s
	}

	nFuncs, err := r.count(1<<20, 5)
	if err != nil {
		return nil, err
	}
	p.funcs = make([]*funcData, nFuncs)
	p.funcIndex = make(map[string]int, nFuncs)
	for fi := range nFuncs {
		sym, err := r.str()
		if err != nil {
			return nil, err
		}
		sigRaw, err := r.uvarint()
		if err != nil {
			return nil, err
		}
		sigID, err := checkTypeID(sigRaw)
		if err != nil {
			return nil, err
		}
		polRaw, err := r.uvarint()
		if err != nil {
			return nil, err
		}
		tf, err := r.str()
		if err != nil {
			return nil, err
		}
		hasBody, err := r.byte()
		if err != nil {
			return nil, err
		}
		rec := &funcData{
			sym:            sym,
			sigID:          sigID,
			policy:         FuncPolicy(polRaw),
			targetFeatures: tf,
			pkg:            p,
			committed:      true,
		}
		if hasBody != 0 {
			if err := decodeFuncBody(&r, p, rec, checkTypeID); err != nil {
				return nil, err
			}
		}
		p.funcs[fi] = rec
		p.funcIndex[sym] = fi
	}

	p.frozen.Store(true)
	return p, nil
}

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
		rec.blocks[bi] = b
	}
	for i := 1; i < len(rec.values); i++ {
		if uint64(rec.values[i].blockID) >= uint64(nBlocks) {
			return fmt.Errorf("goir: exported IR value block %d out of range", rec.values[i].blockID)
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
