// Package cgo implements Stage 1.5 direct C-ABI rewriting, #cgo flag
// resolution, C preamble/reference analysis, //export header generation,
// and cmd/cgo -binding frontend support. Pure-Go builds never link CGo or
// LLVM into this package; external tools (pkg-config, llvm-config, clang
// header probing, and cmd/cgo) are invoked on demand via CommandRunner.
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
	"runtime"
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
	// ModeNone indicates no import "C" or #cgo flags in the package.
	// Standalone //export declarations without import "C" are validated and
	// lowered directly by Stage 2/6 without invoking CGo header probing.
	ModeNone Mode = iota
	// ModeFlagOnly indicates import "C" (or //go:cgo_ldflag) with only #cgo
	// flags or Darwin framework extraction and zero C.<ident> references,
	// C preamble code, or //export.
	ModeFlagOnly
	// ModeFull indicates import "C" with C.<ident> references, C preamble code,
	// or //export declarations requiring CGo analysis and _cgo_export.h.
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
	hasExport := false
	if pf.Directives != nil {
		for _, d := range pf.Directives.All() {
			if d.Kind == directive.KindGoExport {
				hasExport = true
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
	if hasExport {
		return ModeFull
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
		cmd.Env = mergeEnv(os.Environ(), env)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

// mergeEnv overlays key=value entries from overrides onto base, preserving
// inherited environment variables (such as PATH, HOME, TMPDIR) while ensuring
// override values replace any existing entry for the same key.
func mergeEnv(base, overrides []string) []string {
	return mergeEnvForOS(runtime.GOOS, base, overrides)
}

func mergeEnvForOS(goos string, base, overrides []string) []string {
	if len(overrides) == 0 {
		return slices.Clone(base)
	}
	fold := goos == "windows"
	out := make([]string, 0, len(base)+len(overrides))
	idxByKey := make(map[string]int, len(base)+len(overrides))
	add := func(entry string) {
		key, _, hasEq := strings.Cut(entry, "=")
		if !hasEq || key == "" {
			return
		}
		normKey := key
		if fold {
			normKey = strings.ToUpper(key)
		}
		if idx, exists := idxByKey[normKey]; exists {
			out[idx] = entry
			return
		}
		idxByKey[normKey] = len(out)
		out = append(out, entry)
	}
	for _, e := range base {
		add(e)
	}
	for _, e := range overrides {
		add(e)
	}
	return out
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
	var rawC, rawCPP, rawCXX, rawF, rawLD, rawPC []sourcedFlag
	var rawFW []string

	expandList := func(spans *cgoDirectiveSpans, kind string, in []string, dst *[]sourcedFlag) {
		for _, tok := range in {
			span := spans.nextSpan(kind, tok)
			if expr, ok := unwrapPkgConfigExpansion(tok); ok {
				args, err := splitShellWords(expr)
				if err != nil || len(args) == 0 {
					bag.Add(diag.Diagnostic{
						Code: "LLGO0152", Severity: diag.SeverityError,
						Span:    span,
						Message: fmt.Sprintf("invalid ${pkg-config ...} expansion %q in #cgo %s", tok, kind),
					})
					continue
				}
				safeArgs, ok := validateInlinePkgConfigArgs(args, span, &bag)
				if !ok {
					continue
				}
				expanded, err := resolver.PkgConfig(ctx, safeArgs)
				if err != nil {
					bag.Add(diag.Diagnostic{
						Code: "LLGO0152", Severity: diag.SeverityError,
						Span:    span,
						Message: fmt.Sprintf("#cgo %s pkg-config failed: %v", kind, err),
					})
					continue
				}
				for _, e := range expanded {
					*dst = append(*dst, sourcedFlag{tok: strings.ReplaceAll(e, "${SRCDIR}", srcDir), span: span})
				}
				continue
			}
			*dst = append(*dst, sourcedFlag{tok: strings.ReplaceAll(tok, "${SRCDIR}", srcDir), span: span})
		}
	}

	for _, pf := range sortedParsedFiles(files) {
		if pf == nil || pf.Directives == nil {
			continue
		}
		if cf := pf.Directives.CgoFlags(); cf != nil {
			spans := extractCgoDirectiveSpans(opts.Fset, pf.Filename, pf.AST)
			expandList(spans, "CFLAGS", cf.CFLAGS, &rawC)
			expandList(spans, "CPPFLAGS", cf.CPPFLAGS, &rawCPP)
			expandList(spans, "CXXFLAGS", cf.CXXFLAGS, &rawCXX)
			expandList(spans, "FFLAGS", cf.FFLAGS, &rawF)
			expandList(spans, "LDFLAGS", cf.LDFLAGS, &rawLD)
			for _, pc := range cf.PkgConfig {
				rawPC = append(rawPC, sourcedFlag{tok: pc, span: spans.nextSpan("pkg-config", pc)})
			}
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
				span := spanFromTokenPos(opts.Fset, pf.Filename, d.Pos)
				for _, tok := range d.Patterns {
					rawLD = append(rawLD, sourcedFlag{tok: strings.ReplaceAll(tok, "${SRCDIR}", srcDir), span: span})
				}
			}
		}
	}

	if len(rawPC) > 0 {
		// Match cmd/go (cmd/go/internal/work/exec.go): pkg-config --cflags feeds
		// CPPFLAGS so both C and C++ compilations receive pkg-config flags
		// without leaking C-only #cgo CFLAGS to C++.
		resolvePkgConfigList(ctx, resolver, rawPC, srcDir, &rawCPP, &rawLD, &bag)
	}
	res.DarwinFrameworks = dedupSingleTokens(rawFW)
	if isDarwin {
		for _, fw := range res.DarwinFrameworks {
			rawLD = append(rawLD, sourcedFlag{tok: "-framework"}, sourcedFlag{tok: fw})
		}
	}

	res.CFLAGS = finalizeFlagList("CFLAGS", rawC, false, opts.AllowUnsafeFlags, &bag)
	res.CPPFLAGS = finalizeFlagList("CPPFLAGS", rawCPP, false, opts.AllowUnsafeFlags, &bag)
	res.CXXFLAGS = finalizeFlagList("CXXFLAGS", rawCXX, false, opts.AllowUnsafeFlags, &bag)
	res.FFLAGS = finalizeFlagList("FFLAGS", rawF, false, opts.AllowUnsafeFlags, &bag)
	res.LDFLAGS = finalizeFlagList("LDFLAGS", rawLD, true, opts.AllowUnsafeFlags, &bag)
	return res, bag.All()
}

type sourcedFlag struct {
	tok  string
	span diag.Span
}

func appendSourcedFlags(dst *[]sourcedFlag, vals []string, span diag.Span) {
	for _, v := range vals {
		*dst = append(*dst, sourcedFlag{tok: v, span: span})
	}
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

// cgoDirectiveSpans maps parsed #cgo tokens back to their exact source line/col
// inside an `import "C"` preamble comment group.
type cgoDirectiveSpans struct {
	fallback diag.Span
	byVerb   map[string]diag.Span
	byTok    map[string]map[string][]diag.Span
}

func (s *cgoDirectiveSpans) nextSpan(verb, tok string) diag.Span {
	if s == nil {
		return diag.Span{}
	}
	if m := s.byTok[verb]; m != nil {
		if q := m[tok]; len(q) > 0 {
			sp := q[0]
			m[tok] = q[1:]
			return sp
		}
	}
	if sp, ok := s.byVerb[verb]; ok && sp.IsValid() {
		return sp
	}
	return s.fallback
}

func extractCgoDirectiveSpans(fset *token.FileSet, filename string, file *ast.File) *cgoDirectiveSpans {
	cg := findImportCPreamble(file)
	out := &cgoDirectiveSpans{
		byVerb: make(map[string]diag.Span),
		byTok:  make(map[string]map[string][]diag.Span),
	}
	if cg == nil {
		if filename != "" {
			out.fallback = diag.Span{File: filename, Line: 1}
		}
		return out
	}
	out.fallback = spanFromTokenPos(fset, filename, cg.Pos())

	recordLine := func(pos token.Pos, rawLine string) {
		trimmed := strings.TrimSpace(rawLine)
		if !isCgoLine(trimmed) {
			return
		}
		rest := strings.TrimSpace(trimmed[4:])
		header, argstr, ok := strings.Cut(rest, ":")
		if !ok {
			return
		}
		hf := strings.Fields(header)
		if len(hf) == 0 {
			return
		}
		verb := hf[len(hf)-1]
		sp := spanFromTokenPos(fset, filename, pos)
		if _, exists := out.byVerb[verb]; !exists {
			out.byVerb[verb] = sp
		}
		toks, err := splitCgoLineArgs(argstr)
		if err != nil {
			return
		}
		if out.byTok[verb] == nil {
			out.byTok[verb] = make(map[string][]diag.Span)
		}
		for _, t := range toks {
			out.byTok[verb][t] = append(out.byTok[verb][t], sp)
		}
	}

	inBlock := false
	for _, c := range cg.List {
		if rest, ok := strings.CutPrefix(c.Text, "//"); ok {
			if !inBlock {
				recordLine(c.Pos(), rest)
			}
			continue
		}
		if strings.HasPrefix(c.Text, "/*") && strings.HasSuffix(c.Text, "*/") {
			body := c.Text[2 : len(c.Text)-2]
			offset := 2
			for {
				nl := strings.IndexByte(body, '\n')
				rawLine := body
				if nl >= 0 {
					rawLine = body[:nl]
				}
				if !inBlock {
					recordLine(c.Pos()+token.Pos(offset), rawLine)
				}
				if nl < 0 {
					break
				}
				offset += nl + 1
				body = body[nl+1:]
			}
		}
	}
	return out
}

// splitCgoLineArgs mirrors directive/cgo.go argument splitting (preserving
// `${...}` expressions intact) solely for source-span attribution.
func splitCgoLineArgs(s string) ([]string, error) {
	var out []string
	for i := 0; i < len(s); {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r') {
			i++
		}
		if i >= len(s) {
			break
		}
		if s[i] == '$' && i+1 < len(s) && s[i+1] == '{' {
			start := i
			depth := 1
			i += 2
			var q byte
			for i < len(s) && depth > 0 {
				ch := s[i]
				if q != 0 {
					if ch == '\\' && q == '"' && i+1 < len(s) {
						i += 2
						continue
					}
					if ch == q {
						q = 0
					}
					i++
					continue
				}
				switch ch {
				case '"', '\'':
					q = ch
				case '{':
					depth++
				case '}':
					depth--
				}
				i++
			}
			if depth == 0 && (i >= len(s) || s[i] == ' ' || s[i] == '\t' || s[i] == '\r') {
				expr := strings.TrimSpace(s[start+2 : i-1])
				out = append(out, "${"+expr+"}")
				continue
			}
			i = start
		}
		var b strings.Builder
		var q byte
		for i < len(s) {
			ch := s[i]
			if q != 0 {
				if ch == '\\' && q == '"' && i+1 < len(s) {
					i++
					b.WriteByte(s[i])
					i++
					continue
				}
				if ch == q {
					q = 0
					i++
					continue
				}
				b.WriteByte(ch)
				i++
				continue
			}
			if ch == ' ' || ch == '\t' || ch == '\r' {
				break
			}
			if ch == '"' || ch == '\'' {
				q = ch
				i++
				continue
			}
			if ch == '\\' && i+1 < len(s) {
				i++
				b.WriteByte(s[i])
				i++
				continue
			}
			b.WriteByte(ch)
			i++
		}
		out = append(out, b.String())
	}
	return out, nil
}
