package goir

import (
	"errors"
	"fmt"
	"math"
	"unsafe"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/bincodec"
)

var errCorruptExportIR = errors.New("goir: corrupt exported IR")

// DecodeExportedBodies decodes a binary snapshot produced by
// EncodeExportedBodies into a frozen, read-only *Package safe for concurrent
// cross-package body and signature reads.
func DecodeExportedBodies(data []byte) (*Package, error) {
	d := bincodec.NewDecoder(data, errCorruptExportIR)
	// Exported function bodies permit up to 1<<22 flattened arg entries (4x the
	// 1<<20 value cap), while all other tables pass tighter per-call limits.
	d.SetLimits(1<<22, 0)
	if !d.ReadMagic(exportIRMagic[:]) {
		return nil, d.Err()
	}

	p, err := decodeIR(d, false)
	if err != nil {
		return nil, err
	}
	if err := d.ExpectEOF(); err != nil {
		return nil, err
	}
	p.exportOnly = true
	p.frozen.Store(true)
	return p, nil
}

// decodeIR restores the shared type, symbol, source and SSA arenas. The
// caller restores any package-specific metadata before publishing the IR.
func decodeIR(d *bincodec.Decoder, full bool) (*Package, error) {
	pkgPath := d.ReadString(0)
	ws, as := int64(d.ReadUint8()), int64(d.ReadUint8())
	if d.Err() != nil {
		return nil, d.Err()
	}
	if (ws != 4 && ws != 8) || (as != 2 && as != 4 && as != 8) || as > ws {
		return nil, fmt.Errorf("goir: invalid exported IR widths (%d, %d)", ws, as)
	}

	p := NewPackage(pkgPath, ws, as)

	nTypes := d.ReadCount(1<<20, 7)
	if d.Err() != nil {
		return nil, d.Err()
	}
	p.types = make([]typeRecord, nTypes+1)
	p.types[0] = typeRecord{id: 0, kind: TypeMem, size: 0, align: 1}
	checkTypeID := func(id uint64) TypeID {
		if d.Err() != nil {
			return 0
		}
		if id >= uint64(len(p.types)) {
			d.Failf("TypeID %d out of range [0,%d)", id, len(p.types))
			return 0
		}
		return TypeID(id)
	}
	readTypeSlice := func() []TypeID {
		n := d.ReadCount(1<<16, 1)
		if d.Err() != nil || n == 0 {
			return nil
		}
		out := make([]TypeID, n)
		for i := range n {
			out[i] = checkTypeID(d.ReadUvarint())
			if d.Err() != nil {
				return nil
			}
		}
		return out
	}

	for i := 1; i <= nTypes; i++ {
		kindB := d.ReadUint8()
		name := d.ReadString(0)
		size := d.ReadVarint()
		align := d.ReadVarint()
		flags := d.ReadUint8()
		ccB := d.ReadUint8()
		chanDir := d.ReadUint8()
		if d.Err() != nil {
			return nil, d.Err()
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
			notInHeap:  flags&(1<<4) != 0,
			hasAnyPtr:  flags&(1<<5) != 0,
			callConv:   directive.CallConv(ccB),
			chanDir:    chanDir,
		}
		switch tr.kind {
		case TypePointer, TypeSlice, TypeChan:
			tr.elemID = checkTypeID(d.ReadUvarint())
		case TypeArray, TypeVector:
			tr.elemID = checkTypeID(d.ReadUvarint())
			tr.arrayLen = d.ReadVarint()
		case TypeMap:
			tr.keyID = checkTypeID(d.ReadUvarint())
			tr.elemID = checkTypeID(d.ReadUvarint())
		case TypeStruct:
			fieldLimit := 1 << 16
			if full {
				// A full snapshot must also represent large source structs.
				// Bound the allocation in host bytes as well as the six
				// minimum wire bytes per field checked by ReadCount.
				fieldLimit = math.MaxInt / int(unsafe.Sizeof(FieldDesc{}))
			}
			if nf := d.ReadCount(fieldLimit, 6); nf > 0 {
				tr.fields = make([]FieldDesc, nf)
				for fi := range nf {
					tr.fields[fi] = FieldDesc{
						Name:     d.ReadString(0),
						PkgPath:  d.ReadString(0),
						TypeID:   checkTypeID(d.ReadUvarint()),
						Offset:   d.ReadVarint(),
						Embedded: d.ReadBool(),
						Tag:      d.ReadString(0),
					}
					if d.Err() != nil {
						return nil, d.Err()
					}
				}
			}
		case TypeInterface:
			if nm := d.ReadCount(1<<16, 3); nm > 0 {
				tr.methods = make([]MethodDesc, nm)
				for mi := range nm {
					tr.methods[mi] = MethodDesc{
						Name:    d.ReadString(0),
						PkgPath: d.ReadString(0),
						SigID:   checkTypeID(d.ReadUvarint()),
					}
					if d.Err() != nil {
						return nil, d.Err()
					}
				}
			}
		case TypeFunc:
			tr.params = readTypeSlice()
			tr.results = readTypeSlice()
		case TypeTuple:
			tr.tupleElems = readTypeSlice()
		}
		if d.Err() != nil {
			return nil, d.Err()
		}
		p.types[i] = tr
	}

	nSyms := d.ReadCount(1<<20, 1)
	if d.Err() != nil {
		return nil, d.Err()
	}
	firstSym := 1
	if full {
		firstSym = 0
	}
	p.symbols = make([]string, nSyms+firstSym)
	for i := firstSym; i < len(p.symbols); i++ {
		p.symbols[i] = d.ReadString(0)
		if d.Err() != nil {
			return nil, d.Err()
		}
	}

	nFiles := d.ReadCount(1<<20, 1)
	if d.Err() != nil {
		return nil, d.Err()
	}
	if nFiles > 0 {
		p.srcFiles = make([]string, nFiles)
		p.srcFileIndex = make(map[string]uint32, nFiles)
		for i := range nFiles {
			f := d.ReadString(0)
			if d.Err() != nil {
				return nil, d.Err()
			}
			p.srcFiles[i] = f
			p.srcFileIndex[f] = uint32(i + 1)
		}
	}

	nPkgNames := d.ReadCount(1<<20, 2)
	if d.Err() != nil {
		return nil, d.Err()
	}
	if nPkgNames > 0 {
		p.pkgNames = make(map[string]string, nPkgNames)
		for range nPkgNames {
			path := d.ReadString(0)
			name := d.ReadString(0)
			if d.Err() != nil {
				return nil, d.Err()
			}
			if path != "" && name != "" {
				p.pkgNames[path] = name
			}
		}
	}

	nFuncs := d.ReadCount(1<<20, 5)
	if d.Err() != nil {
		return nil, d.Err()
	}
	p.funcs = make([]*funcData, nFuncs)
	p.funcIndex = make(map[string]int, nFuncs)
	maxFile := uint32(len(p.srcFiles))
	for fi := range nFuncs {
		sym := d.ReadString(0)
		sigID := checkTypeID(d.ReadUvarint())
		polRaw := d.ReadUvarint()
		tf := d.ReadString(0)
		fnLoc := readSrcLoc(d, maxFile)
		hasBody := d.ReadBool()
		if d.Err() != nil {
			return nil, d.Err()
		}
		rec := &funcData{
			sym:            sym,
			sigID:          sigID,
			policy:         FuncPolicy(polRaw),
			targetFeatures: tf,
			loc:            fnLoc,
			pkg:            p,
			committed:      true,
		}
		if hasBody {
			if err := decodeFuncBody(d, p, rec, checkTypeID); err != nil {
				return nil, err
			}
		}
		p.funcs[fi] = rec
		p.funcIndex[sym] = fi
	}

	return p, nil
}
