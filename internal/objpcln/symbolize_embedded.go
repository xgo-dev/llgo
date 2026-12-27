package objpcln

import (
	"bytes"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"encoding/binary"
	"fmt"
	"os"
	"strings"
)

// LoadEmbeddedSymbolTable extracts embedded .llgo_pcln records from a linked
// Mach-O, ELF, or PE/COFF executable.
func LoadEmbeddedSymbolTable(binPath string) (*SymbolTable, error) {
	raw, err := os.ReadFile(binPath)
	if err != nil {
		return nil, fmt.Errorf("objpcln: read binary %s: %w", binPath, err)
	}
	switch {
	case len(raw) >= 4 && binary.LittleEndian.Uint32(raw[0:4]) == macho.Magic64:
		return loadMachOEmbeddedSymbolTable(binPath, raw)
	case len(raw) >= 4 && raw[0] == 0x7f && raw[1] == 'E' && raw[2] == 'L' && raw[3] == 'F':
		return loadELFEmbeddedSymbolTable(binPath, raw)
	case len(raw) >= 2 && raw[0] == 'M' && raw[1] == 'Z':
		return loadPEEmbeddedSymbolTable(binPath, raw)
	default:
		return nil, fmt.Errorf("objpcln: unsupported binary format in %s", binPath)
	}
}

func loadMachOEmbeddedSymbolTable(binPath string, raw []byte) (*SymbolTable, error) {
	mf, err := macho.NewFile(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("objpcln: open Mach-O %s: %w", binPath, err)
	}
	defer mf.Close()

	var pclnSec *macho.Section
	for _, sec := range mf.Sections {
		if sec.Name == "__llgo_pcln" {
			pclnSec = sec
			break
		}
	}
	if pclnSec == nil {
		return nil, ErrNoPCLNTable
	}

	var textBase uint64
	if textSeg := mf.Segment("__TEXT"); textSeg != nil {
		textBase = textSeg.Addr
	}
	fixups := parseMachOChainedFixups(raw, textBase)

	secData, err := pclnSec.Data()
	if err != nil {
		return nil, fmt.Errorf("objpcln: read Mach-O __llgo_pcln: %w", err)
	}

	sectionBytes := make(map[*macho.Section][]byte)
	readAtVM := func(addr uint64) ([]byte, bool) {
		for _, sec := range mf.Sections {
			if addr >= sec.Addr && addr < sec.Addr+sec.Size {
				data, ok := sectionBytes[sec]
				if !ok {
					var derr error
					data, derr = sec.Data()
					if derr != nil {
						return nil, false
					}
					sectionBytes[sec] = data
				}
				off := addr - sec.Addr
				if off < uint64(len(data)) {
					return data[off:], true
				}
			}
		}
		return nil, false
	}

	le := binary.LittleEndian
	const entSize = 24
	count := len(secData) / entSize
	entries := make([]SymbolEntry, 0, count)
	for i := range count {
		off := i * entSize
		fileOff := uint64(pclnSec.Offset) + uint64(off)
		fnAddr := le.Uint64(secData[off : off+8])
		if resolved, ok := fixups[fileOff]; ok {
			fnAddr = resolved
		}
		payAddr := le.Uint64(secData[off+8 : off+16])
		if resolved, ok := fixups[fileOff+8]; ok {
			payAddr = resolved
		}
		fnSize := le.Uint32(secData[off+16 : off+20])
		flags := le.Uint32(secData[off+20 : off+24])
		if fnAddr == 0 || payAddr == 0 {
			continue
		}
		paySlice, ok := readAtVM(payAddr)
		if !ok {
			continue
		}
		var pl *DecodedPayload
		var perr error
		if flags&FlagCompact != 0 {
			pl, perr = DecodeCompactPayload(payAddr, paySlice, flags, readAtVM)
		} else {
			pl, _, perr = DecodePayload(paySlice)
		}
		if perr != nil {
			continue
		}
		entries = append(entries, SymbolEntry{
			LinkedPC: fnAddr,
			FnSize:   fnSize,
			Flags:    flags,
			Payload:  pl,
		})
	}

	var anchorPC uint64
	if mf.Symtab != nil {
		for _, s := range mf.Symtab.Syms {
			if s.Name == "_"+AnchorSymbol || s.Name == AnchorSymbol {
				anchorPC = s.Value
				break
			}
		}
	}
	return &SymbolTable{
		Entries:  sortAndDedupEntries(entries),
		AnchorPC: anchorPC,
		Source:   binPath,
	}, nil
}

// parseMachOChainedFixups decodes LC_DYLD_CHAINED_FIXUPS rebase pointers in a
// 64-bit little-endian Mach-O executable, mapping file offset -> target VM addr.
func parseMachOChainedFixups(raw []byte, textBase uint64) map[uint64]uint64 {
	const (
		lcDyldChainedFixups    = 0x80000034
		chainedPtrARM64E       = 1
		chainedPtr64           = 2
		chainedPtr64Offset     = 6
		chainedPtrARM64EUser   = 7
		chainedPtrARM64EUser24 = 12
		chainedStartNone       = 0xffff
		chainedStartMulti      = 0x8000
	)
	if len(raw) < 32 {
		return nil
	}
	le := binary.LittleEndian
	ncmds := le.Uint32(raw[16:20])
	sizeofcmds := le.Uint32(raw[20:24])
	if uint64(32)+uint64(sizeofcmds) > uint64(len(raw)) {
		return nil
	}
	var dataOff, dataSize uint32
	pos := uint64(32)
	end := uint64(32) + uint64(sizeofcmds)
	for range ncmds {
		if pos+8 > end {
			break
		}
		cmd := le.Uint32(raw[pos : pos+4])
		cmdSz := uint64(le.Uint32(raw[pos+4 : pos+8]))
		if cmdSz < 8 || pos+cmdSz > end {
			break
		}
		if cmd == lcDyldChainedFixups && cmdSz >= 16 {
			dataOff = le.Uint32(raw[pos+8 : pos+12])
			dataSize = le.Uint32(raw[pos+12 : pos+16])
			break
		}
		pos += cmdSz
	}
	if dataOff == 0 || uint64(dataOff)+uint64(dataSize) > uint64(len(raw)) || dataSize < 28 {
		return nil
	}
	fixupData := raw[dataOff : dataOff+dataSize]
	startsOff := uint64(le.Uint32(fixupData[4:8]))
	if startsOff+4 > uint64(len(fixupData)) {
		return nil
	}
	starts := fixupData[startsOff:]
	segCount := uint64(le.Uint32(starts[0:4]))
	if 4+segCount*4 > uint64(len(starts)) {
		return nil
	}

	out := make(map[uint64]uint64)
	walkChain := func(startOff uint64, ptrFmt uint16) {
		off := startOff
		for steps := 0; off+8 <= uint64(len(raw)) && steps < 1<<20; steps++ {
			val := le.Uint64(raw[off : off+8])
			var (
				next   uint64
				stride uint64 = 4
			)
			switch ptrFmt {
			case chainedPtr64, chainedPtr64Offset:
				bind := (val >> 63) & 1
				next = (val >> 51) & 0xfff
				if bind == 0 {
					target := val & ((uint64(1) << 36) - 1)
					if ptrFmt == chainedPtr64Offset {
						out[off] = textBase + target
					} else {
						high8 := (val >> 36) & 0xff
						out[off] = target | (high8 << 56)
					}
				}
			case chainedPtrARM64E, chainedPtrARM64EUser, chainedPtrARM64EUser24:
				if ptrFmt == chainedPtrARM64E {
					stride = 8
				}
				auth := (val >> 63) & 1
				bind := (val >> 62) & 1
				next = (val >> 51) & 0x7ff
				if bind == 0 {
					if auth == 1 {
						target := val & 0xffffffff
						out[off] = textBase + target
					} else {
						target := val & ((uint64(1) << 43) - 1)
						if ptrFmt == chainedPtrARM64E {
							high8 := (val >> 43) & 0xff
							out[off] = target | (high8 << 56)
						} else {
							out[off] = textBase + target
						}
					}
				}
			default:
				return
			}
			if next == 0 {
				break
			}
			off += next * stride
		}
	}

	for si := range segCount {
		segInfoOff := uint64(le.Uint32(starts[4+si*4 : 8+si*4]))
		if segInfoOff == 0 || segInfoOff+22 > uint64(len(starts)) {
			continue
		}
		seg := starts[segInfoOff:]
		pageSize := uint64(le.Uint16(seg[4:6]))
		ptrFmt := le.Uint16(seg[6:8])
		segFileOff := le.Uint64(seg[8:16])
		pageCount := uint64(le.Uint16(seg[20:22]))
		if 22+pageCount*2 > uint64(len(seg)) {
			continue
		}
		for pi := range pageCount {
			ps := le.Uint16(seg[22+pi*2 : 24+pi*2])
			if ps == chainedStartNone {
				continue
			}
			pageBase := segFileOff + pi*pageSize
			if ps&chainedStartMulti != 0 {
				subIdx := uint64(ps & 0x7fff)
				for 22+subIdx*2+2 <= uint64(len(seg)) {
					sub := le.Uint16(seg[22+subIdx*2 : 24+subIdx*2])
					done := sub&chainedStartMulti != 0
					walkChain(pageBase+uint64(sub&0x7fff), ptrFmt)
					if done {
						break
					}
					subIdx++
				}
			} else {
				walkChain(pageBase+uint64(ps), ptrFmt)
			}
		}
	}
	return out
}

func loadELFEmbeddedSymbolTable(binPath string, raw []byte) (*SymbolTable, error) {
	ef, err := elf.NewFile(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("objpcln: open ELF %s: %w", binPath, err)
	}
	defer ef.Close()

	var pclnSec *elf.Section
	for _, sec := range ef.Sections {
		if sec.Name == "llgo_pcln" || sec.Name == ".llgo_pcln" {
			pclnSec = sec
			break
		}
	}
	if pclnSec == nil {
		return nil, ErrNoPCLNTable
	}

	is64 := ef.Class == elf.ELFCLASS64
	ptrSize := 4
	if is64 {
		ptrSize = 8
	}
	bo := ef.ByteOrder

	relAddends := readELFRelativeRelocs(ef, pclnSec.Addr, pclnSec.Addr+pclnSec.Size)
	secData, err := pclnSec.Data()
	if err != nil {
		return nil, fmt.Errorf("objpcln: read ELF %s: %w", pclnSec.Name, err)
	}

	sectionBytes := make(map[*elf.Section][]byte)
	readAtVM := func(addr uint64) ([]byte, bool) {
		for _, sec := range ef.Sections {
			if sec.Flags&elf.SHF_ALLOC == 0 || sec.Type == elf.SHT_NOBITS {
				continue
			}
			if addr >= sec.Addr && addr < sec.Addr+sec.Size {
				data, ok := sectionBytes[sec]
				if !ok {
					var derr error
					data, derr = sec.Data()
					if derr != nil {
						return nil, false
					}
					sectionBytes[sec] = data
				}
				off := addr - sec.Addr
				if off < uint64(len(data)) {
					return data[off:], true
				}
			}
		}
		return nil, false
	}

	readPtr := func(b []byte, vaddr uint64) uint64 {
		if val, ok := relAddends[vaddr]; ok {
			return val
		}
		if is64 {
			return bo.Uint64(b[:8])
		}
		return uint64(bo.Uint32(b[:4]))
	}

	entSize := ptrSize*2 + 8
	count := len(secData) / entSize
	entries := make([]SymbolEntry, 0, count)
	for i := range count {
		off := i * entSize
		vaddr := pclnSec.Addr + uint64(off)
		fnAddr := readPtr(secData[off:], vaddr)
		payAddr := readPtr(secData[off+ptrSize:], vaddr+uint64(ptrSize))
		fnSize := bo.Uint32(secData[off+ptrSize*2 : off+ptrSize*2+4])
		flags := bo.Uint32(secData[off+ptrSize*2+4 : off+ptrSize*2+8])
		if fnAddr == 0 || payAddr == 0 {
			continue
		}
		paySlice, ok := readAtVM(payAddr)
		if !ok {
			continue
		}
		var pl *DecodedPayload
		var perr error
		if flags&FlagCompact != 0 {
			pl, perr = DecodeCompactPayload(payAddr, paySlice, flags, readAtVM)
		} else {
			pl, _, perr = DecodePayload(paySlice)
		}
		if perr != nil {
			continue
		}
		entries = append(entries, SymbolEntry{
			LinkedPC: fnAddr,
			FnSize:   fnSize,
			Flags:    flags,
			Payload:  pl,
		})
	}

	var anchorPC uint64
	if syms, serr := ef.Symbols(); serr == nil {
		for _, s := range syms {
			if s.Name == AnchorSymbol {
				anchorPC = s.Value
				break
			}
		}
	}
	return &SymbolTable{
		Entries:  sortAndDedupEntries(entries),
		AnchorPC: anchorPC,
		Source:   binPath,
	}, nil
}

func readELFRelativeRelocs(ef *elf.File, startAddr, endAddr uint64) map[uint64]uint64 {
	out := make(map[uint64]uint64)
	if ef.Class != elf.ELFCLASS64 {
		return out
	}
	var wantType uint32
	switch ef.Machine {
	case elf.EM_X86_64:
		wantType = uint32(elf.R_X86_64_RELATIVE)
	case elf.EM_AARCH64:
		wantType = uint32(elf.R_AARCH64_RELATIVE)
	case elf.EM_RISCV:
		wantType = uint32(elf.R_RISCV_RELATIVE)
	default:
		return out
	}
	bo := ef.ByteOrder
	for _, sec := range ef.Sections {
		if sec.Type != elf.SHT_RELA {
			continue
		}
		data, err := sec.Data()
		if err != nil {
			continue
		}
		for off := 0; off+24 <= len(data); off += 24 {
			rOff := bo.Uint64(data[off : off+8])
			if rOff < startAddr || rOff >= endAddr {
				continue
			}
			rInfo := bo.Uint64(data[off+8 : off+16])
			if uint32(rInfo&0xffffffff) == wantType {
				addend := bo.Uint64(data[off+16 : off+24])
				out[rOff] = addend
			}
		}
	}
	return out
}

func loadPEEmbeddedSymbolTable(binPath string, raw []byte) (*SymbolTable, error) {
	pf, err := pe.NewFile(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("objpcln: open PE %s: %w", binPath, err)
	}
	defer pf.Close()

	var pclnSec *pe.Section
	for _, sec := range pf.Sections {
		if sec.Name == ".llgo_pcln" || sec.Name == ".llgo_pc" || strings.HasPrefix(sec.Name, ".llgo_pcln$") {
			pclnSec = sec
			break
		}
	}
	if pclnSec == nil {
		return nil, ErrNoPCLNTable
	}

	var imageBase uint64
	ptrSize := 8
	switch oh := pf.OptionalHeader.(type) {
	case *pe.OptionalHeader64:
		imageBase = oh.ImageBase
		ptrSize = 8
	case *pe.OptionalHeader32:
		imageBase = uint64(oh.ImageBase)
		ptrSize = 4
	}

	secData, err := pclnSec.Data()
	if err != nil {
		return nil, fmt.Errorf("objpcln: read PE %s: %w", pclnSec.Name, err)
	}
	sectionBytes := make(map[*pe.Section][]byte)
	readAtVM := func(addr uint64) ([]byte, bool) {
		for _, sec := range pf.Sections {
			secStart := imageBase + uint64(sec.VirtualAddress)
			secSize := uint64(sec.VirtualSize)
			if secSize == 0 {
				secSize = uint64(sec.Size)
			}
			if addr >= secStart && addr < secStart+secSize {
				data, ok := sectionBytes[sec]
				if !ok {
					var derr error
					data, derr = sec.Data()
					if derr != nil {
						return nil, false
					}
					sectionBytes[sec] = data
				}
				off := addr - secStart
				if off < uint64(len(data)) {
					return data[off:], true
				}
			}
		}
		return nil, false
	}

	le := binary.LittleEndian
	entSize := ptrSize*2 + 8
	count := len(secData) / entSize
	entries := make([]SymbolEntry, 0, count)
	for i := range count {
		off := i * entSize
		var fnAddr, payAddr uint64
		if ptrSize == 8 {
			fnAddr = le.Uint64(secData[off : off+8])
			payAddr = le.Uint64(secData[off+8 : off+16])
		} else {
			fnAddr = uint64(le.Uint32(secData[off : off+4]))
			payAddr = uint64(le.Uint32(secData[off+4 : off+8]))
		}
		fnSize := le.Uint32(secData[off+ptrSize*2 : off+ptrSize*2+4])
		flags := le.Uint32(secData[off+ptrSize*2+4 : off+ptrSize*2+8])
		if fnAddr == 0 || payAddr == 0 {
			continue
		}
		paySlice, ok := readAtVM(payAddr)
		if !ok {
			continue
		}
		var pl *DecodedPayload
		var perr error
		if flags&FlagCompact != 0 {
			pl, perr = DecodeCompactPayload(payAddr, paySlice, flags, readAtVM)
		} else {
			pl, _, perr = DecodePayload(paySlice)
		}
		if perr != nil {
			continue
		}
		entries = append(entries, SymbolEntry{
			LinkedPC: fnAddr,
			FnSize:   fnSize,
			Flags:    flags,
			Payload:  pl,
		})
	}
	return &SymbolTable{
		Entries: sortAndDedupEntries(entries),
		Source:  binPath,
	}, nil
}
