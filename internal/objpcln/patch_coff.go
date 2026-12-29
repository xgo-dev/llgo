package objpcln

import (
	"bytes"
	"debug/pe"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
)

const (
	coffScnCntInitData           = 0x00000040
	coffScnLnkComdat             = 0x00001000
	coffScnLnkNRelocOvfl         = 0x01000000
	coffScnMemRead               = 0x40000000
	coffScnAlign1Bytes           = 0x00100000
	coffScnAlign4Bytes           = 0x00300000
	coffScnAlign8Bytes           = 0x00400000
	coffSymClassStatic           = 3
	coffComdatAssociative        = 5
	coffImageSymDebug     uint16 = 0xfffe
)

func coffPCRel32Reloc(machine uint16) (relType uint16, ok bool) {
	switch machine {
	case pe.IMAGE_FILE_MACHINE_AMD64:
		return 4, true // IMAGE_REL_AMD64_REL32
	case pe.IMAGE_FILE_MACHINE_ARM64:
		return 17, true // IMAGE_REL_ARM64_REL32
	case pe.IMAGE_FILE_MACHINE_I386:
		return 20, true // IMAGE_REL_I386_REL32
	default:
		return 0, false
	}
}

func isStrippableCOFFDebugSection(name string) bool {
	return strings.HasPrefix(name, ".debug_") || strings.HasPrefix(name, ".debug$")
}

// PatchCOFF mutates a COFF/PE relocatable object in memory: optionally strips
// .debug_* sections when stripDWARF is true, and appends .rdata payload
// sections and .llgo_pcln$m index sections (associative COMDAT for COMDAT
// functions, shared for non-COMDAT functions) without shifting existing symbols.
func PatchCOFF(rawObj []byte, funcs []*FuncRecord, stripDWARF bool) ([]byte, error) {
	if len(rawObj) < 20 {
		return nil, fmt.Errorf("objpcln: truncated COFF header")
	}
	le := binary.LittleEndian
	var fhdr pe.FileHeader
	if err := binary.Read(bytes.NewReader(rawObj[:20]), le, &fhdr); err != nil {
		return nil, err
	}
	rel32Type, ok := coffPCRel32Reloc(fhdr.Machine)
	if !ok {
		return nil, fmt.Errorf("objpcln: unsupported COFF machine %#x", fhdr.Machine)
	}
	secHdrStart := 20 + int(fhdr.SizeOfOptionalHeader)
	secHdrEnd := secHdrStart + int(fhdr.NumberOfSections)*40
	if secHdrEnd > len(rawObj) {
		return nil, fmt.Errorf("objpcln: COFF section headers exceed file")
	}

	symOff := int(fhdr.PointerToSymbolTable)
	symCount := int(fhdr.NumberOfSymbols)
	strStart := symOff + symCount*18
	var strBytes []byte
	if symOff > 0 && strStart+4 <= len(rawObj) {
		strLen := int(le.Uint32(rawObj[strStart : strStart+4]))
		if strLen >= 4 && strStart+strLen <= len(rawObj) {
			strBytes = slices.Clone(rawObj[strStart : strStart+strLen])
		}
	}
	if len(strBytes) < 4 {
		strBytes = []byte{4, 0, 0, 0}
	}
	resolveSecName := func(rawName [8]byte) string {
		if rawName[0] == '/' {
			off := 0
			for i := 1; i < 8 && rawName[i] >= '0' && rawName[i] <= '9'; i++ {
				off = off*10 + int(rawName[i]-'0')
			}
			if off > 0 && off < len(strBytes) {
				end := off
				for end < len(strBytes) && strBytes[end] != 0 {
					end++
				}
				return string(strBytes[off:end])
			}
		}
		end := 0
		for end < 8 && rawName[end] != 0 {
			end++
		}
		return string(rawName[:end])
	}
	encodeSecName := func(name string) [8]byte {
		var b [8]byte
		if len(name) <= 8 {
			copy(b[:], name)
			return b
		}
		off := len(strBytes)
		strBytes = append(strBytes, name...)
		strBytes = append(strBytes, 0)
		copy(b[:], fmt.Sprintf("/%d", off))
		return b
	}

	type coffSecEntry struct {
		hdr       pe.SectionHeader32
		data      []byte
		relocs    []byte
		ovflCount uint32
	}

	secMap := make([]int16, int(fhdr.NumberOfSections)+1)
	var keptSecs []coffSecEntry
	for i := 0; i < int(fhdr.NumberOfSections); i++ {
		var sh pe.SectionHeader32
		off := secHdrStart + i*40
		if err := binary.Read(bytes.NewReader(rawObj[off:off+40]), le, &sh); err != nil {
			return nil, err
		}
		name := resolveSecName(sh.Name)
		if stripDWARF && isStrippableCOFFDebugSection(name) {
			continue
		}
		var data []byte
		if sh.PointerToRawData > 0 && sh.SizeOfRawData > 0 {
			dStart := int(sh.PointerToRawData)
			dEnd := dStart + int(sh.SizeOfRawData)
			if dEnd > len(rawObj) {
				return nil, fmt.Errorf("objpcln: COFF section %s data exceeds file", name)
			}
			data = rawObj[dStart:dEnd]
		}
		var relBytes []byte
		var ovfl uint32
		nRel := int(sh.NumberOfRelocations)
		if sh.Characteristics&coffScnLnkNRelocOvfl != 0 && sh.PointerToRelocations > 0 {
			rStart := int(sh.PointerToRelocations)
			if rStart+10 > len(rawObj) {
				return nil, fmt.Errorf("objpcln: COFF overflow reloc header exceeds file")
			}
			ovfl = le.Uint32(rawObj[rStart : rStart+4])
			nRel = int(ovfl)
		}
		if nRel > 0 && sh.PointerToRelocations > 0 {
			rStart := int(sh.PointerToRelocations)
			rEnd := rStart + nRel*10
			if rEnd > len(rawObj) {
				return nil, fmt.Errorf("objpcln: COFF section %s relocs exceed file", name)
			}
			relBytes = rawObj[rStart:rEnd]
		}
		secMap[i+1] = int16(len(keptSecs) + 1)
		keptSecs = append(keptSecs, coffSecEntry{hdr: sh, data: data, relocs: relBytes, ovflCount: ovfl})
	}

	var symBuf []byte
	if symOff > 0 && symCount > 0 {
		if symOff+symCount*18 > len(rawObj) {
			return nil, fmt.Errorf("objpcln: COFF symbol table exceeds file")
		}
		symBuf = slices.Clone(rawObj[symOff : symOff+symCount*18])
		for i := 0; i < symCount; {
			off := i * 18
			nAux := int(symBuf[off+17])
			secNum := int16(le.Uint16(symBuf[off+12 : off+14]))
			if secNum > 0 && int(secNum) < len(secMap) {
				mapped := secMap[secNum]
				if mapped > 0 {
					le.PutUint16(symBuf[off+12:off+14], uint16(mapped))
				} else {
					le.PutUint16(symBuf[off+12:off+14], coffImageSymDebug)
					symBuf[off+16] = coffSymClassStatic
				}
			}
			i += 1 + nAux
		}
	}

	curSymCount := symCount
	appendSecSym := func(secName [8]byte, secNum int16, secLen uint32, nRel uint16, assocTarget int16) uint32 {
		symIdx := uint32(curSymCount)
		var sym [18]byte
		copy(sym[0:8], secName[:])
		le.PutUint16(sym[12:14], uint16(secNum))
		sym[16] = coffSymClassStatic
		sym[17] = 1
		symBuf = append(symBuf, sym[:]...)

		var aux [18]byte
		le.PutUint32(aux[0:4], secLen)
		le.PutUint16(aux[4:6], nRel)
		if assocTarget > 0 {
			le.PutUint16(aux[12:14], uint16(assocTarget))
			aux[14] = coffComdatAssociative
		}
		symBuf = append(symBuf, aux[:]...)
		curSymCount += 2
		return symIdx
	}

	var plainFuncs, comdatFuncs []*FuncRecord
	for _, f := range funcs {
		if f.IsCOMDAT {
			comdatFuncs = append(comdatFuncs, f)
		} else {
			plainFuncs = append(plainFuncs, f)
		}
	}

	emitCOFFGroup := func(group []*FuncRecord, assocTarget int16) {
		if len(group) == 0 {
			return
		}
		comdatFlag := uint32(0)
		if assocTarget > 0 {
			comdatFlag = coffScnLnkComdat
		}
		batch := EncodeCompactBatch(group)
		graph := buildCompactStringGraph(batch, true)
		var payBuf bytes.Buffer
		rawOffs := make([]int64, len(graph.RawStrings))
		for i, s := range graph.RawStrings {
			rawOffs[i] = int64(payBuf.Len())
			payBuf.WriteString(s)
			payBuf.WriteByte(0)
		}
		atomOffs := make([]int64, len(graph.Atoms))
		for ai, a := range graph.Atoms {
			atomOff := int64(payBuf.Len())
			atomOffs[ai] = atomOff
			if a.Tag == 0 {
				payBuf.WriteString(a.Text)
				payBuf.WriteByte(0)
				continue
			}
			payBuf.WriteByte(a.Tag)
			var parOff int64
			if a.ParentIsAtom {
				parOff = atomOffs[a.ParentIdx]
			} else {
				parOff = rawOffs[a.ParentIdx]
			}
			rel := int32(parOff - (atomOff + 1))
			_ = binary.Write(&payBuf, le, uint32(rel))
			payBuf.WriteString(a.Text)
			payBuf.WriteByte(0)
		}
		payOffs := make([]uint64, len(group))
		for i := range group {
			cp := batch.Payloads[i]
			payOff := int64(payBuf.Len())
			payOffs[i] = uint64(payOff)
			pBytes := slices.Clone(cp.Bytes)
			tgts := graph.Targets[i]
			for ri, r := range cp.Relocs {
				var tgtOff int64
				if tgts[ri].IsAtom {
					tgtOff = atomOffs[tgts[ri].Idx]
				} else {
					tgtOff = rawOffs[tgts[ri].Idx]
				}
				slotOff := payOff + int64(r.Offset)
				le.PutUint32(pBytes[r.Offset:r.Offset+4], uint32(int32(tgtOff-slotOff)))
			}
			payBuf.Write(pBytes)
		}
		rdataName := encodeSecName(".rdata")
		rdataSecNum := int16(len(keptSecs) + 1)
		keptSecs = append(keptSecs, coffSecEntry{
			hdr: pe.SectionHeader32{
				Name:            rdataName,
				SizeOfRawData:   uint32(payBuf.Len()),
				Characteristics: coffScnCntInitData | coffScnMemRead | coffScnAlign1Bytes | comdatFlag,
			},
			data: payBuf.Bytes(),
		})
		rdataSymIdx := appendSecSym(rdataName, rdataSecNum, uint32(payBuf.Len()), 0, assocTarget)

		// COFF REL32 computes (Target + addend) - (P + 4); storing +4 yields
		// Target - P so every platform uses the exact same slotAddr + rel32 rule
		// with zero PE .reloc base relocations.
		tabData := make([]byte, len(group)*EmbeddedEntrySize)
		var relBuf bytes.Buffer
		for i, f := range group {
			entOff := i * EmbeddedEntrySize
			le.PutUint32(tabData[entOff+0:entOff+4], 4)
			le.PutUint32(tabData[entOff+4:entOff+8], uint32(payOffs[i]+4))
			le.PutUint32(tabData[entOff+8:entOff+12], PackEmbeddedSizeFlags(f.FnSize, batch.Payloads[i].Flags))

			_ = binary.Write(&relBuf, le, pe.Reloc{
				VirtualAddress:   uint32(entOff),
				SymbolTableIndex: f.SymIdx,
				Type:             rel32Type,
			})
			_ = binary.Write(&relBuf, le, pe.Reloc{
				VirtualAddress:   uint32(entOff + 4),
				SymbolTableIndex: rdataSymIdx,
				Type:             rel32Type,
			})
		}
		pclnName := encodeSecName(".llgo_pcln$m")
		pclnSecNum := int16(len(keptSecs) + 1)
		nRel := uint16(len(group) * 2)
		keptSecs = append(keptSecs, coffSecEntry{
			hdr: pe.SectionHeader32{
				Name:                pclnName,
				SizeOfRawData:       uint32(len(tabData)),
				NumberOfRelocations: nRel,
				Characteristics:     coffScnCntInitData | coffScnMemRead | coffScnAlign4Bytes | comdatFlag,
			},
			data:   tabData,
			relocs: relBuf.Bytes(),
		})
		if assocTarget > 0 {
			appendSecSym(pclnName, pclnSecNum, uint32(len(tabData)), nRel, assocTarget)
		}
	}

	emitCOFFGroup(plainFuncs, 0)
	for _, f := range comdatFuncs {
		targetSec := int16(0)
		if f.FuncSecIdx > 0 && f.FuncSecIdx < len(secMap) {
			targetSec = secMap[f.FuncSecIdx]
		}
		emitCOFFGroup([]*FuncRecord{f}, targetSec)
	}

	hdrBase := 20 + int(fhdr.SizeOfOptionalHeader) + len(keptSecs)*40
	var body bytes.Buffer
	for i := range keptSecs {
		se := &keptSecs[i]
		if len(se.data) > 0 {
			if rem := (hdrBase + body.Len()) % 4; rem != 0 {
				body.Write(make([]byte, 4-rem))
			}
			se.hdr.PointerToRawData = uint32(hdrBase + body.Len())
			se.hdr.SizeOfRawData = uint32(len(se.data))
			body.Write(se.data)
		} else {
			se.hdr.PointerToRawData = 0
		}
		if len(se.relocs) > 0 {
			se.hdr.PointerToRelocations = uint32(hdrBase + body.Len())
			if se.ovflCount == 0 {
				se.hdr.NumberOfRelocations = uint16(len(se.relocs) / 10)
			}
			body.Write(se.relocs)
		} else {
			se.hdr.PointerToRelocations = 0
			se.hdr.NumberOfRelocations = 0
		}
	}
	fhdr.NumberOfSections = uint16(len(keptSecs))
	fhdr.NumberOfSymbols = uint32(curSymCount)
	if curSymCount > 0 {
		fhdr.PointerToSymbolTable = uint32(hdrBase + body.Len())
		body.Write(symBuf)
		le.PutUint32(strBytes[0:4], uint32(len(strBytes)))
		body.Write(strBytes)
	} else {
		fhdr.PointerToSymbolTable = 0
	}

	var out bytes.Buffer
	out.Grow(hdrBase + body.Len())
	_ = binary.Write(&out, le, fhdr)
	if fhdr.SizeOfOptionalHeader > 0 {
		out.Write(rawObj[20 : 20+int(fhdr.SizeOfOptionalHeader)])
	}
	for i := range keptSecs {
		_ = binary.Write(&out, le, keptSecs[i].hdr)
	}
	out.Write(body.Bytes())
	return out.Bytes(), nil
}
