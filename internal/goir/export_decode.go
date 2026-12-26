package goir

import (
	"errors"
	"fmt"
	"slices"

	"github.com/xgo-dev/llgo/directive"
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
	p, err := decodeIR(&r, false)
	if err != nil {
		return nil, err
	}
	p.exportOnly = true
	p.frozen.Store(true)
	return p, nil
}

// decodeIR restores the shared type, symbol, source and SSA arenas. The
// caller restores any package-specific metadata before publishing the IR.
func decodeIR(r *exportReader, full bool) (*Package, error) {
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
	firstSym := 1
	if full {
		firstSym = 0
	}
	p.symbols = make([]string, nSyms+firstSym)
	for i := firstSym; i < len(p.symbols); i++ {
		s, err := r.str()
		if err != nil {
			return nil, err
		}
		p.symbols[i] = s
	}

	nFiles, err := r.count(1<<20, 1)
	if err != nil {
		return nil, err
	}
	if nFiles > 0 {
		p.srcFiles = make([]string, nFiles)
		p.srcFileIndex = make(map[string]uint32, nFiles)
		for i := range nFiles {
			f, err := r.str()
			if err != nil {
				return nil, err
			}
			p.srcFiles[i] = f
			p.srcFileIndex[f] = uint32(i + 1)
		}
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
		fnLoc, err := r.srcLoc(uint32(len(p.srcFiles)))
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
			loc:            fnLoc,
			pkg:            p,
			committed:      true,
		}
		if hasBody != 0 {
			if err := decodeFuncBody(r, p, rec, checkTypeID); err != nil {
				return nil, err
			}
		}
		p.funcs[fi] = rec
		p.funcIndex[sym] = fi
	}

	return p, nil
}
