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
` + "#define NO_LOCAL_POINTERS FUNCDATA $FUNCDATA_LocalsPointerMaps, runtime\u00b7no_pointers_stackmap(SB)\n"

const builtinAsmAMD64H = `
#ifdef GOAMD64_v2
#define hasPOPCNT
#define hasSSE42
#endif
#ifdef GOAMD64_v3
#define hasAVX
#define hasAVX2
#define hasPOPCNT
#define hasSSE42
#endif
#ifdef GOAMD64_v4
#define hasAVX
#define hasAVX2
#define hasAVX512F
#define hasAVX512BW
#define hasAVX512VL
#define hasPOPCNT
#define hasSSE42
#endif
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
		if cfg.SymAliases != nil {
			trim := strings.TrimSpace(raw)
			if alias, ok := cfg.SymAliases[trim]; ok && alias != "" {
				return alias
			}
		}
		sym, _, _ := CanonicalSym(cfg.PkgPath, raw)
		if cfg.SymAliases != nil {
			if alias, ok := cfg.SymAliases[sym]; ok && alias != "" {
				return alias
			}
		}
		return sym
	}
	aliasedTargets := make(map[string]bool, len(cfg.SymAliases))
	for _, target := range cfg.SymAliases {
		if target != "" {
			aliasedTargets[target] = true
		}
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

		inlineIntraFileHelpers(parsed, cfg.PkgPath, resolveSym, baseSigs, cfg.Sigs)

		// Build per-file signature map strictly for functions defined in this
		// assembly file (plus any canonical pkg.sym call targets), avoiding
		// spurious duplicate declares for unrelated bodyless Go funcs like
		// `crypto/x509/internal/macos.syscall`.
		fileSigs := make(map[string]p9ir.FuncSig, len(parsed.Funcs))
		funcSyms := make([]string, 0, len(parsed.Funcs))
		for _, fn := range parsed.Funcs {
			resolved := resolveSym(fn.Sym)
			funcSyms = append(funcSyms, resolved)
			if fs, ok := baseSigs[resolved]; ok {
				fileSigs[resolved] = fs
				continue
			}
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
		for _, fn := range parsed.Funcs {
			callerSym := resolveSym(fn.Sym)
			callerSig, hasCallerSig := fileSigs[callerSym]
			for _, ins := range fn.Instrs {
				isTailJmp := strings.EqualFold(string(ins.Op), "JMP")
				for _, op := range ins.Args {
					if op.Kind == p9ir.OpSym && op.Sym != "" {
						sym := strings.TrimSuffix(op.Sym, "(SB)")
						resolved := resolveSym(sym)
						if aliasedTargets[resolved] {
							continue
						}
						if _, ok := fileSigs[resolved]; !ok {
							if fs, exists := baseSigs[resolved]; exists {
								fileSigs[resolved] = fs
							} else if isTailJmp && hasCallerSig {
								targetSig := callerSig
								targetSig.Name = resolved
								fileSigs[resolved] = targetSig
							}
						}
					}
				}
			}
		}

		var dynTrampolines map[string]string
		if len(aliasedTargets) > 0 {
			dynTrampolines = collectDynamicTrampolines(arch, parsed, resolveSym, fileSigs, aliasedTargets)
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

		var irText string
		if isReflectMakeFuncFile(cfg.PkgPath, funcSyms) {
			irText = emitReflectMakeFuncIR(triple, cfg.Target, funcSyms)
		} else if isWasmBytealgIndexByteFile(cfg.PkgPath, cfg.Target, funcSyms) {
			irText = emitWasmBytealgIndexByteIR(triple, cfg.Target, funcSyms)
		} else {
			hasLinuxRawVfork := stripLinuxRawVforkSyscall(cfg.PkgPath, cfg.Target, parsed, resolveSym)
			if hasLinuxRawVfork {
				delete(fileSigs, "syscall.rawVforkSyscall")
			}
			if len(parsed.Funcs) > 0 || len(parsed.Data) > 0 || len(parsed.Globl) > 0 {
				needsVPerm2Fix := parsedUsesAMD64VPerm2X128(arch, parsed)
				irText, err = p9ir.Translate(parsed, p9ir.Options{
					TargetTriple:    triple,
					ResolveSym:      resolveSym,
					Sigs:            fileSigs,
					Goarch:          cfg.Target.GOARCH,
					AnnotateSource:  cfg.AnnotateSource || needsVPerm2Fix,
					VolatileGlobals: cfg.VolatileGlobals,
				})
				if err != nil {
					return nil, diagError(fileName, fmt.Sprintf("translate: %v", err))
				}
				if needsVPerm2Fix {
					irText = fixAMD64VPerm2X128IR(irText, cfg.AnnotateSource)
				}
			}
			if hasLinuxRawVfork {
				irText = appendLinuxRawVforkSyscallIR(irText, triple, cfg.Target.GOARCH)
			}
		}
		if len(dynTrampolines) > 0 {
			irText = widenDynamicTrampolines(irText, dynTrampolines, cfg.Target.GOARCH)
		}
		if cfg.Target.GOARCH == "arm64" {
			irText = preserveARM64SHA256StateCopies(irText)
		}
		irText = weakenCrossPackageDefs(irText, cfg.PkgPath)
		irText = ensureExternalCallDecls(irText)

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
		case "asm_amd64.h":
			return "asm_amd64.h", []byte(builtinAsmAMD64H), nil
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
	case spec.IsWasm():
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
	h.Write([]byte("llgo-plan9asm-p9ir-v3\x00"))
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

// collectDynamicTrampolines scans parsed Plan 9 functions for 0-body tail-jump
// trampolines targeting //go:cgo_import_dynamic libc symbols (e.g. Darwin
// syscall's `TEXT "".libc_fcntl_trampoline(SB),NOSPLIT,$0-0; JMP libc_fcntl(SB)`).
// Matching on the parsed Plan 9 AST avoids depending on whether p9ir emits
// virtual-register allocas before the direct call.
func collectDynamicTrampolines(
	arch p9ir.Arch,
	parsed *p9ir.File,
	resolveSym func(string) string,
	fileSigs map[string]p9ir.FuncSig,
	aliasedTargets map[string]bool,
) map[string]string {
	var out map[string]string
	for _, fn := range parsed.Funcs {
		resolvedSym := resolveSym(fn.Sym)
		if fs, ok := fileSigs[resolvedSym]; ok && (len(fs.Args) != 0 || fs.Ret != p9ir.Void) {
			continue
		}
		var target string
		nonEmpty := 0
		valid := true
		for _, ins := range fn.Instrs {
			op := strings.ToUpper(strings.TrimSpace(string(ins.Op)))
			if isPlan9DirectiveOrNop(op) {
				continue
			}
			nonEmpty++
			if nonEmpty > 1 {
				valid = false
				break
			}
			rawTarget, ok := tailJmpSBTarget(arch, ins)
			if !ok {
				valid = false
				break
			}
			resolved := resolveSym(rawTarget)
			if !aliasedTargets[resolved] {
				valid = false
				break
			}
			target = resolved
		}
		if valid && nonEmpty == 1 && target != "" {
			if out == nil {
				out = make(map[string]string)
			}
			out[resolveSym(fn.Sym)] = target
		}
	}
	return out
}

// widenDynamicTrampolines rewrites 0-arg void Plan 9 tail-jump trampolines
// targeting //go:cgo_import_dynamic libc symbols into register- and
// stack-slot-preserving `musttail` forwarders so LLVM compiles them to a single
// branch instruction (`b _fcntl` / `jmp _fcntl`) at both -O0 and -O2 without
// clobbering C register args, Apple arm64 variadic stack args (0(SP)), or
// return registers.
func widenDynamicTrampolines(irText string, dynTrampolines map[string]string, goarch string) string {
	nArgs := 6
	if goarch == "arm64" {
		// 8 register args (x0..x7) + 1 stack slot (0(SP)) for Apple arm64
		// variadic libc calls (fcntl/open/openat/ioctl) via darwinRawCall9.
		nArgs = 9
	}
	paramDefs := make([]string, nArgs)
	paramUses := make([]string, nArgs)
	for i := range nArgs {
		paramDefs[i] = fmt.Sprintf("i64 %%a%d", i)
		paramUses[i] = fmt.Sprintf("i64 %%a%d", i)
	}
	sigParams := strings.Join(paramDefs, ", ")
	callArgs := strings.Join(paramUses, ", ")

	widenedTargets := make(map[string]bool, len(dynTrampolines))
	lines := strings.Split(irText, "\n")
	var out []string
	changed := false
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if strings.HasPrefix(line, "define void @") && strings.Contains(line, "()") && strings.HasSuffix(strings.TrimSpace(line), "{") {
			if sym, _, ok := parseLLVMFuncSymAfterAt(line); ok {
				if target, isTramp := dynTrampolines[sym]; isTramp {
					end := i + 1
					for end < len(lines) && strings.TrimSpace(lines[end]) != "}" {
						end++
					}
					if end < len(lines) {
						out = append(out,
							fmt.Sprintf("define i64 @\"%s\"(%s) {", sym, sigParams),
							"entry:",
							fmt.Sprintf("  %%r = musttail call i64 @\"%s\"(%s)", target, callArgs),
							"  ret i64 %r",
							"}",
						)
						widenedTargets[target] = true
						i = end
						changed = true
						continue
					}
				}
			}
		}
		out = append(out, line)
	}
	if !changed {
		return irText
	}
	// Drop any stale 0-arg `declare void @"<target>"()` emitted by p9ir so
	// ensureExternalCallDecls generates the matching widened declaration.
	filtered := out[:0]
	for _, line := range out {
		s := strings.TrimSpace(line)
		if strings.HasPrefix(s, "declare void @") && strings.HasSuffix(s, "()") {
			if sym, _, ok := parseLLVMFuncSymAfterAt(s); ok && widenedTargets[sym] {
				continue
			}
		}
		filtered = append(filtered, line)
	}
	return strings.Join(filtered, "\n")
}

// weakenCrossPackageDefs marks Plan 9 assembly `define` functions whose
// canonical symbol belongs to a different package (e.g. internal/bytealg's
// `TEXT runtime.memequal(SB)`) as LLVM `weak` so an explicit runtime
// implementation links without duplicate-symbol conflicts while non-overlapping
// cross-package asm helpers remain resolvable.
func weakenCrossPackageDefs(irText, pkgPath string) string {
	if pkgPath == "" {
		return irText
	}
	prefix := pkgPath + "."
	lines := strings.Split(irText, "\n")
	changed := false
	for i, line := range lines {
		if !strings.HasPrefix(line, "define ") || strings.HasPrefix(line, "define weak ") ||
			strings.HasPrefix(line, "define internal ") || strings.HasPrefix(line, "define private ") ||
			strings.HasPrefix(line, "define linkonce_odr ") {
			continue
		}
		if sym, _, ok := parseLLVMFuncSymAfterAt(line); ok && strings.Contains(sym, ".") && !strings.HasPrefix(sym, prefix) {
			lines[i] = "define weak " + line[len("define "):]
			changed = true
		}
	}
	if !changed {
		return irText
	}
	return strings.Join(lines, "\n")
}

// ensureExternalCallDecls appends LLVM `declare` prototypes for external
// direct call targets emitted by p9ir (e.g., Plan 9 tail-jumps from
// sync/atomic/asm.s into internal/runtime/atomic.*) that were neither defined
// nor declared in the translated .ll module.
func ensureExternalCallDecls(irText string) string {
	lines := strings.Split(irText, "\n")
	declared := make(map[string]bool)
	for _, line := range lines {
		s := strings.TrimSpace(line)
		if !strings.HasPrefix(s, "define ") && !strings.HasPrefix(s, "declare ") {
			continue
		}
		if sym, _, ok := parseLLVMFuncSymAfterAt(s); ok {
			declared[sym] = true
		}
	}

	type declSpec struct {
		sym   string
		retTy string
		args  string
	}
	needed := make(map[string]declSpec)
	for _, line := range lines {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, ";") || strings.HasPrefix(s, "define ") || strings.HasPrefix(s, "declare ") {
			continue
		}
		retTy, sym, rawArgs, ok := parseLLVMDirectCall(s)
		if !ok || sym == "" || declared[sym] {
			continue
		}
		if _, exists := needed[sym]; !exists {
			needed[sym] = declSpec{
				sym:   sym,
				retTy: retTy,
				args:  extractLLVMParamTypes(rawArgs),
			}
		}
	}
	if len(needed) == 0 {
		return irText
	}
	syms := make([]string, 0, len(needed))
	for sym := range needed {
		syms = append(syms, sym)
	}
	slices.Sort(syms)

	var sb strings.Builder
	sb.Grow(len(irText) + len(syms)*64)
	sb.WriteString(irText)
	if !strings.HasSuffix(irText, "\n") {
		sb.WriteByte('\n')
	}
	for _, sym := range syms {
		d := needed[sym]
		sb.WriteString("declare ")
		sb.WriteString(d.retTy)
		sb.WriteString(" @\"")
		sb.WriteString(d.sym)
		sb.WriteString("\"(")
		sb.WriteString(d.args)
		sb.WriteString(")\n")
	}
	return sb.String()
}
