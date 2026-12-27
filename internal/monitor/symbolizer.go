package monitor

import (
	"bytes"
	"debug/dwarf"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/xgo-dev/llgo/internal/objpcln"
)

// Location describes a resolved source code location for a target PC address.
type Location struct {
	FuncName string
	File     string
	Line     int
	Column   int
}

// Valid reports whether l carries a file or function attribution.
func (l Location) Valid() bool {
	return l.File != "" || l.FuncName != ""
}

// String formats l as a concise human-readable location such as
// "main.boom (main.go:42)" or "main.go:42:5".
func (l Location) String() string {
	var filePart string
	if l.File != "" {
		if l.Line > 0 && l.Column > 0 {
			filePart = fmt.Sprintf("%s:%d:%d", l.File, l.Line, l.Column)
		} else if l.Line > 0 {
			filePart = fmt.Sprintf("%s:%d", l.File, l.Line)
		} else {
			filePart = l.File
		}
	}
	switch {
	case l.FuncName != "" && filePart != "":
		return fmt.Sprintf("%s (%s)", l.FuncName, filePart)
	case filePart != "":
		return filePart
	default:
		return l.FuncName
	}
}

// Symbolizer resolves a program counter address to a source location.
type Symbolizer interface {
	Symbolize(addr uint64) (Location, bool)
}

// SymbolizerFunc adapts a plain function to Symbolizer.
type SymbolizerFunc func(addr uint64) (Location, bool)

func (f SymbolizerFunc) Symbolize(addr uint64) (Location, bool) {
	return f(addr)
}

type lineSpan struct {
	start uint64
	end   uint64
	file  string
	line  int
	col   int
}

type funcSpan struct {
	start uint64
	end   uint64
	name  string
}

// BinarySymbolizer resolves target PC addresses using cached DWARF debug info,
// ELF/Mach-O symbol tables, and optional LLGo external .pclntab sidecars.
type BinarySymbolizer struct {
	lines       []lineSpan
	maxLineSpan uint64
	inlines     []funcSpan
	maxInlSpan  uint64
	subprogs    []funcSpan
	maxSubSpan  uint64
	syms        []funcSpan
	maxSymSpan  uint64
	pcln        []pclnFunc
}

// OpenSymbolizer loads debug and symbol metadata from executable, automatically
// loading an adjacent "<executable>.pclntab" sidecar when present.
func OpenSymbolizer(executable string) (*BinarySymbolizer, error) {
	return OpenSymbolizerWithPCLN(executable, "")
}

// OpenSymbolizerWithPCLN loads debug and symbol metadata from executable and an
// optional explicit external .pclntab sidecar path.
func OpenSymbolizerWithPCLN(executable, pclnPath string) (*BinarySymbolizer, error) {
	binData, err := os.ReadFile(executable)
	if err != nil {
		return nil, fmt.Errorf("monitor: read executable %s: %w", executable, err)
	}
	var pclnData []byte
	if pclnPath != "" {
		pclnData, err = os.ReadFile(pclnPath)
		if err != nil {
			return nil, fmt.Errorf("monitor: read pclntab %s: %w", pclnPath, err)
		}
	} else if data, rerr := os.ReadFile(executable + ".pclntab"); rerr == nil {
		pclnData = data
	}
	return NewSymbolizerFromBytes(binData, pclnData)
}

// NewSymbolizerFromBytes constructs a BinarySymbolizer from an in-memory
// executable (ELF, Mach-O, or PE) and optional external .pclntab sidecar bytes.
func NewSymbolizerFromBytes(binData, pclnData []byte) (*BinarySymbolizer, error) {
	s := &BinarySymbolizer{}

	var dw *dwarf.Data
	var recognized bool

	if ef, err := elf.NewFile(bytes.NewReader(binData)); err == nil {
		recognized = true
		if d, derr := ef.DWARF(); derr == nil {
			dw = d
		}
		s.indexELFSymbols(ef)
		_ = ef.Close()
	} else if mf, err := macho.NewFile(bytes.NewReader(binData)); err == nil {
		recognized = true
		if d, derr := mf.DWARF(); derr == nil {
			dw = d
		}
		s.indexMachOSymbols(mf)
		_ = mf.Close()
	} else if pf, err := pe.NewFile(bytes.NewReader(binData)); err == nil {
		recognized = true
		if d, derr := pf.DWARF(); derr == nil {
			dw = d
		}
		_ = pf.Close()
	}

	if dw != nil {
		s.indexDWARF(dw)
	}
	if len(pclnData) > 0 {
		if err := s.indexExternalPCLN(pclnData, binData); err != nil {
			// If executable itself was recognized and already has DWARF or symbols,
			// ignore stale sidecar softly; otherwise propagate the error.
			if !recognized || (len(s.lines) == 0 && len(s.syms) == 0 && len(s.subprogs) == 0) {
				return nil, fmt.Errorf("monitor: invalid pclntab: %w", err)
			}
		}
	}

	if !recognized && len(s.pcln) == 0 {
		return nil, errors.New("monitor: unsupported executable format")
	}

	s.maxLineSpan = sortLineSpans(s.lines)
	s.maxInlSpan = sortFuncSpans(s.inlines)
	s.maxSubSpan = sortFuncSpans(s.subprogs)
	s.maxSymSpan = sortFuncSpans(s.syms)
	return s, nil
}

// Symbolize resolves addr to a source location. When an exact lookup misses on
// an odd address (common for ARM Thumb PC/LR values), it retries with bit 0
// cleared.
func (s *BinarySymbolizer) Symbolize(addr uint64) (Location, bool) {
	if s == nil || addr == 0 {
		return Location{}, false
	}
	if loc, ok := s.lookup(addr); ok {
		return loc, true
	}
	if addr&1 == 1 {
		return s.lookup(addr &^ 1)
	}
	return Location{}, false
}

func (s *BinarySymbolizer) lookup(addr uint64) (Location, bool) {
	var loc Location

	if ls, ok := findLineSpan(s.lines, s.maxLineSpan, addr); ok {
		loc.File = ls.file
		loc.Line = ls.line
		loc.Column = ls.col
	}
	if name, ok := findFuncSpan(s.inlines, s.maxInlSpan, addr); ok {
		loc.FuncName = name
	} else if name, ok := findFuncSpan(s.subprogs, s.maxSubSpan, addr); ok {
		loc.FuncName = name
	} else if name, ok := findFuncSpan(s.syms, s.maxSymSpan, addr); ok {
		loc.FuncName = name
	}

	if loc.File == "" || loc.FuncName == "" {
		if ploc, ok := s.lookupPCLN(addr); ok {
			if loc.File == "" {
				loc.File = ploc.File
				loc.Line = ploc.Line
			}
			if loc.FuncName == "" {
				loc.FuncName = ploc.FuncName
			}
		}
	}
	return loc, loc.Valid()
}

func (s *BinarySymbolizer) indexDWARF(dw *dwarf.Data) {
	subprogNames := make(map[dwarf.Offset]string)
	r1 := dw.Reader()
	for {
		e, err := r1.Next()
		if err != nil || e == nil {
			break
		}
		if e.Tag == dwarf.TagSubprogram {
			name := dwarfEntryName(e)
			if name != "" {
				subprogNames[e.Offset] = objpcln.FormatGoFuncName("", name)
			}
		}
	}

	r2 := dw.Reader()
	for {
		e, err := r2.Next()
		if err != nil || e == nil {
			break
		}
		switch e.Tag {
		case dwarf.TagCompileUnit:
			s.indexCompileUnitLines(dw, e)
		case dwarf.TagSubprogram:
			name := subprogNames[e.Offset]
			if name == "" {
				if ao, ok := e.Val(dwarf.AttrAbstractOrigin).(dwarf.Offset); ok {
					name = subprogNames[ao]
				}
			}
			if name == "" {
				continue
			}
			if ranges, rerr := dw.Ranges(e); rerr == nil {
				for _, rng := range ranges {
					if rng[1] > rng[0] && !isDWARFTombstone(rng[0]) {
						s.subprogs = append(s.subprogs, funcSpan{
							start: rng[0],
							end:   rng[1],
							name:  name,
						})
					}
				}
			}
		case dwarf.TagInlinedSubroutine:
			name := ""
			if ao, ok := e.Val(dwarf.AttrAbstractOrigin).(dwarf.Offset); ok {
				name = subprogNames[ao]
			}
			if name == "" {
				if n := dwarfEntryName(e); n != "" {
					name = objpcln.FormatGoFuncName("", n)
				}
			}
			if name == "" {
				continue
			}
			if ranges, rerr := dw.Ranges(e); rerr == nil {
				for _, rng := range ranges {
					if rng[1] > rng[0] && !isDWARFTombstone(rng[0]) {
						s.inlines = append(s.inlines, funcSpan{
							start: rng[0],
							end:   rng[1],
							name:  name,
						})
					}
				}
			}
		}
	}
}

func dwarfEntryName(e *dwarf.Entry) string {
	if n, ok := e.Val(dwarf.AttrName).(string); ok && n != "" {
		return n
	}
	if n, ok := e.Val(dwarf.AttrLinkageName).(string); ok && n != "" {
		return n
	}
	return ""
}

func (s *BinarySymbolizer) indexCompileUnitLines(dw *dwarf.Data, cu *dwarf.Entry) {
	lr, err := dw.LineReader(cu)
	if err != nil || lr == nil {
		return
	}
	lineEntry := dwarf.LineEntry{EndSequence: true}
	for {
		prev := lineEntry
		if err := lr.Next(&lineEntry); err != nil {
			if err == io.EOF {
				break
			}
			return
		}
		if prev.EndSequence && isDWARFTombstone(lineEntry.Address) {
			// Skip dead-stripped / --gc-sections tombstone sequences.
			for !lineEntry.EndSequence {
				if err := lr.Next(&lineEntry); err != nil {
					return
				}
			}
			continue
		}
		if !prev.EndSequence && lineEntry.Address > prev.Address && prev.File != nil && prev.File.Name != "" {
			s.lines = append(s.lines, lineSpan{
				start: prev.Address,
				end:   lineEntry.Address,
				file:  prev.File.Name,
				line:  prev.Line,
				col:   prev.Column,
			})
		}
	}
}

func isDWARFTombstone(addr uint64) bool {
	return addr == 0 ||
		addr == 0xfffffffe ||
		addr == 0xffffffff ||
		addr == 0xfffffffffffffffe ||
		addr == 0xffffffffffffffff
}

func (s *BinarySymbolizer) indexELFSymbols(ef *elf.File) {
	syms, err := ef.Symbols()
	if err != nil {
		return
	}
	type rawSym struct {
		name string
		addr uint64
		size uint64
	}
	bySec := make(map[elf.SectionIndex][]rawSym)
	for _, sym := range syms {
		if sym.Name == "" || int(sym.Section) <= 0 || int(sym.Section) >= len(ef.Sections) {
			continue
		}
		sec := ef.Sections[sym.Section]
		if sec.Flags&elf.SHF_EXECINSTR == 0 {
			continue
		}
		symType := elf.ST_TYPE(sym.Info)
		if symType != elf.STT_FUNC && symType != elf.STT_NOTYPE {
			continue
		}
		// Skip ARM/RISC-V mapping symbols such as $t, $a, $d, $x.
		if strings.HasPrefix(sym.Name, "$") {
			continue
		}
		bySec[sym.Section] = append(bySec[sym.Section], rawSym{
			name: objpcln.FormatGoFuncName("", sym.Name),
			addr: sym.Value,
			size: sym.Size,
		})
	}
	for secIdx, list := range bySec {
		slices.SortFunc(list, func(a, b rawSym) int {
			if a.addr != b.addr {
				if a.addr < b.addr {
					return -1
				}
				return 1
			}
			return strings.Compare(a.name, b.name)
		})
		secEnd := ef.Sections[secIdx].Addr + ef.Sections[secIdx].Size
		for i, rs := range list {
			end := rs.addr + rs.size
			if rs.size == 0 {
				end = secEnd
				for j := i + 1; j < len(list); j++ {
					if list[j].addr > rs.addr {
						end = list[j].addr
						break
					}
				}
			}
			if end > rs.addr {
				s.syms = append(s.syms, funcSpan{
					start: rs.addr,
					end:   end,
					name:  rs.name,
				})
			}
		}
	}
}

func (s *BinarySymbolizer) indexMachOSymbols(mf *macho.File) {
	if mf.Symtab == nil {
		return
	}
	textSecIdx := uint8(0)
	var textEnd uint64
	for i, sec := range mf.Sections {
		if sec.Seg == "__TEXT" && sec.Name == "__text" {
			textSecIdx = uint8(i + 1)
			textEnd = sec.Addr + sec.Size
			break
		}
	}
	if textSecIdx == 0 {
		return
	}
	type rawSym struct {
		name string
		addr uint64
	}
	var list []rawSym
	for _, sym := range mf.Symtab.Syms {
		if sym.Sect != textSecIdx || sym.Type&0xe0 != 0 || sym.Name == "" {
			continue
		}
		if strings.HasPrefix(sym.Name, "ltmp") || strings.HasPrefix(sym.Name, "L") {
			continue
		}
		clean := strings.TrimPrefix(sym.Name, "_")
		list = append(list, rawSym{
			name: objpcln.FormatGoFuncName("", clean),
			addr: sym.Value,
		})
	}
	slices.SortFunc(list, func(a, b rawSym) int {
		if a.addr != b.addr {
			if a.addr < b.addr {
				return -1
			}
			return 1
		}
		return strings.Compare(a.name, b.name)
	})
	for i, rs := range list {
		end := textEnd
		for j := i + 1; j < len(list); j++ {
			if list[j].addr > rs.addr {
				end = list[j].addr
				break
			}
		}
		if end > rs.addr {
			s.syms = append(s.syms, funcSpan{
				start: rs.addr,
				end:   end,
				name:  rs.name,
			})
		}
	}
}

func sortLineSpans(spans []lineSpan) uint64 {
	slices.SortFunc(spans, func(a, b lineSpan) int {
		if a.start != b.start {
			if a.start < b.start {
				return -1
			}
			return 1
		}
		if a.end != b.end {
			if a.end < b.end {
				return -1
			}
			return 1
		}
		return 0
	})
	var maxLen uint64
	for _, sp := range spans {
		if d := sp.end - sp.start; d > maxLen {
			maxLen = d
		}
	}
	return maxLen
}

func sortFuncSpans(spans []funcSpan) uint64 {
	slices.SortFunc(spans, func(a, b funcSpan) int {
		if a.start != b.start {
			if a.start < b.start {
				return -1
			}
			return 1
		}
		if a.end != b.end {
			if a.end < b.end {
				return -1
			}
			return 1
		}
		return strings.Compare(a.name, b.name)
	})
	var maxLen uint64
	for _, sp := range spans {
		if d := sp.end - sp.start; d > maxLen {
			maxLen = d
		}
	}
	return maxLen
}

func findLineSpan(spans []lineSpan, maxLen, addr uint64) (lineSpan, bool) {
	if len(spans) == 0 {
		return lineSpan{}, false
	}
	idx := sort.Search(len(spans), func(i int) bool {
		return spans[i].start > addr
	})
	var best lineSpan
	found := false
	for i := idx - 1; i >= 0; i-- {
		sp := spans[i]
		if addr-sp.start >= maxLen {
			break
		}
		if addr >= sp.start && addr < sp.end {
			if !found || (sp.end-sp.start) < (best.end-best.start) {
				best = sp
				found = true
			}
		}
	}
	return best, found
}

func findFuncSpan(spans []funcSpan, maxLen, addr uint64) (string, bool) {
	if len(spans) == 0 {
		return "", false
	}
	idx := sort.Search(len(spans), func(i int) bool {
		return spans[i].start > addr
	})
	var best funcSpan
	found := false
	for i := idx - 1; i >= 0; i-- {
		sp := spans[i]
		if addr-sp.start >= maxLen {
			break
		}
		if addr >= sp.start && addr < sp.end {
			if !found || (sp.end-sp.start) < (best.end-best.start) {
				best = sp
				found = true
			}
		}
	}
	return best.name, found
}
