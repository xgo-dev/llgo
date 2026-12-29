package objpcln

import (
	"bytes"
	"debug/macho"
	"encoding/binary"
	"fmt"
	"slices"
)

const (
	machoAttrLiveSupport        = 0x08000000
	machoFlagSubsectionsViaSyms = 0x2000
	machoSecTypeCStringLiterals = 0x2
	machoNlistExt               = 0x01
	machoNlistSect              = 0x0e
	machoNlistPext              = 0x10
	machoDescWeakDef            = 0x0080
	machoARM64RelocUnsigned     = 0
	machoARM64RelocSubtractor   = 1
	machoARM64RelocAddend       = 10
	machoX8664RelocUnsigned     = 0
	machoX8664RelocSubtractor   = 5
	machoCmdDataInCode          = 0x29
	machoCmdLinkerOptHint       = 0x2e
	machoCmdBuildVersion        = 0x32
	machoCmdVersionMinMacOSX    = 0x24
	machoCmdVersionMinIPhoneOS  = 0x25
	machoCmdVersionMinTVOS      = 0x2f
	machoCmdVersionMinWatchOS   = 0x30
	machoCmdLinkerOption        = 0x2d
	machoCmdNote                = 0x31
	machoCmdSourceVersion       = 0x2a
	machoCmdUUID                = 0x1b
	machoSecTypeZerofill        = 0x1
	machoSecTypeGBZerofill      = 0xc
	machoSecTypeThreadLocalZero = 0x12
)

func machoSubtractorRelocTypes(cpu macho.Cpu) (subType, unsType uint32, ok bool) {
	switch cpu {
	case macho.CpuArm64:
		return machoARM64RelocSubtractor, machoARM64RelocUnsigned, true
	case macho.CpuAmd64:
		return machoX8664RelocSubtractor, machoX8664RelocUnsigned, true
	default:
		return 0, 0, false
	}
}

func isMachOZerofill(flags uint32) bool {
	t := flags & 0xff
	return t == machoSecTypeZerofill || t == machoSecTypeGBZerofill || t == machoSecTypeThreadLocalZero
}

func alignUpU64(v, align uint64) uint64 {
	if align <= 1 {
		return v
	}
	return (v + align - 1) &^ (align - 1)
}

func padBuf(buf *bytes.Buffer, align int) {
	if align <= 1 {
		return
	}
	rem := buf.Len() % align
	if rem != 0 {
		buf.Write(make([]byte, align-rem))
	}
}

// PatchMachO64 mutates a 64-bit little-endian Mach-O relocatable object in
// memory: optionally drops __DWARF sections when stripDWARF is true, and
// appends dead-strippable read-only __TEXT,__llgo_pcln_data and
// __TEXT,__llgo_pcln (S_ATTR_LIVE_SUPPORT) sections with local atom symbols
// and 32-bit PC-relative relocations (zero dyld chained fixups).
func PatchMachO64(rawObj []byte, funcs []*FuncRecord, stripDWARF bool) ([]byte, error) {
	if len(rawObj) < 32 {
		return nil, fmt.Errorf("objpcln: truncated Mach-O header (%d bytes)", len(rawObj))
	}
	le := binary.LittleEndian
	magic := le.Uint32(rawObj[0:4])
	if magic != macho.Magic64 {
		return nil, fmt.Errorf("objpcln: unsupported Mach-O magic %#x", magic)
	}
	var hdr macho.FileHeader
	hdr.Magic = magic
	hdr.Cpu = macho.Cpu(le.Uint32(rawObj[4:8]))
	hdr.SubCpu = le.Uint32(rawObj[8:12])
	hdr.Type = macho.Type(le.Uint32(rawObj[12:16]))
	hdr.Ncmd = le.Uint32(rawObj[16:20])
	hdr.Cmdsz = le.Uint32(rawObj[20:24])
	hdr.Flags = le.Uint32(rawObj[24:28])
	if hdr.Type != macho.TypeObj {
		return nil, fmt.Errorf("objpcln: Mach-O file type %d is not MH_OBJECT", hdr.Type)
	}
	cmdEnd := 32 + int(hdr.Cmdsz)
	if cmdEnd > len(rawObj) {
		return nil, fmt.Errorf("objpcln: Mach-O load commands exceed file size")
	}

	type rawLoadCmd struct {
		cmd     uint32
		raw     []byte
		dataOff uint32
		dataSz  uint32
	}
	type origSec struct {
		hdr  macho.Section64
		seg  string
		name string
	}

	var (
		hasSeg   bool
		segHdr   macho.Segment64
		origSecs []origSec
		hasSym   bool
		symCmd   macho.SymtabCmd
		hasDysym bool
		dysymCmd macho.DysymtabCmd
		otherCmd []rawLoadCmd
	)

	off := 32
	for i := uint32(0); i < hdr.Ncmd; i++ {
		if off+8 > cmdEnd {
			return nil, fmt.Errorf("objpcln: truncated Mach-O load command %d", i)
		}
		cmd := le.Uint32(rawObj[off : off+4])
		cmdSz := le.Uint32(rawObj[off+4 : off+8])
		if cmdSz < 8 || off+int(cmdSz) > cmdEnd {
			return nil, fmt.Errorf("objpcln: invalid Mach-O load command size %d", cmdSz)
		}
		chunk := rawObj[off : off+int(cmdSz)]
		off += int(cmdSz)

		switch cmd {
		case uint32(macho.LoadCmdSegment64):
			if len(chunk) < 72 {
				return nil, fmt.Errorf("objpcln: truncated LC_SEGMENT_64")
			}
			if err := binary.Read(bytes.NewReader(chunk[:72]), le, &segHdr); err != nil {
				return nil, err
			}
			hasSeg = true
			nsects := int(segHdr.Nsect)
			if 72+nsects*80 > len(chunk) {
				return nil, fmt.Errorf("objpcln: truncated LC_SEGMENT_64 sections")
			}
			origSecs = make([]origSec, nsects)
			for si := range nsects {
				var sh macho.Section64
				if err := binary.Read(bytes.NewReader(chunk[72+si*80:72+(si+1)*80]), le, &sh); err != nil {
					return nil, err
				}
				origSecs[si] = origSec{hdr: sh, seg: cstr16(sh.Seg), name: cstr16(sh.Name)}
			}
		case uint32(macho.LoadCmdSymtab):
			if err := binary.Read(bytes.NewReader(chunk), le, &symCmd); err != nil {
				return nil, err
			}
			hasSym = true
		case uint32(macho.LoadCmdDysymtab):
			if err := binary.Read(bytes.NewReader(chunk), le, &dysymCmd); err != nil {
				return nil, err
			}
			hasDysym = true
		case machoCmdDataInCode, machoCmdLinkerOptHint:
			if len(chunk) < 16 {
				return nil, fmt.Errorf("objpcln: truncated linkedit data cmd %#x", cmd)
			}
			otherCmd = append(otherCmd, rawLoadCmd{
				cmd: cmd, raw: slices.Clone(chunk),
				dataOff: le.Uint32(chunk[8:12]), dataSz: le.Uint32(chunk[12:16]),
			})
		case machoCmdBuildVersion, machoCmdVersionMinMacOSX, machoCmdVersionMinIPhoneOS,
			machoCmdVersionMinTVOS, machoCmdVersionMinWatchOS, machoCmdLinkerOption,
			machoCmdNote, machoCmdSourceVersion, machoCmdUUID:
			otherCmd = append(otherCmd, rawLoadCmd{cmd: cmd, raw: slices.Clone(chunk)})
		default:
			return nil, fmt.Errorf("objpcln: unsupported Mach-O load command %#x", cmd)
		}
	}
	if !hasSeg || !hasSym {
		return nil, fmt.Errorf("objpcln: Mach-O missing LC_SEGMENT_64 or LC_SYMTAB")
	}

	secMap := make([]uint8, len(origSecs)+1)
	var keptSecs []macho.Section64
	var keptData [][]byte
	var keptRelocs [][]byte
	nextVM := segHdr.Addr

	for i, osSec := range origSecs {
		if end := osSec.hdr.Addr + osSec.hdr.Size; end > nextVM {
			nextVM = end
		}
		if stripDWARF && osSec.seg == "__DWARF" {
			continue
		}
		secMap[i+1] = uint8(len(keptSecs) + 1)
		keptSecs = append(keptSecs, osSec.hdr)
		if isMachOZerofill(osSec.hdr.Flags) {
			keptData = append(keptData, nil)
		} else {
			start := int(osSec.hdr.Offset)
			sz := int(osSec.hdr.Size)
			if start+sz > len(rawObj) {
				return nil, fmt.Errorf("objpcln: Mach-O section %s,%s exceeds file", osSec.seg, osSec.name)
			}
			keptData = append(keptData, rawObj[start:start+sz])
		}
		if osSec.hdr.Nreloc > 0 {
			rStart := int(osSec.hdr.Reloff)
			rLen := int(osSec.hdr.Nreloc) * 8
			if rStart+rLen > len(rawObj) {
				return nil, fmt.Errorf("objpcln: Mach-O relocs for %s,%s exceed file", osSec.seg, osSec.name)
			}
			keptRelocs = append(keptRelocs, slices.Clone(rawObj[rStart:rStart+rLen]))
		} else {
			keptRelocs = append(keptRelocs, nil)
		}
	}

	symStart := int(symCmd.Symoff)
	symBytesLen := int(symCmd.Nsyms) * 16
	strStart := int(symCmd.Stroff)
	strLen := int(symCmd.Strsize)
	if symStart+symBytesLen > len(rawObj) || strStart+strLen > len(rawObj) {
		return nil, fmt.Errorf("objpcln: Mach-O symtab/strtab exceeds file")
	}
	origSyms := make([]macho.Nlist64, symCmd.Nsyms)
	if err := binary.Read(bytes.NewReader(rawObj[symStart:symStart+symBytesLen]), le, origSyms); err != nil {
		return nil, err
	}
	strtab := slices.Clone(rawObj[strStart : strStart+strLen])
	if len(strtab) == 0 {
		strtab = []byte{0}
	}

	localInsertAt := symCmd.Nsyms
	extInsertAt := symCmd.Nsyms
	if hasDysym {
		localInsertAt = min(dysymCmd.Ilocalsym+dysymCmd.Nlocalsym, symCmd.Nsyms)
		extInsertAt = min(dysymCmd.Iextdefsym+dysymCmd.Nextdefsym, symCmd.Nsyms)
		if extInsertAt < localInsertAt {
			extInsertAt = localInsertAt
		}
	}

	sortedFuncs := slices.Clone(funcs)
	slices.SortFunc(sortedFuncs, func(a, b *FuncRecord) int {
		if a.Addr != b.Addr {
			if a.Addr < b.Addr {
				return -1
			}
			return 1
		}
		if a.SymIdx < b.SymIdx {
			return -1
		}
		if a.SymIdx > b.SymIdx {
			return 1
		}
		return 0
	})

	var (
		batch      CompactBatch
		graph      *compactStringGraph
		isWeakFunc []bool
		nNewLocal  uint32
		nNewExt    uint32
		subRelType uint32
		unsRelType uint32
	)
	if len(sortedFuncs) > 0 {
		var ok bool
		subRelType, unsRelType, ok = machoSubtractorRelocTypes(hdr.Cpu)
		if !ok {
			return nil, fmt.Errorf("objpcln: unsupported Mach-O CPU %v for compact PCLN", hdr.Cpu)
		}
		batch = EncodeCompactBatch(sortedFuncs)
		graph = buildCompactStringGraph(batch, true)
		isWeakFunc = make([]bool, len(sortedFuncs))
		seenWeak := make(map[string]bool)
		var numWeak, numNonWeak uint32
		for i, f := range sortedFuncs {
			if int(f.SymIdx) < len(origSyms) {
				s := origSyms[f.SymIdx]
				if s.Type&machoNlistExt != 0 && s.Desc&machoDescWeakDef != 0 && f.AsmSym != "" && !seenWeak[f.AsmSym] {
					isWeakFunc[i] = true
					seenWeak[f.AsmSym] = true
					numWeak++
					continue
				}
			}
			numNonWeak++
		}
		nNewLocal = uint32(len(graph.RawStrings)) + 2*numNonWeak
		nNewExt = uint32(len(graph.Atoms)) + 2*numWeak
	}
	newSymCount := nNewLocal + nNewExt

	remapSym := func(idx uint32) uint32 {
		if idx >= extInsertAt {
			return idx + newSymCount
		}
		if idx >= localInsertAt {
			return idx + nNewLocal
		}
		return idx
	}

	for i := range origSyms {
		s := &origSyms[i]
		if s.Type&0xe0 == 0 && s.Type&0x0e == 0x0e && s.Sect != 0 && int(s.Sect) < len(secMap) {
			s.Sect = secMap[s.Sect]
		}
	}

	for _, rbuf := range keptRelocs {
		for ro := 0; ro+8 <= len(rbuf); ro += 8 {
			rAddr := le.Uint32(rbuf[ro : ro+4])
			if rAddr&0x80000000 != 0 {
				continue
			}
			rInfo := le.Uint32(rbuf[ro+4 : ro+8])
			rSym := rInfo & 0x00ffffff
			rExtern := (rInfo >> 27) & 1
			rType := (rInfo >> 28) & 0x0f
			if rExtern == 1 {
				rSym = remapSym(rSym)
			} else {
				if hdr.Cpu == macho.CpuArm64 && rType == machoARM64RelocAddend {
					continue
				}
				if rSym > 0 && int(rSym) < len(secMap) {
					rSym = uint32(secMap[rSym])
				}
			}
			le.PutUint32(rbuf[ro+4:ro+8], (rInfo&0xff000000)|(rSym&0x00ffffff))
		}
	}

	var newLocalSyms []macho.Nlist64
	var newExtSyms []macho.Nlist64
	if len(sortedFuncs) > 0 {
		newLocalSyms = make([]macho.Nlist64, 0, nNewLocal)
		newExtSyms = make([]macho.Nlist64, 0, nNewExt)
		addStr := func(s string) uint32 {
			idx := uint32(len(strtab))
			strtab = append(strtab, s...)
			strtab = append(strtab, 0)
			return idx
		}
		addLocalSym := func(name string, sect uint8, val uint64) uint32 {
			idx := localInsertAt + uint32(len(newLocalSyms))
			newLocalSyms = append(newLocalSyms, macho.Nlist64{
				Name:  addStr(name),
				Type:  machoNlistSect,
				Sect:  sect,
				Value: val,
			})
			return idx
		}
		addWeakExtSym := func(name string, sect uint8, val uint64) uint32 {
			idx := extInsertAt + nNewLocal + uint32(len(newExtSyms))
			newExtSyms = append(newExtSyms, macho.Nlist64{
				Name:  addStr(name),
				Type:  machoNlistSect | machoNlistExt | machoNlistPext,
				Sect:  sect,
				Desc:  machoDescWeakDef,
				Value: val,
			})
			return idx
		}

		// 1. Optional __TEXT,__llgo_pcln_str (S_CSTRING_LITERALS) for globally
		//    linker-merged & dead-strippable raw C-strings (prefixes, roots, short paths).
		rawSyms := make([]uint32, len(graph.RawStrings))
		if len(graph.RawStrings) > 0 {
			var strSecBuf bytes.Buffer
			strSecAddr := nextVM
			strSecIdx := uint8(len(keptSecs) + 1)
			for i, s := range graph.RawStrings {
				off := uint64(strSecBuf.Len())
				strSecBuf.WriteString(s)
				strSecBuf.WriteByte(0)
				rawSyms[i] = addLocalSym(fmt.Sprintf("l_llgo_pclns_%d", i), strSecIdx, strSecAddr+off)
			}
			var strHdr macho.Section64
			copy(strHdr.Name[:], "__llgo_pcln_str")
			copy(strHdr.Seg[:], "__TEXT")
			strHdr.Addr = strSecAddr
			strHdr.Size = uint64(strSecBuf.Len())
			strHdr.Flags = machoSecTypeCStringLiterals
			keptSecs = append(keptSecs, strHdr)
			keptData = append(keptData, strSecBuf.Bytes())
			keptRelocs = append(keptRelocs, nil)
			nextVM = strSecAddr + strHdr.Size
		}

		// 2. __TEXT,__llgo_pcln_data (S_REGULAR, 1-byte aligned): weak coalesced
		//    compound string atoms followed by per-function compact payloads.
		pclnDataAddr := nextVM
		pclnDataSecIdx := uint8(len(keptSecs) + 1)
		var payBuf bytes.Buffer
		var dataRelocs bytes.Buffer
		emitSubReloc := func(rAddr uint64, srcSym, tgtSym uint32) {
			_ = binary.Write(&dataRelocs, le, uint32(rAddr))
			_ = binary.Write(&dataRelocs, le, (srcSym&0x00ffffff)|(2<<25)|(1<<27)|(subRelType<<28))
			_ = binary.Write(&dataRelocs, le, uint32(rAddr))
			_ = binary.Write(&dataRelocs, le, (tgtSym&0x00ffffff)|(2<<25)|(1<<27)|(unsRelType<<28))
		}

		atomSyms := make([]uint32, len(graph.Atoms))
		for ai, a := range graph.Atoms {
			atomOff := uint64(payBuf.Len())
			atomSym := addWeakExtSym(pclnHashTag("_$ls$", a.SymKey), pclnDataSecIdx, pclnDataAddr+atomOff)
			atomSyms[ai] = atomSym
			if a.Tag == 0 {
				payBuf.WriteString(a.Text)
				payBuf.WriteByte(0)
				continue
			}
			payBuf.WriteByte(a.Tag)
			neg1 := int32(-1)
			_ = binary.Write(&payBuf, le, uint32(neg1))
			payBuf.WriteString(a.Text)
			payBuf.WriteByte(0)
			var parSym uint32
			if a.ParentIsAtom {
				parSym = atomSyms[a.ParentIdx]
			} else {
				parSym = rawSyms[a.ParentIdx]
			}
			emitSubReloc(atomOff+1, atomSym, parSym)
		}

		paySyms := make([]uint32, len(sortedFuncs))
		for i, f := range sortedFuncs {
			cp := batch.Payloads[i]
			payOff := uint64(payBuf.Len())
			var pSym uint32
			if isWeakFunc[i] {
				pSym = addWeakExtSym(pclnHashTag("_$lp$", f.AsmSym), pclnDataSecIdx, pclnDataAddr+payOff)
			} else {
				pSym = addLocalSym(fmt.Sprintf("l_llgo_pclnp_%d", i), pclnDataSecIdx, pclnDataAddr+payOff)
			}
			paySyms[i] = pSym
			pBytes := slices.Clone(cp.Bytes)
			tgts := graph.Targets[i]
			for ri, rel := range cp.Relocs {
				negOff := int32(-int64(rel.Offset))
				le.PutUint32(pBytes[rel.Offset:rel.Offset+4], uint32(negOff))
				var tgtSym uint32
				if tgts[ri].IsAtom {
					tgtSym = atomSyms[tgts[ri].Idx]
				} else {
					tgtSym = rawSyms[tgts[ri].Idx]
				}
				emitSubReloc(payOff+uint64(rel.Offset), pSym, tgtSym)
			}
			payBuf.Write(pBytes)
		}

		var dataHdr macho.Section64
		copy(dataHdr.Name[:], "__llgo_pcln_data")
		copy(dataHdr.Seg[:], "__TEXT")
		dataHdr.Addr = pclnDataAddr
		dataHdr.Size = uint64(payBuf.Len())
		dataHdr.Nreloc = uint32(dataRelocs.Len() / 8)

		// 3. __TEXT,__llgo_pcln (S_ATTR_LIVE_SUPPORT, 4-byte aligned, read-only).
		pclnTabAddr := alignUpU64(pclnDataAddr+dataHdr.Size, EmbeddedEntryAlign)
		pclnTabSecIdx := uint8(len(keptSecs) + 2)
		tabBytes := make([]byte, len(sortedFuncs)*EmbeddedEntrySize)
		var tabRelocs bytes.Buffer
		tabRelocs.Grow(len(sortedFuncs) * 4 * 8)
		emitTabSubReloc := func(rAddr uint32, srcSym, tgtSym uint32) {
			_ = binary.Write(&tabRelocs, le, rAddr)
			_ = binary.Write(&tabRelocs, le, (srcSym&0x00ffffff)|(2<<25)|(1<<27)|(subRelType<<28))
			_ = binary.Write(&tabRelocs, le, rAddr)
			_ = binary.Write(&tabRelocs, le, (tgtSym&0x00ffffff)|(2<<25)|(1<<27)|(unsRelType<<28))
		}

		neg4 := int32(-4)
		for i, f := range sortedFuncs {
			entOff := i * EmbeddedEntrySize
			var entSym uint32
			if isWeakFunc[i] {
				entSym = addWeakExtSym(pclnHashTag("_$le$", f.AsmSym), pclnTabSecIdx, pclnTabAddr+uint64(entOff))
			} else {
				entSym = addLocalSym(fmt.Sprintf("l_llgo_pclne_%d", i), pclnTabSecIdx, pclnTabAddr+uint64(entOff))
			}
			// +0: fnRel = fnSym - entSym (addend = 0)
			// +4: payRel = paySym - (entSym + 4) (addend = -4)
			le.PutUint32(tabBytes[entOff+4:entOff+8], uint32(neg4))
			// +8: sizeAndFlags = (fnSize & 0x00ffffff) | ((flags & 0xff) << 24)
			le.PutUint32(tabBytes[entOff+8:entOff+12], PackEmbeddedSizeFlags(f.FnSize, batch.Payloads[i].Flags))

			fnSym := remapSym(f.SymIdx)
			emitTabSubReloc(uint32(entOff), entSym, fnSym)
			emitTabSubReloc(uint32(entOff+4), entSym, paySyms[i])
		}

		var tabHdr macho.Section64
		copy(tabHdr.Name[:], "__llgo_pcln")
		copy(tabHdr.Seg[:], "__TEXT")
		tabHdr.Addr = pclnTabAddr
		tabHdr.Size = uint64(len(tabBytes))
		tabHdr.Align = 2
		tabHdr.Nreloc = uint32(tabRelocs.Len() / 8)
		tabHdr.Flags = machoAttrLiveSupport

		keptSecs = append(keptSecs, dataHdr, tabHdr)
		keptData = append(keptData, payBuf.Bytes(), tabBytes)
		keptRelocs = append(keptRelocs, dataRelocs.Bytes(), tabRelocs.Bytes())
		nextVM = pclnTabAddr + tabHdr.Size
		hdr.Flags |= machoFlagSubsectionsViaSyms
	}

	var indirectSyms []byte
	if hasDysym {
		if dysymCmd.Nindirectsyms > 0 {
			iStart := int(dysymCmd.Indirectsymoff)
			iLen := int(dysymCmd.Nindirectsyms) * 4
			if iStart+iLen > len(rawObj) {
				return nil, fmt.Errorf("objpcln: Mach-O indirect symtab exceeds file")
			}
			indirectSyms = slices.Clone(rawObj[iStart : iStart+iLen])
			for io := 0; io+4 <= len(indirectSyms); io += 4 {
				idx := le.Uint32(indirectSyms[io : io+4])
				if idx < 0x40000000 {
					le.PutUint32(indirectSyms[io:io+4], remapSym(idx))
				}
			}
		}
		dysymCmd.Nlocalsym += nNewLocal
		dysymCmd.Iextdefsym += nNewLocal
		dysymCmd.Nextdefsym += nNewExt
		dysymCmd.Iundefsym += newSymCount
	}

	segCmdSz := uint32(72 + len(keptSecs)*80)
	totalCmdSz := segCmdSz + 24
	ncmds := uint32(2)
	if hasDysym {
		totalCmdSz += 80
		ncmds++
	}
	for _, oc := range otherCmd {
		totalCmdSz += uint32(len(oc.raw))
		ncmds++
	}
	hdr.Ncmd = ncmds
	hdr.Cmdsz = totalCmdSz

	var body bytes.Buffer
	baseOff := 32 + int(totalCmdSz)

	segDataStart := uint64(baseOff)
	for i := range keptSecs {
		if isMachOZerofill(keptSecs[i].Flags) {
			keptSecs[i].Offset = 0
			continue
		}
		// Align section payloads relative to segDataStart (matching LLVM's
		// MachObjectWriter, where section_64.align governs segment-relative
		// layout rather than absolute file offset) so load-command padding
		// never inflates LC_SEGMENT_64.filesize past vmsize.
		align := 1 << min(keptSecs[i].Align, 12)
		if rem := body.Len() % align; rem != 0 {
			body.Write(make([]byte, align-rem))
		}
		keptSecs[i].Offset = uint32(baseOff + body.Len())
		body.Write(keptData[i])
	}
	segDataEnd := uint64(baseOff + body.Len())

	for i := range keptSecs {
		if len(keptRelocs[i]) == 0 {
			keptSecs[i].Reloff = 0
			keptSecs[i].Nreloc = 0
			continue
		}
		if rem := (baseOff + body.Len()) % 4; rem != 0 {
			body.Write(make([]byte, 4-rem))
		}
		keptSecs[i].Reloff = uint32(baseOff + body.Len())
		keptSecs[i].Nreloc = uint32(len(keptRelocs[i]) / 8)
		body.Write(keptRelocs[i])
	}

	for i := range otherCmd {
		oc := &otherCmd[i]
		if oc.dataSz == 0 {
			if oc.cmd == machoCmdDataInCode || oc.cmd == machoCmdLinkerOptHint {
				le.PutUint32(oc.raw[8:12], 0)
			}
			continue
		}
		if int(oc.dataOff+oc.dataSz) > len(rawObj) {
			return nil, fmt.Errorf("objpcln: Mach-O linkedit cmd %#x exceeds file", oc.cmd)
		}
		if rem := (baseOff + body.Len()) % 8; rem != 0 {
			body.Write(make([]byte, 8-rem))
		}
		le.PutUint32(oc.raw[8:12], uint32(baseOff+body.Len()))
		body.Write(rawObj[oc.dataOff : oc.dataOff+oc.dataSz])
	}

	if rem := (baseOff + body.Len()) % 8; rem != 0 {
		body.Write(make([]byte, 8-rem))
	}
	symCmd.Symoff = uint32(baseOff + body.Len())
	symCmd.Nsyms = uint32(len(origSyms)) + newSymCount
	_ = binary.Write(&body, le, origSyms[:localInsertAt])
	if len(newLocalSyms) > 0 {
		_ = binary.Write(&body, le, newLocalSyms)
	}
	_ = binary.Write(&body, le, origSyms[localInsertAt:extInsertAt])
	if len(newExtSyms) > 0 {
		_ = binary.Write(&body, le, newExtSyms)
	}
	_ = binary.Write(&body, le, origSyms[extInsertAt:])

	if hasDysym && len(indirectSyms) > 0 {
		if rem := (baseOff + body.Len()) % 4; rem != 0 {
			body.Write(make([]byte, 4-rem))
		}
		dysymCmd.Indirectsymoff = uint32(baseOff + body.Len())
		body.Write(indirectSyms)
	}

	for len(strtab)%4 != 0 {
		strtab = append(strtab, 0)
	}
	symCmd.Stroff = uint32(baseOff + body.Len())
	symCmd.Strsize = uint32(len(strtab))
	body.Write(strtab)

	segHdr.Len = segCmdSz
	segHdr.Nsect = uint32(len(keptSecs))
	segHdr.Offset = segDataStart
	segHdr.Filesz = segDataEnd - segDataStart
	segHdr.Memsz = max(nextVM-segHdr.Addr, segHdr.Filesz)

	var out bytes.Buffer
	out.Grow(baseOff + body.Len())
	_ = binary.Write(&out, le, hdr.Magic)
	_ = binary.Write(&out, le, uint32(hdr.Cpu))
	_ = binary.Write(&out, le, hdr.SubCpu)
	_ = binary.Write(&out, le, uint32(hdr.Type))
	_ = binary.Write(&out, le, hdr.Ncmd)
	_ = binary.Write(&out, le, hdr.Cmdsz)
	_ = binary.Write(&out, le, hdr.Flags)
	_ = binary.Write(&out, le, uint32(0))
	_ = binary.Write(&out, le, segHdr)
	for i := range keptSecs {
		_ = binary.Write(&out, le, keptSecs[i])
	}
	for _, oc := range otherCmd {
		out.Write(oc.raw)
	}
	_ = binary.Write(&out, le, symCmd)
	if hasDysym {
		_ = binary.Write(&out, le, dysymCmd)
	}
	out.Write(body.Bytes())
	return out.Bytes(), nil
}

func cstr16(b [16]byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b[:])
}
