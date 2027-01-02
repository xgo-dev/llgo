// Package plan9asm is the Stage 7 adapter translating unmodified Go / Plan 9
// assembly (.s) files into portable LLVM IR text (.ll) via the pure-Go
// github.com/xgo-dev/p9ir library (zero CGo, zero LLVM C/C++ bindings).
//
// Each non-empty .s source file is preprocessed against deterministic virtual
// headers (textflag.h, funcdata.h, go_asm.h, plus Config.Headers), parsed, and
// translated independently so file-local `<>` symbols never collide across
// sibling files. Stage 7 backends implementing backend.IRCompiler compile each
// CompiledFile.IR directly to native object code (.o) or LTO bitcode (.bc).
package plan9asm

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/p9ir"
)

// ABI identifies the calling convention suffix on a Plan 9 TEXT symbol.
type ABI uint8

const (
	ABIDefault ABI = iota
	ABI0
	ABIInternal
)

func (a ABI) String() string {
	switch a {
	case ABI0:
		return "ABI0"
	case ABIInternal:
		return "ABIInternal"
	default:
		return "default"
	}
}

// SlotKind identifies the physical scalar or pointer kind of a Go ABI0 slot.
type SlotKind uint8

const (
	SlotI8 SlotKind = iota + 1
	SlotI16
	SlotI32
	SlotI64
	SlotF32
	SlotF64
	SlotPtr
	SlotUintptr
)

// Size returns the byte width of k on a target with Go stack word width wordSize.
func (k SlotKind) Size(wordSize int64) int64 {
	switch k {
	case SlotI8:
		return 1
	case SlotI16:
		return 2
	case SlotI32, SlotF32:
		return 4
	case SlotI64, SlotF64:
		return 8
	default:
		return wordSize
	}
}

func (k SlotKind) llvmType(wordSize int64) p9ir.LLVMType {
	switch k {
	case SlotI8:
		return p9ir.I8
	case SlotI16:
		return p9ir.I16
	case SlotI32:
		return p9ir.I32
	case SlotI64:
		return p9ir.I64
	case SlotF32:
		return p9ir.LLVMType("float")
	case SlotF64:
		return p9ir.LLVMType("double")
	case SlotPtr:
		return p9ir.Ptr
	case SlotUintptr:
		if wordSize == 4 {
			return p9ir.I32
		}
		return p9ir.I64
	default:
		if wordSize == 4 {
			return p9ir.I32
		}
		return p9ir.I64
	}
}

// Slot describes one flattened scalar or pointer parameter/result slot in a Go
// function signature (aggregates like slices/strings are flattened into
// consecutive slots matching Go ABI0 frame layout).
type Slot struct {
	Name      string
	Kind      SlotKind
	Offset    int64 // Explicit FP byte offset when HasOffset is true or Offset > 0
	HasOffset bool
}

// FuncSig supplies Go ABI0 signature metadata for a Plan 9 TEXT symbol.
type FuncSig struct {
	Params  []Slot
	Results []Slot
	ABI     ABI
}

// SourceFile represents one named Plan 9 assembly source unit in memory.
type SourceFile struct {
	Name string
	Data []byte
}

// Config configures Stage 7 Plan 9 assembly preprocessing and p9ir translation.
type Config struct {
	PkgPath         string
	Target          *target.Spec
	ID              string
	Defines         map[string]string
	Headers         map[string]string
	Sigs            map[string]FuncSig
	SymAliases      map[string]string // Local asm symbol -> external link symbol (e.g. //go:cgo_import_dynamic)
	LiveSyms        map[string]bool   // Optional live asm symbol filter for demand-driven stubs (nil keeps all)
	VolatileGlobals map[string]bool
	AnnotateSource  bool
}

// CompiledFile holds the p9ir-translated LLVM IR text (.ll) for one .s file.
type CompiledFile struct {
	Name    string
	IR      string
	Hash    [32]byte
	Funcs   []string
	Globals []string
}

// CompiledUnit holds the Stage 7 Plan 9 assembly translation output for a
// package. Empty/comment-only marker .s files are omitted from Files.
type CompiledUnit struct {
	ID    string
	Files []CompiledFile
	Hash  [32]byte
}

// Error bundles structured diagnostics produced by Compile.
type Error struct {
	Diagnostics []diag.Diagnostic
}

func (e *Error) Error() string {
	if e == nil || len(e.Diagnostics) == 0 {
		return "plan9asm: unknown error"
	}
	var b strings.Builder
	for i, d := range e.Diagnostics {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(d.Error())
	}
	return b.String()
}

// ArchSupported reports whether github.com/xgo-dev/p9ir supports translating
// Plan 9 assembly for the given GOARCH.
func ArchSupported(goarch string) bool {
	_, err := p9irArchFor(goarch)
	return err == nil
}

func p9irArchFor(goarch string) (p9ir.Arch, error) {
	switch goarch {
	case "amd64", "386":
		// p9ir uses ArchAMD64 as the shared x86 parser family; 32-bit x86
		// lowering is selected via p9ir.Options{Goarch: "386"}.
		return p9ir.ArchAMD64, nil
	case "arm":
		return p9ir.ArchARM, nil
	case "arm64":
		return p9ir.ArchARM64, nil
	case "wasm":
		return p9ir.ArchWASM, nil
	default:
		return "", fmt.Errorf("plan9asm: unsupported GOARCH %q", goarch)
	}
}

// CanonicalSym resolves a raw Plan 9 symbol name (Unicode middle dot U+00B7,
// division slash U+2215, file-local <> suffix, and <ABI0>/<ABIInternal>
// suffixes) into a canonical Go/LLVM symbol name.
func CanonicalSym(pkgPath, rawSym string) (sym string, abi ABI, fileLocal bool) {
	s := strings.TrimSpace(rawSym)
	switch {
	case strings.HasSuffix(s, "<ABIInternal>"):
		abi, s = ABIInternal, strings.TrimSuffix(s, "<ABIInternal>")
	case strings.HasSuffix(s, "<ABI0>"):
		abi, s = ABI0, strings.TrimSuffix(s, "<ABI0>")
	}
	if strings.HasSuffix(s, "<>") {
		fileLocal, s = true, strings.TrimSuffix(s, "<>")
	}
	s = strings.ReplaceAll(s, "\u2215", "/")

	const midDot = "\u00b7"
	switch {
	case strings.HasPrefix(s, midDot):
		name := strings.ReplaceAll(strings.TrimPrefix(s, midDot), midDot, ".")
		if pkgPath != "" {
			s = pkgPath + "." + name
		} else {
			s = name
		}
	case strings.HasPrefix(s, `""`+midDot):
		name := strings.ReplaceAll(strings.TrimPrefix(s, `""`+midDot), midDot, ".")
		if pkgPath != "" {
			s = pkgPath + "." + name
		} else {
			s = name
		}
	case strings.Contains(s, midDot):
		s = strings.ReplaceAll(s, midDot, ".")
	case strings.HasPrefix(s, `"".`):
		name := strings.TrimPrefix(s, `"".`)
		if pkgPath != "" {
			s = pkgPath + "." + name
		} else {
			s = name
		}
	}
	return s, abi, fileLocal
}

// ExtractSymRefs scans a package's Plan 9 assembly (.s) sources and returns
// the sorted, deduplicated list of external canonical Go/runtime symbols
// referenced via `(SB)` operands (excluding file-local `<>` symbols, symbols
// defined via TEXT/GLOBL/DATA in the same assembly files, and FUNCDATA/PCDATA
// metadata directives). Stage 2 populates RawSummary.Reach.AsmRefs with these
// symbols so Stage 3 IPA never prunes Go functions or globals referenced only
// from sibling assembly (such as atomic_amd64.s tail-jumping to Load64/Load).
func ExtractSymRefs(pkgPath string, sources []SourceFile, symAliases map[string]string) []string {
	if len(sources) == 0 {
		return nil
	}
	defined := make(map[string]bool)
	refs := make(map[string]bool)

	record := func(dst map[string]bool, raw string) {
		raw = strings.TrimLeft(strings.TrimSpace(raw), "$*")
		if idx := strings.IndexAny(raw, "+-"); idx >= 0 {
			raw = raw[:idx]
		}
		if raw == "" {
			return
		}
		sym, _, fileLocal := CanonicalSym(pkgPath, raw)
		if fileLocal || sym == "" {
			return
		}
		if symAliases != nil {
			if alias, ok := symAliases[sym]; ok && alias != "" {
				sym = alias
			}
		}
		dst[sym] = true
	}

	scanSB := func(s string, onSym func(raw string)) {
		for off := 0; off < len(s); {
			idx := strings.Index(s[off:], "(SB)")
			if idx < 0 {
				return
			}
			pos := off + idx
			start := pos
			for start > 0 {
				r, size := utf8.DecodeLastRuneInString(s[:start])
				if !isPlan9SymRune(r) {
					break
				}
				start -= size
			}
			if start < pos {
				onSym(s[start:pos])
			}
			off = pos + 4
		}
	}

	for _, sf := range sources {
		cleaned := stripPlan9Comments(string(sf.Data))
		for _, line := range strings.Split(cleaned, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				continue
			}
			if strings.HasPrefix(trimmed, "#") {
				if rest, ok := strings.CutPrefix(trimmed, "#define"); ok && len(rest) > 0 && (rest[0] == ' ' || rest[0] == '\t') {
					scanSB(rest, func(raw string) { record(refs, raw) })
				}
				continue
			}
			for _, stmt := range splitPlan9Stmts(trimmed) {
				stmt = strings.TrimSpace(stmt)
				if stmt == "" {
					continue
				}
				// Strip leading label(s) like `loop: JMP "".foo(SB)`.
				for {
					colon := strings.IndexByte(stmt, ':')
					if colon <= 0 {
						break
					}
					prefix := strings.TrimSpace(stmt[:colon])
					if strings.ContainsAny(prefix, " \t,()") {
						break
					}
					stmt = strings.TrimSpace(stmt[colon+1:])
				}
				fields := strings.Fields(stmt)
				if len(fields) == 0 {
					continue
				}
				op := fields[0]
				rest := strings.TrimSpace(stmt[len(op):])
				switch op {
				case "FUNCDATA", "PCDATA":
					continue
				case "TEXT", "GLOBL":
					first := true
					scanSB(rest, func(raw string) {
						if first {
							first = false
							record(defined, raw)
						}
					})
				case "DATA":
					lhs, rhs, hasComma := strings.Cut(rest, ",")
					first := true
					scanSB(lhs, func(raw string) {
						if first {
							first = false
							record(defined, raw)
						}
					})
					if hasComma {
						scanSB(rhs, func(raw string) { record(refs, raw) })
					}
				default:
					scanSB(rest, func(raw string) { record(refs, raw) })
				}
			}
		}
	}

	if pkgPath == "reflect" && (defined["reflect.makeFuncStub"] || defined["reflect.methodValueCall"]) {
		refs["runtime.rtReflectMakeFuncCall"] = true
	}

	out := make([]string, 0, len(refs))
	for sym := range refs {
		if !defined[sym] {
			out = append(out, sym)
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return out
}

func isPlan9SymRune(r rune) bool {
	if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
		return true
	}
	switch r {
	case '_', '.', '"', '/', '$', '*', '+', '-', '<', '>', '\u00b7', '\u2215':
		return true
	}
	return false
}

func stripPlan9Comments(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	inStr := false
	for i := 0; i < len(src); {
		ch := src[i]
		if inStr {
			b.WriteByte(ch)
			if ch == '\\' && i+1 < len(src) {
				b.WriteByte(src[i+1])
				i += 2
				continue
			}
			if ch == '"' {
				inStr = false
			}
			i++
			continue
		}
		if ch == '"' {
			inStr = true
			b.WriteByte(ch)
			i++
			continue
		}
		if ch == '/' && i+1 < len(src) && src[i+1] == '/' {
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		}
		if ch == '/' && i+1 < len(src) && src[i+1] == '*' {
			i += 2
			for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
				if src[i] == '\n' {
					b.WriteByte('\n')
				}
				i++
			}
			if i+1 < len(src) {
				i += 2
			} else {
				i = len(src)
			}
			continue
		}
		b.WriteByte(ch)
		i++
	}
	return b.String()
}

func splitPlan9Stmts(line string) []string {
	if !strings.ContainsRune(line, ';') {
		return []string{line}
	}
	var out []string
	inStr := false
	start := 0
	for i := 0; i < len(line); i++ {
		if line[i] == '"' && (i == 0 || line[i-1] != '\\') {
			inStr = !inStr
		} else if line[i] == ';' && !inStr {
			out = append(out, line[start:i])
			start = i + 1
		}
	}
	out = append(out, line[start:])
	return out
}
