package llvm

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
	machoARM64RelocAddend       = 10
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

// patchMachO64PCLN mutates a 64-bit little-endian Mach-O relocatable object in
// memory: optionally drops __DWARF sections when stripDWARF is true, and
// appends dead-strippable __TEXT,__llgo_pcln_data and __DATA,__llgo_pcln
// (S_ATTR_LIVE_SUPPORT) sections with local atom symbols for ld64 dead-stripping.
func patchMachO64PCLN(rawObj []byte, funcs []*pclnFuncRecord, stripDWARF bool) ([]byte, error) {
	if len(rawObj) < 32 {
		return nil, fmt.Errorf("pclntab: truncated Mach-O header (%d bytes)", len(rawObj))
	}
	le := binary.LittleEndian
	magic := le.Uint32(rawObj[0:4])
	if magic != macho.Magic64 {
		return nil, fmt.Errorf("pclntab: unsupported Mach-O magic %#x", magic)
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
		return nil, fmt.Errorf("pclntab: Mach-O file type %d is not MH_OBJECT", hdr.Type)
	}
	cmdEnd := 32 + int(hdr.Cmdsz)
	if cmdEnd > len(rawObj) {
		return nil, fmt.Errorf("pclntab: Mach-O load commands exceed file size")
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
			return nil, fmt.Errorf("pclntab: truncated Mach-O load command %d", i)
		}
		cmd := le.Uint32(rawObj[off : off+4])
		cmdSz := le.Uint32(rawObj[off+4 : off+8])
		if cmdSz < 8 || off+int(cmdSz) > cmdEnd {
			return nil, fmt.Errorf("pclntab: invalid Mach-O load command size %d", cmdSz)
		}
		chunk := rawObj[off : off+int(cmdSz)]
		off += int(cmdSz)

		switch cmd {
		case uint32(macho.LoadCmdSegment64):
			if len(chunk) < 72 {
				return nil, fmt.Errorf("pclntab: truncated LC_SEGMENT_64")
			}
			if err := binary.Read(bytes.NewReader(chunk[:72]), le, &segHdr); err != nil {
				return nil, err
			}
			hasSeg = true
			nsects := int(segHdr.Nsect)
			if 72+nsects*80 > len(chunk) {
				return nil, fmt.Errorf("pclntab: truncated LC_SEGMENT_64 sections")
			}
			origSecs = make([]origSec, nsects)
			for si := range nsects {
				var sh macho.Section64
				if err := binary.Read(bytes.NewReader(chunk[72+si*80:72+(si+1)*80]), le, &sh); err != nil {
					return nil, err
				}
				origSecs[si] = origSec{
					hdr:  sh,
					seg:  cstr16(sh.Seg),
					name: cstr16(sh.Name),
				}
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
				return nil, fmt.Errorf("pclntab: truncated linkedit data cmd %#x", cmd)
			}
			otherCmd = append(otherCmd, rawLoadCmd{
				cmd:     cmd,
				raw:     slices.Clone(chunk),
				dataOff: le.Uint32(chunk[8:12]),
				dataSz:  le.Uint32(chunk[12:16]),
			})
		case machoCmdBuildVersion, machoCmdVersionMinMacOSX, machoCmdVersionMinIPhoneOS,
			machoCmdVersionMinTVOS, machoCmdVersionMinWatchOS, machoCmdLinkerOption,
			machoCmdNote, machoCmdSourceVersion, machoCmdUUID:
			otherCmd = append(otherCmd, rawLoadCmd{cmd: cmd, raw: slices.Clone(chunk)})
		default:
			return nil, fmt.Errorf("pclntab: unsupported Mach-O load command %#x", cmd)
		}
	}
	if !hasSeg || !hasSym {
		return nil, fmt.Errorf("pclntab: Mach-O missing LC_SEGMENT_64 or LC_SYMTAB")
	}

	// Build 1-based section index map and compute end VM address across all original sections.
	secMap := make([]uint8, len(origSecs)+1)
	var keptSecs []macho.Section64
	var keptData [][]byte
	var keptRelocs [][]byte
	nextVM := segHdr.Addr

	for i, osSec := range origSecs {
		end := osSec.hdr.Addr + osSec.hdr.Size
		if end > nextVM {
			nextVM = end
		}
		if stripDWARF && osSec.seg == "__DWARF" {
			continue
		}
		newIdx := uint8(len(keptSecs) + 1)
		secMap[i+1] = newIdx
		keptSecs = append(keptSecs, osSec.hdr)
		if isMachOZerofill(osSec.hdr.Flags) {
			keptData = append(keptData, nil)
		} else {
			start := int(osSec.hdr.Offset)
			sz := int(osSec.hdr.Size)
			if start+sz > len(rawObj) {
				return nil, fmt.Errorf("pclntab: Mach-O section %s,%s exceeds file", osSec.seg, osSec.name)
			}
			keptData = append(keptData, rawObj[start:start+sz])
		}
		if osSec.hdr.Nreloc > 0 {
			rStart := int(osSec.hdr.Reloff)
			rLen := int(osSec.hdr.Nreloc) * 8
			if rStart+rLen > len(rawObj) {
				return nil, fmt.Errorf("pclntab: Mach-O relocs for %s,%s exceed file", osSec.seg, osSec.name)
			}
			keptRelocs = append(keptRelocs, slices.Clone(rawObj[rStart:rStart+rLen]))
		} else {
			keptRelocs = append(keptRelocs, nil)
		}
	}

	// Parse original symtab and strtab.
	symStart := int(symCmd.Symoff)
	symBytesLen := int(symCmd.Nsyms) * 16
	strStart := int(symCmd.Stroff)
	strLen := int(symCmd.Strsize)
	if symStart+symBytesLen > len(rawObj) || strStart+strLen > len(rawObj) {
		return nil, fmt.Errorf("pclntab: Mach-O symtab/strtab exceeds file")
	}
	origSyms := make([]macho.Nlist64, symCmd.Nsyms)
	if err := binary.Read(bytes.NewReader(rawObj[symStart:symStart+symBytesLen]), le, origSyms); err != nil {
		return nil, err
	}
	strtab := slices.Clone(rawObj[strStart : strStart+strLen])
	if len(strtab) == 0 {
		strtab = []byte{0}
	}

	// Determine insertion index for new local symbols (preserving LC_DYSYMTAB ordering).
	insertAt := symCmd.Nsyms
	if hasDysym {
		insertAt = dysymCmd.Ilocalsym + dysymCmd.Nlocalsym
		if insertAt > symCmd.Nsyms {
			insertAt = symCmd.Nsyms
		}
	}

	sortedFuncs := slices.Clone(funcs)
	slices.SortFunc(sortedFuncs, func(a, b *pclnFuncRecord) int {
		if a.addr != b.addr {
			if a.addr < b.addr {
				return -1
			}
			return 1
		}
		if a.symIdx < b.symIdx {
			return -1
		}
		if a.symIdx > b.symIdx {
			return 1
		}
		return 0
	})

	newSymCount := uint32(2 * len(sortedFuncs))
	remapSym := func(idx uint32) uint32 {
		if idx >= insertAt {
			return idx + newSymCount
		}
		return idx
	}

	// Remap kept symbol section numbers.
	for i := range origSyms {
		s := &origSyms[i]
		if s.Type&0xe0 == 0 && s.Type&0x0e == 0x0e && s.Sect != 0 && int(s.Sect) < len(secMap) {
			s.Sect = secMap[s.Sect]
		}
	}

	// Remap kept section relocations (external symbol indices + non-extern section indices).
	for _, rbuf := range keptRelocs {
		for ro := 0; ro+8 <= len(rbuf); ro += 8 {
			rAddr := le.Uint32(rbuf[ro : ro+4])
			if rAddr&0x80000000 != 0 {
				continue // scattered (32-bit only)
			}
			rInfo := le.Uint32(rbuf[ro+4 : ro+8])
			rSym := rInfo & 0x00ffffff
			rExtern := (rInfo >> 27) & 1
			rType := (rInfo >> 28) & 0x0f
			if rExtern == 1 {
				rSym = remapSym(rSym)
			} else {
				// ARM64_RELOC_ADDEND stores a 24-bit signed addend in r_symbolnum, NOT a section index!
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

	// Append __TEXT,__llgo_pcln_data and __DATA,__llgo_pcln sections + local symbols.
	var newLocalSyms []macho.Nlist64
	if len(sortedFuncs) > 0 {
		var payBuf bytes.Buffer
		payOffs := make([]uint64, len(sortedFuncs))
		for i, f := range sortedFuncs {
			payOffs[i] = uint64(payBuf.Len())
			payBuf.Write(encodePCLNPayload(f))
		}
		pclnDataAddr := alignUpU64(nextVM, 8)
		pclnDataSecIdx := uint8(len(keptSecs) + 1)
		var dataHdr macho.Section64
		copy(dataHdr.Name[:], "__llgo_pcln_data")
		copy(dataHdr.Seg[:], "__TEXT")
		dataHdr.Addr = pclnDataAddr
		dataHdr.Size = uint64(payBuf.Len())
		dataHdr.Align = 0
		dataHdr.Flags = 0

		pclnTabAddr := alignUpU64(pclnDataAddr+dataHdr.Size, 8)
		pclnTabSecIdx := uint8(len(keptSecs) + 2)
		tabBytes := make([]byte, len(sortedFuncs)*24)
		tabRelocs := make([]byte, len(sortedFuncs)*2*8)
		newLocalSyms = make([]macho.Nlist64, 2*len(sortedFuncs))

		addStr := func(s string) uint32 {
			idx := uint32(len(strtab))
			strtab = append(strtab, s...)
			strtab = append(strtab, 0)
			return idx
		}

		for i, f := range sortedFuncs {
			paySymIdx := insertAt + uint32(i)
			newLocalSyms[i] = macho.Nlist64{
				Name:  addStr(fmt.Sprintf("l_llgo_pclnp_%d", i)),
				Type:  0x0e, // N_SECT local
				Sect:  pclnDataSecIdx,
				Value: pclnDataAddr + payOffs[i],
			}
			newLocalSyms[len(sortedFuncs)+i] = macho.Nlist64{
				Name:  addStr(fmt.Sprintf("l_llgo_pclne_%d", i)),
				Type:  0x0e, // N_SECT local
				Sect:  pclnTabSecIdx,
				Value: pclnTabAddr + uint64(i*24),
			}
			entOff := i * 24
			le.PutUint32(tabBytes[entOff+16:entOff+20], f.fnSize)
			le.PutUint32(tabBytes[entOff+20:entOff+24], f.flags)

			// 64-bit UNSIGNED extern relocations (type=0 for both arm64 & x86_64).
			rBase := i * 16
			fnSym := remapSym(f.symIdx)
			le.PutUint32(tabRelocs[rBase+0:rBase+4], uint32(entOff))
			le.PutUint32(tabRelocs[rBase+4:rBase+8], (fnSym&0x00ffffff)|(3<<25)|(1<<27))
			le.PutUint32(tabRelocs[rBase+8:rBase+12], uint32(entOff+8))
			le.PutUint32(tabRelocs[rBase+12:rBase+16], (paySymIdx&0x00ffffff)|(3<<25)|(1<<27))
		}

		var tabHdr macho.Section64
		copy(tabHdr.Name[:], "__llgo_pcln")
		copy(tabHdr.Seg[:], "__DATA")
		tabHdr.Addr = pclnTabAddr
		tabHdr.Size = uint64(len(tabBytes))
		tabHdr.Align = 3
		tabHdr.Nreloc = uint32(len(sortedFuncs) * 2)
		tabHdr.Flags = machoAttrLiveSupport

		keptSecs = append(keptSecs, dataHdr, tabHdr)
		keptData = append(keptData, payBuf.Bytes(), tabBytes)
		keptRelocs = append(keptRelocs, nil, tabRelocs)
		nextVM = pclnTabAddr + tabHdr.Size
		hdr.Flags |= machoFlagSubsectionsViaSyms
	}

	// Copy and remap LC_DYSYMTAB indirect symbol table if present.
	var indirectSyms []byte
	if hasDysym {
		if dysymCmd.Nindirectsyms > 0 {
			iStart := int(dysymCmd.Indirectsymoff)
			iLen := int(dysymCmd.Nindirectsyms) * 4
			if iStart+iLen > len(rawObj) {
				return nil, fmt.Errorf("pclntab: Mach-O indirect symtab exceeds file")
			}
			indirectSyms = slices.Clone(rawObj[iStart : iStart+iLen])
			for io := 0; io+4 <= len(indirectSyms); io += 4 {
				idx := le.Uint32(indirectSyms[io : io+4])
				if idx < 0x40000000 { // exclude INDIRECT_SYMBOL_LOCAL / ABS
					le.PutUint32(indirectSyms[io:io+4], remapSym(idx))
				}
			}
		}
		dysymCmd.Nlocalsym += newSymCount
		dysymCmd.Iextdefsym += newSymCount
		dysymCmd.Iundefsym += newSymCount
	}

	// Compute total load command size.
	segCmdSz := uint32(72 + len(keptSecs)*80)
	totalCmdSz := segCmdSz + uint32(24) // LC_SYMTAB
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

	// Reserve space for header + load commands; lay out section data, relocs, linkedit, symtab, strtab.
	var body bytes.Buffer
	baseOff := 32 + int(totalCmdSz)

	segDataStart := uint64(baseOff)
	for i := range keptSecs {
		if isMachOZerofill(keptSecs[i].Flags) {
			keptSecs[i].Offset = 0
			continue
		}
		align := 1 << min(keptSecs[i].Align, 12)
		cur := baseOff + body.Len()
		if rem := cur % align; rem != 0 {
			body.Write(make([]byte, align-rem))
		}
		keptSecs[i].Offset = uint32(baseOff + body.Len())
		body.Write(keptData[i])
	}
	segDataEnd := uint64(baseOff + body.Len())

	// Section relocations (4-byte aligned).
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

	// Linkedit payloads (LC_DATA_IN_CODE, LC_LINKER_OPTIMIZATION_HINT).
	for i := range otherCmd {
		oc := &otherCmd[i]
		if oc.dataSz == 0 {
			continue
		}
		if int(oc.dataOff+oc.dataSz) > len(rawObj) {
			return nil, fmt.Errorf("pclntab: Mach-O linkedit cmd %#x exceeds file", oc.cmd)
		}
		if rem := (baseOff + body.Len()) % 8; rem != 0 {
			body.Write(make([]byte, 8-rem))
		}
		newOff := uint32(baseOff + body.Len())
		le.PutUint32(oc.raw[8:12], newOff)
		body.Write(rawObj[oc.dataOff : oc.dataOff+oc.dataSz])
	}

	// Symbol table (8-byte aligned).
	if rem := (baseOff + body.Len()) % 8; rem != 0 {
		body.Write(make([]byte, 8-rem))
	}
	symCmd.Symoff = uint32(baseOff + body.Len())
	symCmd.Nsyms = uint32(len(origSyms)) + newSymCount
	_ = binary.Write(&body, le, origSyms[:insertAt])
	if len(newLocalSyms) > 0 {
		_ = binary.Write(&body, le, newLocalSyms)
	}
	_ = binary.Write(&body, le, origSyms[insertAt:])

	// Indirect symbol table (4-byte aligned).
	if hasDysym && len(indirectSyms) > 0 {
		if rem := (baseOff + body.Len()) % 4; rem != 0 {
			body.Write(make([]byte, 4-rem))
		}
		dysymCmd.Indirectsymoff = uint32(baseOff + body.Len())
		body.Write(indirectSyms)
	}

	// String table (4-byte padded).
	for len(strtab)%4 != 0 {
		strtab = append(strtab, 0)
	}
	symCmd.Stroff = uint32(baseOff + body.Len())
	symCmd.Strsize = uint32(len(strtab))
	body.Write(strtab)

	// Finalize LC_SEGMENT_64 header fields.
	segHdr.Len = segCmdSz
	segHdr.Nsect = uint32(len(keptSecs))
	segHdr.Offset = segDataStart
	segHdr.Filesz = segDataEnd - segDataStart
	segHdr.Memsz = nextVM - segHdr.Addr

	// Serialize header + load commands + body.
	var out bytes.Buffer
	out.Grow(baseOff + body.Len())
	_ = binary.Write(&out, le, hdr.Magic)
	_ = binary.Write(&out, le, uint32(hdr.Cpu))
	_ = binary.Write(&out, le, hdr.SubCpu)
	_ = binary.Write(&out, le, uint32(hdr.Type))
	_ = binary.Write(&out, le, hdr.Ncmd)
	_ = binary.Write(&out, le, hdr.Cmdsz)
	_ = binary.Write(&out, le, hdr.Flags)
	_ = binary.Write(&out, le, uint32(0)) // reserved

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
