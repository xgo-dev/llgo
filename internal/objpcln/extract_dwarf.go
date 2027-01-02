package objpcln

import (
	"bytes"
	"debug/dwarf"
	"debug/macho"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
)

type cguFuncMeta struct {
	sym    string
	asmSym string
	goName string
	flags  uint32
}

// stripOutlineSuffix strips a compiler-synthesized "$outline#<digits>",
// ".init$p<digits>", or ".init$v<digits>" suffix, returning the parent symbol
// and true when matched.
func stripOutlineSuffix(s string) (string, bool) {
	if idx := strings.LastIndex(s, "$outline#"); idx > 0 {
		rest := s[idx+len("$outline#"):]
		if isAllASCIIDigits(rest) {
			return s[:idx], true
		}
	}
	for _, marker := range []string{".init$p", ".init$v"} {
		if idx := strings.LastIndex(s, marker); idx > 0 {
			rest := s[idx+len(marker):]
			if isAllASCIIDigits(rest) {
				return s[:idx+len(".init")], true
			}
		}
	}
	return s, false
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isOutlineHelperSym reports whether sym (optionally carrying trailing
// coroutine suffixes) identifies a compiler-synthesized outline or init-chunk
// helper whose immediate parent frame shares the same logical Go function name.
func isOutlineHelperSym(sym string) bool {
	s := sym
	for {
		switch {
		case strings.HasSuffix(s, "$rescoro"):
			s = strings.TrimSuffix(s, "$rescoro")
		case strings.HasSuffix(s, "$sb$resume"):
			s = strings.TrimSuffix(s, "$sb$resume")
		case strings.HasSuffix(s, "$resume"):
			s = strings.TrimSuffix(s, "$resume")
		case strings.HasSuffix(s, "$coro"):
			s = strings.TrimSuffix(s, "$coro")
		default:
			_, ok := stripOutlineSuffix(s)
			return ok
		}
	}
}

func buildCGUFuncMap(format ObjectFormat, ptrSize int64, cgu *lir.CGU) map[string]cguFuncMeta {
	if cgu == nil {
		return nil
	}
	m := make(map[string]cguFuncMeta, len(cgu.Funcs))
	var fmvDispatchers map[string]bool
	for _, fn := range cgu.Funcs {
		if fn == nil || fn.NumBlocks() == 0 {
			continue
		}
		if idx := strings.Index(fn.Spec.Sym, ".__llgo_fmv_guard_"); idx > 0 {
			if fmvDispatchers == nil {
				fmvDispatchers = make(map[string]bool)
			}
			fmvDispatchers[fn.Spec.Sym[:idx]] = true
		}
	}
	var subprogLine map[string]uint32
	if cgu.Debug != nil && len(cgu.Debug.Subprograms) > 0 {
		subprogLine = make(map[string]uint32, len(cgu.Debug.Subprograms))
		for i := range cgu.Debug.Subprograms {
			sp := &cgu.Debug.Subprograms[i]
			line := sp.Line
			if line == 0 {
				line = sp.Loc.Line
			}
			subprogLine[sp.Sym] = line
		}
	}
	leadingUnderscore := format == FormatMachO || (format == FormatCOFF && ptrSize == 4)
	for _, fn := range cgu.Funcs {
		if fn == nil || fn.NumBlocks() == 0 {
			continue
		}
		sym := fn.Spec.Sym
		asmSym := sym
		if strings.HasPrefix(asmSym, "\x01") {
			asmSym = asmSym[1:]
		} else if leadingUnderscore {
			asmSym = "_" + asmSym
		}
		flags := ClassifyFlags(cgu.ID, sym)
		if fmvDispatchers[sym] {
			flags |= FlagSkip
		}
		if fn.Spec.HasAttr(lir.AttrWrapper) {
			flags |= FlagWrapper
			if isWrapperSkipSym(sym) || isWrapperSkipSym(fn.Spec.OwnerSym) {
				flags |= FlagSkip
			}
		} else if cgu.Debug != nil && strings.HasPrefix(sym, "(") && !strings.Contains(sym, "$") {
			hasLine := fn.DebugMeta != nil && fn.DebugMeta.Loc.Line != 0
			if !hasLine && subprogLine != nil {
				hasLine = subprogLine[sym] != 0
			}
			if !hasLine {
				flags |= FlagWrapper
			}
		}
		if flags&FlagSkip == 0 && (isOutlineHelperSym(sym) || isOutlineHelperSym(fn.Spec.OwnerSym)) {
			flags |= FlagOutline
		}
		goName := FormatGoFuncName(cgu.ID, sym)
		if fn.Spec.OwnerSym != "" {
			goName = FormatGoFuncName(cgu.ID, fn.Spec.OwnerSym)
		}
		meta := cguFuncMeta{
			sym:    sym,
			asmSym: asmSym,
			goName: goName,
			flags:  flags,
		}
		m[asmSym] = meta
	}
	// Go's debug/macho strips the leading '_' from symbols containing '.'
	// (Go issue 33808); index stripped aliases only when they do not collide
	// with another function's exact asmSym (e.g. _foo vs __foo linknames).
	if leadingUnderscore {
		aliases := make([]cguFuncMeta, 0, len(m))
		for _, meta := range m {
			if strings.HasPrefix(meta.asmSym, "_") {
				aliases = append(aliases, meta)
			}
		}
		for _, meta := range aliases {
			alias := meta.asmSym[1:]
			if _, exists := m[alias]; !exists {
				m[alias] = meta
			}
		}
	}
	return m
}

// ExtractFromObject reads machine-code function boundaries, line tables, and
// nested DW_TAG_inlined_subroutine trees from a compiled object file on disk.
func ExtractFromObject(objPath string, format ObjectFormat, ptrSize int64, cgu *lir.CGU) ([]*FuncRecord, error) {
	raw, err := os.ReadFile(objPath)
	if err != nil {
		return nil, fmt.Errorf("objpcln: read object %s: %w", objPath, err)
	}
	return ExtractFromBytes(raw, format, ptrSize, cgu)
}

// ExtractFromBytes reads machine-code function boundaries, line tables, and
// nested DW_TAG_inlined_subroutine trees from in-memory object bytes
// (Mach-O, ELF, or COFF) using Go's standard debug/* packages.
func ExtractFromBytes(rawObj []byte, format ObjectFormat, ptrSize int64, cgu *lir.CGU) ([]*FuncRecord, error) {
	funcMap := buildCGUFuncMap(format, ptrSize, cgu)
	if len(funcMap) == 0 {
		return nil, nil
	}
	switch format {
	case FormatMachO:
		return extractMachOBytes(rawObj, funcMap)
	case FormatELF:
		return extractELFBytes(rawObj, funcMap)
	case FormatCOFF:
		return extractCOFFBytes(rawObj, funcMap)
	default:
		return nil, nil
	}
}

func extractMachOBytes(rawObj []byte, funcMap map[string]cguFuncMeta) ([]*FuncRecord, error) {
	mf, err := macho.NewFile(bytes.NewReader(rawObj))
	if err != nil {
		return nil, fmt.Errorf("objpcln: parse Mach-O: %w", err)
	}
	defer mf.Close()

	if mf.Symtab == nil {
		return nil, nil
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
		return nil, nil
	}

	type rawSym struct {
		name   string
		value  uint64
		symIdx uint32
	}
	var allText []rawSym
	for symIdx, s := range mf.Symtab.Syms {
		if s.Sect != textSecIdx {
			continue
		}
		if s.Type&0xe0 != 0 {
			continue
		}
		if strings.HasPrefix(s.Name, "ltmp") || strings.HasPrefix(s.Name, "L") {
			continue
		}
		allText = append(allText, rawSym{name: s.Name, value: s.Value, symIdx: uint32(symIdx)})
	}
	slices.SortFunc(allText, func(a, b rawSym) int {
		if a.value != b.value {
			if a.value < b.value {
				return -1
			}
			return 1
		}
		return strings.Compare(a.name, b.name)
	})

	nextAddr := computeNextGreaterAddrs(allText, textEnd, func(s rawSym) uint64 { return s.value })
	var funcs []*FuncRecord
	for i, rs := range allText {
		meta, ok := funcMap[rs.name]
		if !ok {
			continue
		}
		var sz uint32
		if nextAddr[i] > rs.value {
			sz = uint32(nextAddr[i] - rs.value)
		}
		funcs = append(funcs, &FuncRecord{
			AsmSym:  meta.asmSym,
			OrigSym: meta.sym,
			GoName:  meta.goName,
			Addr:    rs.value,
			FnSize:  sz,
			Flags:   meta.flags,
			SymIdx:  rs.symIdx,
		})
	}
	if len(funcs) == 0 {
		return nil, nil
	}

	if dw, derr := loadRelocatedMachODWARF(mf); derr == nil && dw != nil {
		extractDWARFPCLN(dw, funcs)
	}
	return funcs, nil
}

// computeNextGreaterAddrs returns, for each element of a value-sorted slice,
// the next strictly greater address (or end when no greater element exists) in O(n).
func computeNextGreaterAddrs[T any](sorted []T, end uint64, addr func(T) uint64) []uint64 {
	next := make([]uint64, len(sorted))
	cur := end
	for i := len(sorted) - 1; i >= 0; i-- {
		if i+1 < len(sorted) && addr(sorted[i+1]) > addr(sorted[i]) {
			cur = addr(sorted[i+1])
		}
		next[i] = cur
	}
	return next
}

func machoDWARFSuffix(name string) string {
	if !strings.HasPrefix(name, "__debug_") {
		return ""
	}
	if name == "__debug_str_offs" {
		return "str_offsets"
	}
	return name[len("__debug_"):]
}

func machoDebugRelocTypes(cpu macho.Cpu) (unsType, subType uint8, hasSub bool, ok bool) {
	switch cpu {
	case macho.CpuArm64:
		return uint8(macho.ARM64_RELOC_UNSIGNED), uint8(macho.ARM64_RELOC_SUBTRACTOR), true, true
	case macho.CpuAmd64:
		return uint8(macho.X86_64_RELOC_UNSIGNED), uint8(macho.X86_64_RELOC_SUBTRACTOR), true, true
	case macho.Cpu386, macho.CpuArm:
		return uint8(macho.GENERIC_RELOC_VANILLA), 0, false, true
	default:
		return 0, 0, false, false
	}
}

func addMachORelocVal(bo binary.ByteOrder, buf []byte, off uint64, width int, delta uint64) {
	if width == 8 {
		bo.PutUint64(buf[off:off+8], bo.Uint64(buf[off:off+8])+delta)
	} else {
		bo.PutUint32(buf[off:off+4], bo.Uint32(buf[off:off+4])+uint32(delta))
	}
}

// applyMachODebugRelocs applies relocations on a Mach-O __DWARF section buffer.
func applyMachODebugRelocs(mf *macho.File, relocs []macho.Reloc, buf []byte) {
	unsType, subType, hasSub, ok := machoDebugRelocTypes(mf.Cpu)
	if !ok || len(relocs) == 0 {
		return
	}
	bo := mf.ByteOrder
	var syms []macho.Symbol
	if mf.Symtab != nil {
		syms = mf.Symtab.Syms
	}
	symVal := func(idx uint32) (uint64, bool) {
		if int(idx) >= len(syms) {
			return 0, false
		}
		return syms[idx].Value, true
	}
	for i := 0; i < len(relocs); i++ {
		rel := relocs[i]
		if rel.Pcrel || rel.Scattered {
			continue
		}
		width := 1 << rel.Len
		if width != 4 && width != 8 {
			continue
		}
		off := uint64(rel.Addr)
		if off+uint64(width) > uint64(len(buf)) {
			continue
		}
		if hasSub && rel.Type == subType && i+1 < len(relocs) {
			next := relocs[i+1]
			if !next.Scattered && !next.Pcrel && next.Addr == rel.Addr && next.Type == unsType && next.Len == rel.Len {
				var addAddr, subAddr uint64
				valid := true
				if rel.Extern {
					subAddr, valid = symVal(rel.Value)
				}
				if valid && next.Extern {
					addAddr, valid = symVal(next.Value)
				}
				if valid && (rel.Extern || next.Extern) {
					addMachORelocVal(bo, buf, off, width, addAddr-subAddr)
				}
				i++
				continue
			}
		}
		if rel.Type == unsType && rel.Extern {
			if addr, ok := symVal(rel.Value); ok {
				addMachORelocVal(bo, buf, off, width, addr)
			}
		}
	}
}

func loadRelocatedMachODWARF(mf *macho.File) (*dwarf.Data, error) {
	secData := make(map[string][]byte)
	for _, sec := range mf.Sections {
		suffix := machoDWARFSuffix(sec.Name)
		if suffix == "" {
			continue
		}
		d, err := sec.Data()
		if err != nil {
			continue
		}
		cp := slices.Clone(d)
		applyMachODebugRelocs(mf, sec.Relocs, cp)
		secData[suffix] = cp
	}
	if len(secData["info"]) == 0 && len(secData["line"]) == 0 {
		return nil, nil
	}
	dw, err := dwarf.New(
		secData["abbrev"],
		secData["aranges"],
		secData["frame"],
		secData["info"],
		secData["line"],
		secData["pubnames"],
		secData["ranges"],
		secData["str"],
	)
	if err != nil {
		return nil, err
	}
	for _, extra := range []string{"addr", "line_str", "rnglists", "str_offsets"} {
		if d := secData[extra]; len(d) > 0 {
			_ = dw.AddSection(".debug_"+extra, d)
		}
	}
	return dw, nil
}

func findPCLNFunc(funcs []*FuncRecord, addr uint64) *FuncRecord {
	lo, hi := 0, len(funcs)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if funcs[mid].Addr <= addr {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	idx := lo - 1
	if idx < 0 {
		return nil
	}
	f := funcs[idx]
	if f.FnSize == 0 {
		if addr == f.Addr {
			return f
		}
		return nil
	}
	if addr >= f.Addr && addr < f.Addr+uint64(f.FnSize) {
		return f
	}
	return nil
}

// extractDWARFPCLN populates each FuncRecord's sorted PC-to-line entries
// and nested DW_TAG_inlined_subroutine range tree from dw.
func extractDWARFPCLN(dw *dwarf.Data, funcs []*FuncRecord) {
	subprogName := make(map[dwarf.Offset]string)
	r1 := dw.Reader()
	for {
		e, err := r1.Next()
		if err != nil || e == nil {
			break
		}
		if e.Tag == dwarf.TagSubprogram {
			name, _ := e.Val(dwarf.AttrName).(string)
			if name == "" {
				name, _ = e.Val(dwarf.AttrLinkageName).(string)
			}
			if name != "" {
				subprogName[e.Offset] = FormatGoFuncName("", name)
			}
		}
	}

	type activeInlRange struct {
		fn  *FuncRecord
		idx int32
	}
	type activeInl struct {
		depth  int
		ranges []activeInlRange
	}
	var cuFiles []*dwarf.LineFile
	var stack []activeInl
	depth := 0

	r2 := dw.Reader()
	for {
		e, err := r2.Next()
		if err != nil || e == nil {
			break
		}
		if e.Tag == 0 {
			depth--
			for len(stack) > 0 && stack[len(stack)-1].depth >= depth {
				stack = stack[:len(stack)-1]
			}
			continue
		}
		if e.Tag == dwarf.TagCompileUnit {
			cuFiles = nil
			if lr, lerr := dw.LineReader(e); lerr == nil && lr != nil {
				cuFiles = lr.Files()
				var le dwarf.LineEntry
				for {
					if err := lr.Next(&le); err != nil {
						if err != io.EOF {
							break
						}
						break
					}
					if le.EndSequence || le.File == nil || le.Line <= 0 {
						continue
					}
					fn := findPCLNFunc(funcs, le.Address)
					if fn == nil {
						continue
					}
					fidx := fn.InternFile(le.File.Name)
					fn.Lines = append(fn.Lines, LineEntry{
						PCOff:   uint32(le.Address - fn.Addr),
						FileIdx: fidx,
						Line:    uint32(le.Line),
					})
				}
			}
		} else if e.Tag == dwarf.TagInlinedSubroutine {
			calleeName := ""
			if ao, ok := e.Val(dwarf.AttrAbstractOrigin).(dwarf.Offset); ok {
				calleeName = subprogName[ao]
			}
			if calleeName == "" {
				if n, ok := e.Val(dwarf.AttrName).(string); ok && n != "" {
					calleeName = FormatGoFuncName("", n)
				}
			}
			callFile := ""
			if cf, ok := e.Val(dwarf.AttrCallFile).(int64); ok && cf >= 0 && int(cf) < len(cuFiles) && cuFiles[cf] != nil {
				callFile = cuFiles[cf].Name
			}
			callLine := uint32(0)
			if cl, ok := e.Val(dwarf.AttrCallLine).(int64); ok && cl > 0 {
				callLine = uint32(cl)
			}

			ranges, rerr := dw.Ranges(e)
			var frame activeInl
			frame.depth = depth
			if rerr == nil && calleeName != "" {
				var parentFrame *activeInl
				if len(stack) > 0 {
					parentFrame = &stack[len(stack)-1]
				}
				for _, rng := range ranges {
					lo, hi := rng[0], rng[1]
					if hi <= lo {
						continue
					}
					fn := findPCLNFunc(funcs, lo)
					if fn == nil {
						continue
					}
					fnEnd := fn.Addr + uint64(fn.FnSize)
					if hi > fnEnd {
						hi = fnEnd
					}
					if hi <= lo {
						continue
					}
					sOff := uint32(lo - fn.Addr)
					eOff := uint32(hi - fn.Addr)
					parentIdx := int32(-1)
					if parentFrame != nil {
						firstMatch := int32(-1)
						for _, ref := range parentFrame.ranges {
							if ref.fn != fn || ref.idx < 0 || int(ref.idx) >= len(fn.InlRanges) {
								continue
							}
							if firstMatch < 0 {
								firstMatch = ref.idx
							}
							pr := fn.InlRanges[ref.idx]
							if sOff >= pr.StartOff && eOff <= pr.EndOff {
								parentIdx = ref.idx
								break
							}
						}
						if parentIdx < 0 && firstMatch >= 0 {
							parentIdx = firstMatch
						}
					}
					nameIdx := fn.InternInlName(calleeName)
					fileIdx := fn.InternFile(callFile)
					rIdx := int32(len(fn.InlRanges))
					fn.InlRanges = append(fn.InlRanges, InlinedSite{
						StartOff:    sOff,
						EndOff:      eOff,
						NameIdx:     nameIdx,
						CallFileIdx: fileIdx,
						CallLine:    callLine,
						ParentIdx:   parentIdx,
					})
					frame.ranges = append(frame.ranges, activeInlRange{fn: fn, idx: rIdx})
				}
			}
			if e.Children {
				stack = append(stack, frame)
			}
		}
		if e.Children {
			depth++
		}
	}
}
