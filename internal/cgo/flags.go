// Package cgo implements Stage 1.5 Direct C-ABI rewriting, #cgo flag
// resolution, C preamble/reference analysis, //export header generation,
// and cmd/cgo -binding frontend support without invoking CGo or LLVM.
package cgo

import (
	"bytes"
	"context"
	"fmt"
	"go/ast"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

// Mode classifies how a package uses CGo so flag-only packages bypass external
// cgo subprocesses completely.
type Mode uint8

const (
	// ModeNone indicates no import "C" or //export usage in the package.
	ModeNone Mode = iota
	// ModeFlagOnly indicates import "C" with only #cgo flags or Darwin framework
	// extraction and zero C.<ident> references, C preamble code, or //export.
	ModeFlagOnly
	// ModeFull indicates C.<ident> references, C preamble code, or //export.
	ModeFull
)

func (m Mode) String() string {
	switch m {
	case ModeNone:
		return "none"
	case ModeFlagOnly:
		return "flag-only"
	case ModeFull:
		return "full"
	default:
		return "unknown"
	}
}

// ClassifyFile determines the CGo mode for one parsed Go file.
func ClassifyFile(pf *parser.ParsedFile) Mode {
	if pf == nil {
		return ModeNone
	}
	hasLDFlag := false
	if pf.Directives != nil {
		for _, d := range pf.Directives.All() {
			if d.Kind == directive.KindGoExport {
				return ModeFull
			}
			if d.Kind == directive.KindGoCgoLDFlag {
				hasLDFlag = true
			}
		}
	}
	if !pf.HasCgo() {
		if hasLDFlag {
			return ModeFlagOnly
		}
		return ModeNone
	}
	if pf.IsFlagOnlyCgo() {
		return ModeFlagOnly
	}
	return ModeFull
}

// Classify inspects all parsed files in a package and returns the aggregate Mode.
func Classify(files []*parser.ParsedFile) Mode {
	mode := ModeNone
	for _, pf := range files {
		if fm := ClassifyFile(pf); fm > mode {
			mode = fm
			if mode == ModeFull {
				return ModeFull
			}
		}
	}
	return mode
}

// CommandRunner abstracts external tool execution (pkg-config, llvm-config,
// clang, cmd/cgo) so tests stay deterministic without subprocesses.
type CommandRunner interface {
	Run(ctx context.Context, dir string, env []string, name string, args ...string) (stdout, stderr []byte, err error)
}

// ExecCommandRunner executes external tools directly via os/exec (never /bin/sh).
type ExecCommandRunner struct{}

func (ExecCommandRunner) Run(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, []byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	if len(env) > 0 {
		cmd.Env = env
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

// FlagToolResolver resolves external #cgo pkg-config and llvm-config queries.
type FlagToolResolver interface {
	PkgConfig(ctx context.Context, args []string) ([]string, error)
	LLVMConfig(ctx context.Context, args []string) ([]string, error)
}

// ExecFlagResolver implements FlagToolResolver using direct exec calls,
// honoring NativeToolchain.LLVMConfig, LLGO_LLVM_CONFIG, LLVM_CONFIG, and PATH.
type ExecFlagResolver struct {
	Native       *toolchain.NativeToolchain
	PkgConfigBin string
	Runner       CommandRunner
	Dir          string
	Env          []string
}

func (r *ExecFlagResolver) runWords(ctx context.Context, bin string, args []string) ([]string, error) {
	var runner CommandRunner = ExecCommandRunner{}
	var dir string
	var env []string
	if r != nil {
		if r.Runner != nil {
			runner = r.Runner
		}
		dir, env = r.Dir, r.Env
	}
	stdout, stderr, err := runner.Run(ctx, dir, env, bin, args...)
	if err != nil {
		msg := strings.TrimSpace(string(stderr))
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("%s %s: %s", bin, strings.Join(args, " "), msg)
	}
	return splitShellWords(string(stdout))
}

func (r *ExecFlagResolver) PkgConfig(ctx context.Context, args []string) ([]string, error) {
	bin := "pkg-config"
	if r != nil && strings.TrimSpace(r.PkgConfigBin) != "" {
		bin = strings.TrimSpace(r.PkgConfigBin)
	} else if envBin := strings.TrimSpace(os.Getenv("PKG_CONFIG")); envBin != "" {
		bin = envBin
	}
	return r.runWords(ctx, bin, args)
}

func (r *ExecFlagResolver) LLVMConfig(ctx context.Context, args []string) ([]string, error) {
	bin := "llvm-config"
	if r != nil && r.Native != nil && strings.TrimSpace(r.Native.LLVMConfig) != "" {
		bin = strings.TrimSpace(r.Native.LLVMConfig)
	} else {
		for _, k := range []string{"LLGO_LLVM_CONFIG", "LLVM_CONFIG"} {
			if v := strings.TrimSpace(os.Getenv(k)); v != "" {
				bin = v
				break
			}
		}
	}
	return r.runWords(ctx, bin, args)
}

// FlagOptions configures package-wide #cgo flag aggregation and sanitization.
type FlagOptions struct {
	PkgDir           string
	Target           *target.Spec
	Native           *toolchain.NativeToolchain
	Resolver         FlagToolResolver
	Fset             *token.FileSet
	AllowUnsafeFlags bool
}

// ResolvedFlags holds deterministically resolved, sanitized, deduplicated
// compiler/linker flags and function annotations for one package.
type ResolvedFlags struct {
	Mode             Mode
	CFLAGS           []string
	CPPFLAGS         []string
	CXXFLAGS         []string
	FFLAGS           []string
	LDFLAGS          []string
	DarwinFrameworks []string
	NoEscape         map[string]bool
	NoCallback       map[string]bool
}

func (f *ResolvedFlags) IsNoEscape(fn string) bool   { return f != nil && f.NoEscape[fn] }
func (f *ResolvedFlags) IsNoCallback(fn string) bool { return f != nil && f.NoCallback[fn] }

// ResolveFlags aggregates, expands (${SRCDIR}, pkg-config, llvm-config),
// sanitizes, and deterministically deduplicates all #cgo flags across files.
func ResolveFlags(ctx context.Context, files []*parser.ParsedFile, opts FlagOptions) (*ResolvedFlags, []diag.Diagnostic) {
	res := &ResolvedFlags{
		Mode:       Classify(files),
		NoEscape:   make(map[string]bool),
		NoCallback: make(map[string]bool),
	}
	if len(files) == 0 {
		return res, nil
	}

	resolver := opts.Resolver
	if resolver == nil {
		resolver = &ExecFlagResolver{Native: opts.Native, Dir: opts.PkgDir}
	}

	srcDir := "."
	if strings.TrimSpace(opts.PkgDir) != "" {
		srcDir = filepath.Clean(opts.PkgDir)
	}
	if strings.ContainsAny(srcDir, "\x00\r\n") {
		return res, []diag.Diagnostic{{
			Code:     "LLGO0150",
			Severity: diag.SeverityError,
			Message:  fmt.Sprintf("invalid package directory %q for ${SRCDIR} expansion", srcDir),
		}}
	}

	var bag diag.Bag
	isWin := opts.Target != nil && opts.Target.IsWindows()
	isDarwin := opts.Target != nil && opts.Target.IsDarwin()
	var rawC, rawCPP, rawCXX, rawF, rawLD, rawPC, rawFW []string

	expandList := func(file, kind string, in []string, dst *[]string) {
		for _, tok := range in {
			if expr, ok := unwrapPkgConfigExpansion(tok); ok {
				args, err := splitShellWords(expr)
				if err != nil || len(args) == 0 {
					bag.Add(diag.Diagnostic{
						Code: "LLGO0152", Severity: diag.SeverityError,
						Span:    diag.Span{File: file, Line: 1},
						Message: fmt.Sprintf("invalid ${pkg-config ...} expansion %q in #cgo %s", tok, kind),
					})
					continue
				}
				expanded, err := resolver.PkgConfig(ctx, args)
				if err != nil {
					bag.Add(diag.Diagnostic{
						Code: "LLGO0152", Severity: diag.SeverityError,
						Span:    diag.Span{File: file, Line: 1},
						Message: fmt.Sprintf("#cgo %s pkg-config failed: %v", kind, err),
					})
					continue
				}
				for _, e := range expanded {
					*dst = append(*dst, strings.ReplaceAll(e, "${SRCDIR}", srcDir))
				}
				continue
			}
			*dst = append(*dst, strings.ReplaceAll(tok, "${SRCDIR}", srcDir))
		}
	}

	for _, pf := range sortedParsedFiles(files) {
		if pf == nil || pf.Directives == nil {
			continue
		}
		if cf := pf.Directives.CgoFlags(); cf != nil {
			expandList(pf.Filename, "CFLAGS", cf.CFLAGS, &rawC)
			expandList(pf.Filename, "CPPFLAGS", cf.CPPFLAGS, &rawCPP)
			expandList(pf.Filename, "CXXFLAGS", cf.CXXFLAGS, &rawCXX)
			expandList(pf.Filename, "FFLAGS", cf.FFLAGS, &rawF)
			expandList(pf.Filename, "LDFLAGS", cf.LDFLAGS, &rawLD)
			rawPC = append(rawPC, cf.PkgConfig...)
			rawFW = append(rawFW, cf.DarwinFramework...)

			noEsc, noCb := extractPreambleFuncAnnotations(pf.AST)
			for _, fn := range noEsc {
				if cf.IsNoEscape(fn) {
					res.NoEscape[fn] = true
				}
			}
			for _, fn := range noCb {
				if cf.IsNoCallback(fn) {
					res.NoCallback[fn] = true
				}
			}
			for _, req := range cf.LLVMConfigCalls {
				span := spanFromTokenPos(opts.Fset, pf.Filename, req.Pos)
				resolveLLVMConfigReq(ctx, resolver, req, isWin, span, &rawC, &rawCPP, &rawCXX, &rawF, &rawLD, &bag)
			}
		}
		for _, d := range pf.Directives.All() {
			if d.Kind == directive.KindGoCgoLDFlag {
				for _, tok := range d.Patterns {
					rawLD = append(rawLD, strings.ReplaceAll(tok, "${SRCDIR}", srcDir))
				}
			}
		}
	}

	if len(rawPC) > 0 {
		resolvePkgConfigList(ctx, resolver, rawPC, srcDir, &rawC, &rawLD, &bag)
	}
	res.DarwinFrameworks = dedupSingleTokens(rawFW)
	if isDarwin {
		for _, fw := range res.DarwinFrameworks {
			rawLD = append(rawLD, "-framework", fw)
		}
	}

	res.CFLAGS = finalizeFlagList("CFLAGS", rawC, false, opts.AllowUnsafeFlags, &bag)
	res.CPPFLAGS = finalizeFlagList("CPPFLAGS", rawCPP, false, opts.AllowUnsafeFlags, &bag)
	res.CXXFLAGS = finalizeFlagList("CXXFLAGS", rawCXX, false, opts.AllowUnsafeFlags, &bag)
	res.FFLAGS = finalizeFlagList("FFLAGS", rawF, false, opts.AllowUnsafeFlags, &bag)
	res.LDFLAGS = finalizeFlagList("LDFLAGS", rawLD, true, opts.AllowUnsafeFlags, &bag)
	return res, bag.All()
}

func resolvePkgConfigList(ctx context.Context, resolver FlagToolResolver, raw []string, srcDir string, cflagsOut, ldflagsOut *[]string, bag *diag.Bag) {
	var pcFlags, pcPkgs []string
	seen := make(map[string]bool)
	for _, tok := range raw {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		if strings.HasPrefix(tok, "-") {
			if !isSafePkgConfigFlag(tok) {
				bag.Add(diag.Diagnostic{Code: "LLGO0150", Severity: diag.SeverityError, Message: fmt.Sprintf("disallowed #cgo pkg-config flag %q", tok)})
				continue
			}
			pcFlags = append(pcFlags, tok)
			continue
		}
		if !isSafePkgConfigName(tok) {
			bag.Add(diag.Diagnostic{Code: "LLGO0150", Severity: diag.SeverityError, Message: fmt.Sprintf("invalid #cgo pkg-config package name %q", tok)})
			continue
		}
		if !seen[tok] {
			seen[tok] = true
			pcPkgs = append(pcPkgs, tok)
		}
	}
	if len(pcPkgs) == 0 {
		return
	}
	runMode := func(mode string, dst *[]string) {
		args := append(append(append([]string{mode}, pcFlags...), "--"), pcPkgs...)
		out, err := resolver.PkgConfig(ctx, args)
		if err != nil {
			bag.Add(diag.Diagnostic{Code: "LLGO0152", Severity: diag.SeverityError, Message: fmt.Sprintf("#cgo pkg-config %s failed: %v", mode, err)})
			return
		}
		for _, f := range out {
			*dst = append(*dst, strings.ReplaceAll(f, "${SRCDIR}", srcDir))
		}
	}
	runMode("--cflags", cflagsOut)
	runMode("--libs", ldflagsOut)
}

func resolveLLVMConfigReq(ctx context.Context, resolver FlagToolResolver, req directive.LLVMConfigReq, isWin bool, span diag.Span, cflags, cppflags, cxxflags, fflags, ldflags *[]string, bag *diag.Bag) {
	addErr := func(label string, err error) {
		bag.Add(diag.Diagnostic{Code: "LLGO0153", Severity: diag.SeverityError, Span: span, Message: fmt.Sprintf("#cgo %s failed: %v", label, err)})
	}
	if req.FlagKind == "llvm-config" {
		if out, err := resolver.LLVMConfig(ctx, []string{"--cppflags"}); err != nil {
			addErr("llvm-config --cppflags", err)
		} else {
			*cppflags = append(*cppflags, out...)
		}
		if out, err := resolver.LLVMConfig(ctx, []string{"--cxxflags"}); err != nil {
			addErr("llvm-config --cxxflags", err)
		} else {
			*cxxflags = append(*cxxflags, out...)
		}
		ldArgs := []string{"--ldflags"}
		if req.LinkMode != "" {
			ldArgs = append(ldArgs, req.LinkMode)
		}
		ldArgs = append(append(ldArgs, "--libs"), req.Args...)
		ldArgs = append(ldArgs, "--system-libs")
		if out, err := resolver.LLVMConfig(ctx, ldArgs); err != nil {
			addErr("llvm-config "+strings.Join(ldArgs, " "), err)
		} else {
			*ldflags = append(*ldflags, normalizeWinLD(out, isWin)...)
		}
		return
	}
	out, err := resolver.LLVMConfig(ctx, req.Args)
	if err != nil {
		addErr(req.FlagKind+" llvm-config", err)
		return
	}
	switch req.FlagKind {
	case "CFLAGS":
		*cflags = append(*cflags, out...)
	case "CPPFLAGS":
		*cppflags = append(*cppflags, out...)
	case "CXXFLAGS":
		*cxxflags = append(*cxxflags, out...)
	case "FFLAGS":
		*fflags = append(*fflags, out...)
	case "LDFLAGS":
		*ldflags = append(*ldflags, normalizeWinLD(out, isWin)...)
	}
}

func normalizeWinLD(flags []string, isWin bool) []string {
	if !isWin {
		return flags
	}
	out := make([]string, len(flags))
	for i, f := range flags {
		if rest, ok := strings.CutPrefix(f, "/LIBPATH:"); ok {
			out[i] = "-LIBPATH:" + rest
		} else {
			out[i] = f
		}
	}
	return out
}

func unwrapPkgConfigExpansion(tok string) (string, bool) {
	if !strings.HasPrefix(tok, "${") || !strings.HasSuffix(tok, "}") {
		return "", false
	}
	inner := strings.TrimSpace(tok[2 : len(tok)-1])
	rest, ok := strings.CutPrefix(inner, "pkg-config")
	if !ok || (rest != "" && rest[0] != ' ' && rest[0] != '\t') {
		return "", false
	}
	return strings.TrimSpace(rest), true
}

func isSafePkgConfigFlag(flag string) bool {
	if strings.ContainsAny(flag, "\x00\r\n;|`$") {
		return false
	}
	switch flag {
	case "--static", "--msvc-syntax", "--silence-errors", "--errors-to-stdout":
		return true
	}
	return strings.HasPrefix(flag, "--define-variable=")
}

func isSafePkgConfigName(name string) bool {
	if name == "" || name[0] == '-' || name[0] == '@' {
		return false
	}
	for i := range len(name) {
		c := name[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			strings.IndexByte("_-.+/=<>", c) >= 0
		if !ok {
			return false
		}
	}
	return true
}

type flagItem struct {
	first, second string
	paired        bool
}

var (
	pairedFlags = map[string]bool{
		"-I": true, "-L": true, "-F": true, "-isystem": true, "-iquote": true,
		"-isysroot": true, "-include": true, "-framework": true, "-weak_framework": true,
		"-rpath": true, "-x": true, "-target": true, "-D": true, "-U": true, "-u": true,
	}
	orderBracketLD = map[string]bool{
		"-Wl,--start-group": true, "-Wl,--end-group": true, "-Wl,-(": true, "-Wl,-)": true,
		"-Wl,-Bstatic": true, "-Wl,-Bdynamic": true, "-Wl,--push-state": true, "-Wl,--pop-state": true,
		"-Wl,--whole-archive": true, "-Wl,--no-whole-archive": true,
	}
	safeCompilerExact = map[string]bool{
		"-pthread": true, "-pedantic": true, "-pedantic-errors": true, "-pipe": true, "-ansi": true,
		"-nostdinc": true, "-nostdinc++": true, "-g": true, "-w": true, "-v": true, "-c": true,
		"-O": true, "-W": true, "-fPIC": true, "-fpic": true, "-fPIE": true, "-fpie": true,
		"-fno-common": true, "-fcommon": true, "-fno-omit-frame-pointer": true, "-fomit-frame-pointer": true,
		"-fexceptions": true, "-fno-exceptions": true, "-frtti": true, "-fno-rtti": true,
		"-fno-strict-aliasing": true, "-fstrict-aliasing": true, "-fwrapv": true,
		"-funwind-tables": true, "-fasynchronous-unwind-tables": true, "-fno-asynchronous-unwind-tables": true,
		"-fstack-protector": true, "-fstack-protector-strong": true, "-fstack-protector-all": true,
		"-fno-stack-protector": true, "-ffast-math": true, "-fno-math-errno": true,
		"-fsigned-char": true, "-funsigned-char": true, "-fblocks": true, "-fobjc-arc": true,
	}
	safeCompilerPaired = map[string]bool{
		"-I": true, "-F": true, "-isystem": true, "-iquote": true, "-isysroot": true,
		"-include": true, "-framework": true, "-x": true, "-target": true, "-D": true, "-U": true,
	}
	safeLDExact = map[string]bool{
		"-pthread": true, "-static": true, "-shared": true, "-rdynamic": true, "-s": true,
		"-w": true, "-g": true, "-pie": true, "-no-pie": true, "-nostdlib": true,
		"-nodefaultlibs": true, "-nolibc": true, "-all_load": true, "-ObjC": true, "-dead_strip": true,
	}
	safeLDPaired = map[string]bool{
		"-L": true, "-l": true, "-F": true, "-framework": true, "-weak_framework": true,
		"-rpath": true, "-isysroot": true, "-u": true, "-target": true,
	}
	forbiddenFlagPrefixes = []string{
		"-fplugin", "-wrapper", "-specs=", "--specs=", "-B",
		"-Xclang", "-mllvm", "--plugin", "-Wl,--plugin", "-Wl,-plugin",
		"-Wl,@", "-fsanitize-blacklist", "-fprofile-instr-use",
	}
	safeCompilerPrefixes = []string{
		"-I", "-D", "-U", "-F", "-O", "-g", "-W", "-std=", "-m", "--target=",
		"-isystem", "-iquote", "-isysroot", "-fvisibility=",
		"-fmacro-prefix-map=", "-ffile-prefix-map=", "-fdebug-prefix-map=", "-stdlib=",
	}
	safeLDPrefixes = []string{"-l", "-L", "-F", "-O", "-g", "-m", "--target=", "-LIBPATH:", "-libpath:"}
)

func finalizeFlagList(kind string, raw []string, isLD, allowUnsafe bool, bag *diag.Bag) []string {
	if len(raw) == 0 {
		return nil
	}
	var items []flagItem
	for i := 0; i < len(raw); i++ {
		tok := raw[i]
		if tok == "" {
			continue
		}
		if (pairedFlags[tok] || (isLD && tok == "-l")) && i+1 < len(raw) {
			items = append(items, flagItem{first: tok, second: raw[i+1], paired: true})
			i++
		} else {
			items = append(items, flagItem{first: tok})
		}
	}

	seen := make(map[string]bool, len(items))
	var out []string
	for _, it := range items {
		if !allowUnsafe {
			if err := validateFlagItem(it, isLD); err != nil {
				bag.Add(diag.Diagnostic{Code: "LLGO0150", Severity: diag.SeverityError, Message: fmt.Sprintf("invalid #cgo %s flag: %v", kind, err)})
				continue
			}
		}
		if !it.paired && isLD && orderBracketLD[it.first] {
			out = append(out, it.first)
			continue
		}
		key := it.first
		if it.paired {
			key += "\x00" + it.second
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, it.first)
		if it.paired {
			out = append(out, it.second)
		}
	}
	return out
}

func hasDisallowedShell(s string) bool {
	return strings.ContainsAny(s, "\x00\r\n;|`") || strings.Contains(s, "$(") || strings.Contains(s, "&&") || strings.Contains(s, "||")
}

func validateFlagItem(it flagItem, isLD bool) error {
	if hasDisallowedShell(it.first) {
		return fmt.Errorf("disallowed characters in %q", it.first)
	}
	if it.paired {
		if hasDisallowedShell(it.second) {
			return fmt.Errorf("disallowed characters in argument %q of %q", it.second, it.first)
		}
		if strings.HasPrefix(it.second, "@") {
			return fmt.Errorf("response file %q is disallowed", it.second)
		}
	}
	f := it.first
	if strings.HasPrefix(f, "@") {
		return fmt.Errorf("response file %q is disallowed", f)
	}
	for _, bad := range forbiddenFlagPrefixes {
		if f == bad || strings.HasPrefix(f, bad) {
			return fmt.Errorf("unsafe flag %q is disallowed", f)
		}
	}
	if isLD {
		if it.paired {
			if safeLDPaired[f] {
				return nil
			}
			return fmt.Errorf("unsupported paired linker flag %q", f)
		}
		if safeLDExact[f] || hasPrefixWithArg(f, safeLDPrefixes) {
			return nil
		}
		if strings.HasPrefix(f, "-Wl,") {
			for _, p := range strings.Split(f[4:], ",") {
				if strings.HasPrefix(p, "@") || strings.HasPrefix(p, "--plugin") || strings.HasPrefix(p, "-plugin") ||
					strings.HasPrefix(p, "--dynamic-linker") || strings.HasPrefix(p, "-dynamic-linker") {
					return fmt.Errorf("disallowed linker passthrough %q", f)
				}
			}
			return nil
		}
		if !strings.HasPrefix(f, "-") {
			low := strings.ToLower(f)
			for _, ext := range []string{".a", ".so", ".dylib", ".lib", ".o", ".obj", ".dll"} {
				if strings.HasSuffix(low, ext) || strings.Contains(low, ".so.") {
					return nil
				}
			}
		}
		return fmt.Errorf("disallowed linker flag %q", f)
	}
	if it.paired {
		if safeCompilerPaired[f] {
			return nil
		}
		return fmt.Errorf("unsupported paired compiler flag %q", f)
	}
	if safeCompilerExact[f] || hasPrefixWithArg(f, safeCompilerPrefixes) {
		return nil
	}
	return fmt.Errorf("disallowed compiler flag %q", f)
}

func hasPrefixWithArg(f string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(f, p) && len(f) > len(p) {
			return true
		}
	}
	return false
}

func dedupSingleTokens(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	var out []string
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func sortedParsedFiles(files []*parser.ParsedFile) []*parser.ParsedFile {
	out := slices.Clone(files)
	slices.SortStableFunc(out, func(a, b *parser.ParsedFile) int {
		var na, nb string
		if a != nil {
			na = a.Filename
		}
		if b != nil {
			nb = b.Filename
		}
		return strings.Compare(na, nb)
	})
	return out
}

func extractPreambleFuncAnnotations(file *ast.File) (noEscape, noCallback []string) {
	for _, line := range commentGroupLines(findImportCPreamble(file)) {
		trimmed := strings.TrimSpace(line)
		if !isCgoLine(trimmed) {
			continue
		}
		rest := strings.TrimSpace(trimmed[4:])
		if strings.ContainsRune(rest, ':') {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) != 2 {
			continue
		}
		if fields[0] == "noescape" {
			noEscape = append(noEscape, fields[1])
		} else if fields[0] == "nocallback" {
			noCallback = append(noCallback, fields[1])
		}
	}
	return noEscape, noCallback
}

func findImportCPreamble(file *ast.File) *ast.CommentGroup {
	if file == nil {
		return nil
	}
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.IMPORT {
			continue
		}
		standalone := gd.Lparen == token.NoPos && len(gd.Specs) == 1
		for _, sp := range gd.Specs {
			if is, ok := sp.(*ast.ImportSpec); ok {
				if p, err := strconv.Unquote(is.Path.Value); err == nil && p == "C" {
					if is.Doc != nil {
						return is.Doc
					}
					if standalone {
						return gd.Doc
					}
				}
			}
		}
	}
	return nil
}

func commentGroupLines(cg *ast.CommentGroup) []string {
	if cg == nil {
		return nil
	}
	var lines []string
	for _, c := range cg.List {
		if rest, ok := strings.CutPrefix(c.Text, "//"); ok {
			lines = append(lines, rest)
		} else if strings.HasPrefix(c.Text, "/*") && strings.HasSuffix(c.Text, "*/") {
			lines = append(lines, strings.Split(c.Text[2:len(c.Text)-2], "\n")...)
		}
	}
	return lines
}

// splitShellWords splits whitespace-delimited command output honoring quotes
// and backslash escapes without invoking a shell.
func splitShellWords(s string) ([]string, error) {
	var args []string
	for i := 0; i < len(s); {
		for i < len(s) && strings.IndexByte(" \t\r\n", s[i]) >= 0 {
			i++
		}
		if i >= len(s) {
			break
		}
		var b strings.Builder
		var quote byte
		for i < len(s) {
			ch := s[i]
			if quote != 0 {
				if ch == '\\' && quote == '"' {
					if i++; i >= len(s) {
						return nil, fmt.Errorf("unfinished escape in quoted argument")
					}
					b.WriteByte(s[i])
					i++
					continue
				}
				if ch == quote {
					quote = 0
					i++
					continue
				}
				b.WriteByte(ch)
				i++
				continue
			}
			if strings.IndexByte(" \t\r\n", ch) >= 0 {
				break
			}
			if ch == '"' || ch == '\'' {
				quote = ch
				i++
				continue
			}
			if ch == '\\' {
				if i++; i >= len(s) {
					return nil, fmt.Errorf("unfinished escape")
				}
				b.WriteByte(s[i])
				i++
				continue
			}
			b.WriteByte(ch)
			i++
		}
		if quote != 0 {
			return nil, fmt.Errorf("unclosed quote %c", quote)
		}
		args = append(args, b.String())
	}
	return args, nil
}

func spanFromTokenPos(fset *token.FileSet, fallbackFile string, pos token.Pos) diag.Span {
	if fset != nil && pos.IsValid() {
		if p := fset.Position(pos); p.IsValid() {
			return diag.Span{File: p.Filename, Line: p.Line, Col: p.Column}
		}
	}
	if fallbackFile != "" {
		return diag.Span{File: fallbackFile, Line: 1}
	}
	return diag.Span{}
}
