package plan9asm

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/p9ir"
)

const builtinTextflagH = `
#define NOPROF 1
#define DUPOK 2
#define NOSPLIT 4
#define RODATA 8
#define NOPTR 16
#define WRAPPER 32
#define NEEDCTXT 64
#define LOCAL 128
#define TLSBSS 256
#define NOFRAME 512
#define REFLECTMETHOD 1024
#define TOPFRAME 2048
#define ABIWRAPPER 4096
`

const builtinFuncdataH = `
#define PCDATA_UnsafePoint 0
#define PCDATA_StackMapIndex 1
#define PCDATA_InlTreeIndex 2
#define PCDATA_ArgLiveIndex 3
#define FUNCDATA_ArgsPointerMaps 0
#define FUNCDATA_LocalsPointerMaps 1
#define FUNCDATA_InlTree 2
#define FUNCDATA_OpenCodedDeferInfo 3
#define FUNCDATA_ArgInfo 4
#define FUNCDATA_ArgLiveInfo 5
#define FUNCDATA_WrapInfo 6
#define PCDATA_UnsafePointSafe -1
#define PCDATA_UnsafePointUnsafe -2
#define PCDATA_Restart1 -3
#define PCDATA_Restart2 -4
#define PCDATA_RestartAtEntry -5
#define GO_ARGS FUNCDATA $FUNCDATA_ArgsPointerMaps, go_args_stackmap(SB)
#define GO_RESULTS_INITIALIZED PCDATA $PCDATA_StackMapIndex, $1
#define NO_LOCAL_POINTERS FUNCDATA $FUNCDATA_LocalsPointerMaps, runtime·no_pointers_stackmap(SB)
`

// Compile preprocesses, parses, and translates one or more Go Plan 9 assembly
// (.s) files into portable LLVM IR text (.ll) via github.com/xgo-dev/p9ir.
func Compile(cfg Config, files []SourceFile) (*CompiledUnit, error) {
	if cfg.Target == nil {
		return nil, diagError("", "plan9asm: missing target spec")
	}
	arch, err := p9irArchFor(cfg.Target.GOARCH)
	if err != nil {
		return nil, diagError("", err.Error())
	}

	triple := effectiveTriple(cfg.Target)
	if cfg.Target.GOARCH == "386" {
		cpu, _, _ := strings.Cut(strings.ToLower(triple), "-")
		if cpu == "x86_64" || cpu == "x86_64h" || cpu == "amd64" {
			return nil, diagError("", fmt.Sprintf("plan9asm: GOARCH=386 conflicts with 64-bit target triple %q", triple))
		}
	}
	wordSize := effectiveWordSize(cfg.Target)

	id := cfg.ID
	if id == "" {
		id = cfg.PkgPath + ".plan9asm"
		if cfg.PkgPath == "" {
			id = "plan9asm"
		}
	}

	defines := buildDefines(cfg.Target, cfg.Defines)
	readInclude := makeIncludeReader(cfg.Headers)

	resolveSym := func(raw string) string {
		sym, _, _ := CanonicalSym(cfg.PkgPath, raw)
		return sym
	}

	// Pre-convert caller-provided Go signatures keyed by canonical symbol name.
	baseSigs := make(map[string]p9ir.FuncSig, len(cfg.Sigs))
	for rawKey, fs := range cfg.Sigs {
		canon, _, _ := CanonicalSym(cfg.PkgPath, rawKey)
		baseSigs[canon] = toP9IRFuncSig(canon, fs, wordSize)
	}

	unit := &CompiledUnit{ID: id}
	for _, sf := range files {
		src := string(sf.Data)
		if strings.TrimSpace(src) == "" {
			continue
		}

		fileName := sf.Name
		if fileName == "" {
			fileName = "<asm>"
		}

		ppSrc, err := p9ir.PreprocessAssemblySource(src, p9ir.AssemblyPreprocessOptions{
			FileName:    fileName,
			Defines:     defines,
			ReadInclude: readInclude,
		})
		if err != nil {
			return nil, diagError(fileName, fmt.Sprintf("preprocess: %v", err))
		}
		if strings.TrimSpace(ppSrc) == "" {
			continue
		}

		parsed, err := p9ir.Parse(arch, ppSrc)
		if err != nil {
			// Go stdlib includes empty/comment-only .s marker files (e.g. internal/cpu/cpu.s)
			// solely to allow //go:linkname without -complete. Skip cleanly.
			if strings.Contains(err.Error(), "no TEXT directive found") {
				continue
			}
			return nil, diagError(fileName, fmt.Sprintf("parse: %v", err))
		}
		if len(parsed.Funcs) == 0 && len(parsed.Data) == 0 && len(parsed.Globl) == 0 {
			continue
		}

		// Clone signature map per file and synthesize default void signatures for
		// unannotated internal assembly helper TEXT functions.
		fileSigs := make(map[string]p9ir.FuncSig, len(baseSigs)+len(parsed.Funcs))
		for k, v := range baseSigs {
			fileSigs[k] = v
		}
		funcSyms := make([]string, 0, len(parsed.Funcs))
		for _, fn := range parsed.Funcs {
			resolved := resolveSym(fn.Sym)
			funcSyms = append(funcSyms, resolved)
			if _, ok := fileSigs[resolved]; !ok {
				// Also check unqualified short name in cfg.Sigs.
				if short, ok := shortSymbolName(cfg.PkgPath, resolved); ok {
					if fs, exists := cfg.Sigs[short]; exists {
						fileSigs[resolved] = toP9IRFuncSig(resolved, fs, wordSize)
						continue
					}
				}
				fileSigs[resolved] = p9ir.FuncSig{
					Name: resolved,
					Ret:  p9ir.Void,
				}
			}
		}

		globalSet := make(map[string]struct{}, len(parsed.Globl)+len(parsed.Data))
		for _, g := range parsed.Globl {
			globalSet[resolveSym(g.Sym)] = struct{}{}
		}
		for _, d := range parsed.Data {
			globalSet[resolveSym(d.Sym)] = struct{}{}
		}
		globalSyms := make([]string, 0, len(globalSet))
		for sym := range globalSet {
			globalSyms = append(globalSyms, sym)
		}
		slices.Sort(globalSyms)

		irText, err := p9ir.Translate(parsed, p9ir.Options{
			TargetTriple:    triple,
			ResolveSym:      resolveSym,
			Sigs:            fileSigs,
			Goarch:          cfg.Target.GOARCH,
			AnnotateSource:  cfg.AnnotateSource,
			VolatileGlobals: cfg.VolatileGlobals,
		})
		if err != nil {
			return nil, diagError(fileName, fmt.Sprintf("translate: %v", err))
		}

		cf := CompiledFile{
			Name:    fileName,
			IR:      irText,
			Hash:    hashCompiledFile(triple, cfg.PkgPath, fileName, irText),
			Funcs:   funcSyms,
			Globals: globalSyms,
		}
		unit.Files = append(unit.Files, cf)
	}

	unit.Hash = hashCompiledUnit(id, triple, cfg.PkgPath, unit.Files)
	return unit, nil
}

func diagError(file, msg string) error {
	return &Error{
		Diagnostics: []diag.Diagnostic{{
			Severity: diag.SeverityError,
			Code:     "plan9asm",
			Message:  msg,
			Span:     diag.Span{File: file},
		}},
	}
}

func buildDefines(spec *target.Spec, extra map[string]string) []string {
	// Pass an explicit empty env map so host GOAMD64/GOARM/GO386 env vars never
	// perturb reproducible cross-compilation builds.
	defs := p9ir.GoAssemblerDefinesWithEnv(spec.GOOS, spec.GOARCH, map[string]string{})
	if len(extra) == 0 {
		return defs
	}
	keys := make([]string, 0, len(extra))
	for k := range extra {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		v := strings.TrimSpace(extra[k])
		if v == "" {
			defs = append(defs, k)
		} else {
			defs = append(defs, k+"="+v)
		}
	}
	return defs
}

func makeIncludeReader(headers map[string]string) func(parent, name string) (string, []byte, error) {
	return func(parent, name string) (string, []byte, error) {
		clean := path.Clean(strings.ReplaceAll(name, `\`, "/"))
		base := path.Base(clean)
		if headers != nil {
			if body, ok := headers[name]; ok {
				return name, []byte(body), nil
			}
			if body, ok := headers[clean]; ok {
				return clean, []byte(body), nil
			}
			if body, ok := headers[base]; ok {
				return base, []byte(body), nil
			}
		}
		switch base {
		case "textflag.h":
			return "textflag.h", []byte(builtinTextflagH), nil
		case "funcdata.h":
			return "funcdata.h", []byte(builtinFuncdataH), nil
		case "go_asm.h":
			return "go_asm.h", nil, nil
		default:
			return "", nil, fmt.Errorf("header %q not found in Config.Headers", name)
		}
	}
}

func shortSymbolName(pkgPath, canon string) (string, bool) {
	if pkgPath == "" {
		return "", false
	}
	prefix := pkgPath + "."
	if strings.HasPrefix(canon, prefix) {
		return strings.TrimPrefix(canon, prefix), true
	}
	return "", false
}

func alignUp(off, align int64) int64 {
	if align <= 1 {
		return off
	}
	rem := off % align
	if rem == 0 {
		return off
	}
	return off + (align - rem)
}

func toP9IRFuncSig(name string, fs FuncSig, wordSize int64) p9ir.FuncSig {
	args := make([]p9ir.LLVMType, len(fs.Params))
	params := make([]p9ir.FrameSlot, len(fs.Params))
	var off int64
	for i, s := range fs.Params {
		sz := s.Kind.Size(wordSize)
		al := min(sz, wordSize)
		if s.HasOffset || s.Offset > 0 {
			off = s.Offset
		} else {
			off = alignUp(off, al)
		}
		lt := s.Kind.llvmType(wordSize)
		args[i] = lt
		params[i] = p9ir.FrameSlot{
			Offset: off,
			Type:   lt,
			Index:  i,
			Field:  -1,
			Name:   s.Name,
		}
		off += sz
	}

	off = alignUp(off, wordSize)
	results := make([]p9ir.FrameSlot, len(fs.Results))
	resTypes := make([]string, len(fs.Results))
	for i, s := range fs.Results {
		sz := s.Kind.Size(wordSize)
		al := min(sz, wordSize)
		if s.HasOffset || s.Offset > 0 {
			off = s.Offset
		} else {
			off = alignUp(off, al)
		}
		lt := s.Kind.llvmType(wordSize)
		resTypes[i] = string(lt)
		results[i] = p9ir.FrameSlot{
			Offset: off,
			Type:   lt,
			Index:  i,
			Field:  -1,
			Name:   s.Name,
		}
		off += sz
	}

	var ret p9ir.LLVMType
	switch len(resTypes) {
	case 0:
		ret = p9ir.Void
	case 1:
		ret = p9ir.LLVMType(resTypes[0])
	default:
		ret = p9ir.LLVMType("{ " + strings.Join(resTypes, ", ") + " }")
	}

	return p9ir.FuncSig{
		Name: name,
		Args: args,
		Ret:  ret,
		Frame: p9ir.FrameLayout{
			Params:  params,
			Results: results,
		},
	}
}

// effectiveWordSize returns the Go ABI0 stack word width (4 or 8 bytes).
// Wasm32 uses 4-byte physical pointers with 8-byte Go ABI0 stack words.
func effectiveWordSize(spec *target.Spec) int64 {
	if spec == nil {
		return 8
	}
	if ws := spec.WordSize(); ws == 4 || ws == 8 {
		return ws
	}
	goarch := strings.ToLower(strings.TrimSpace(spec.GOARCH))
	triple := strings.ToLower(strings.TrimSpace(spec.Triple))
	switch {
	case spec.IsWasm() || goarch == "wasm" || goarch == "wasm32" || goarch == "wasm64" || strings.HasPrefix(triple, "wasm"):
		return 8
	case goarch == "386" || goarch == "arm" || goarch == "riscv32" || goarch == "mips" || goarch == "mipsle" || goarch == "xtensa" || goarch == "thumb" ||
		strings.HasPrefix(triple, "i386") || strings.HasPrefix(triple, "i686") ||
		(strings.HasPrefix(triple, "arm") && !strings.HasPrefix(triple, "arm64")) ||
		strings.HasPrefix(triple, "thumb") || strings.HasPrefix(triple, "riscv32") || strings.HasPrefix(triple, "xtensa"):
		return 4
	default:
		return 8
	}
}

func effectiveTriple(spec *target.Spec) string {
	if spec == nil {
		return ""
	}
	if t := spec.EffectiveTriple(); t != "" {
		return t
	}
	return spec.GOARCH + "-unknown-" + spec.GOOS
}

func hashCompiledFile(triple, pkgPath, name, irText string) [32]byte {
	h := sha256.New()
	var buf [8]byte
	writeStr := func(s string) {
		binary.LittleEndian.PutUint64(buf[:], uint64(len(s)))
		h.Write(buf[:])
		h.Write([]byte(s))
	}
	h.Write([]byte("llgo-plan9asm-p9ir-v1\x00"))
	writeStr(triple)
	writeStr(pkgPath)
	writeStr(name)
	writeStr(irText)
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func hashCompiledUnit(id, triple, pkgPath string, files []CompiledFile) [32]byte {
	h := sha256.New()
	var buf [8]byte
	writeStr := func(s string) {
		binary.LittleEndian.PutUint64(buf[:], uint64(len(s)))
		h.Write(buf[:])
		h.Write([]byte(s))
	}
	h.Write([]byte("llgo-plan9asm-unit-v1\x00"))
	writeStr(id)
	writeStr(triple)
	writeStr(pkgPath)
	binary.LittleEndian.PutUint64(buf[:], uint64(len(files)))
	h.Write(buf[:])
	for i := range files {
		h.Write(files[i].Hash[:])
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}
