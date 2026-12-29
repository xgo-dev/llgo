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

func decodeEmbeddedEntries(secAddr uint64, secData []byte, bo binary.ByteOrder, is64 bool, readAtVM func(uint64) ([]byte, bool)) []SymbolEntry {
	count := len(secData) / EmbeddedEntrySize
	entries := make([]SymbolEntry, 0, count)
	for i := range count {
		off := i * EmbeddedEntrySize
		fnRel := int32(bo.Uint32(secData[off : off+4]))
		payRel := int32(bo.Uint32(secData[off+4 : off+8]))
		if fnRel == 0 || payRel == 0 {
			continue
		}
		slotAddr := secAddr + uint64(off)
		fnAddr := uint64(int64(slotAddr) + int64(fnRel))
		payAddr := uint64(int64(slotAddr+4) + int64(payRel))
		if !is64 {
			fnAddr = uint64(uint32(fnAddr))
			payAddr = uint64(uint32(payAddr))
		}
		if fnAddr == 0 || payAddr == 0 {
			continue
		}
		fnSize, flags := UnpackEmbeddedSizeFlags(bo.Uint32(secData[off+8 : off+12]))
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
	return entries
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

	entries := decodeEmbeddedEntries(pclnSec.Addr, secData, binary.LittleEndian, true, readAtVM)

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

	entries := decodeEmbeddedEntries(pclnSec.Addr, secData, ef.ByteOrder, ef.Class == elf.ELFCLASS64, readAtVM)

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
	is64 := true
	switch oh := pf.OptionalHeader.(type) {
	case *pe.OptionalHeader64:
		imageBase = oh.ImageBase
		is64 = true
	case *pe.OptionalHeader32:
		imageBase = uint64(oh.ImageBase)
		is64 = false
	}

	secData, err := pclnSec.Data()
	if err != nil {
		return nil, fmt.Errorf("objpcln: read PE %s: %w", pclnSec.Name, err)
	}
	if pclnSec.VirtualSize > 0 && uint32(len(secData)) > pclnSec.VirtualSize {
		secData = secData[:pclnSec.VirtualSize]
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

	pclnBase := imageBase + uint64(pclnSec.VirtualAddress)
	entries := decodeEmbeddedEntries(pclnBase, secData, binary.LittleEndian, is64, readAtVM)
	return &SymbolTable{
		Entries: sortAndDedupEntries(entries),
		Source:  binPath,
	}, nil
}
