package dag

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	goparser "go/parser"
	"go/scanner"
	"go/token"
	gotypes "go/types"
	"os"
	"path/filepath"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
	"github.com/xgo-dev/llgo/types"
)

// ToolCompileOptions configures the standalone `llgo tool compile` frontend
// and its output format.
type ToolCompileOptions struct {
	Dir             string
	Files           []string
	PkgPath         string
	OutputPath      string
	Emit            string            // Empty uses the Go-compatible diagnostic path.
	Compiler        compiler.Compiler // Optional package compiler. The caller owns Close.
	IncludeDirs     []string
	LocalImportDir  string
	ImportCfg       string
	Lang            string
	Std             bool
	CompilingRT     bool
	Complete        bool
	NoLocalImports  bool
	UnlimitedErrs   bool
	HaltOnErr       bool
	ShowRawFilename bool
	CacheDir        string
	GOOS            string
	GOARCH          string
	TargetName      string
	EnvOverrides    map[string]string
}

// ToolCompileDiagnostic represents one compiler diagnostic in Go file:line:col format.
type ToolCompileDiagnostic struct {
	File    string
	Line    int
	Col     int
	RawFile string
	RawLine int
	RawCol  int
	Message string
}

// ToolCompileResult summarizes a `llgo tool compile` invocation.
type ToolCompileResult struct {
	Diagnostics []ToolCompileDiagnostic
	ExportData  []byte
	Failed      bool
}

// ToolCompile runs LLGo's Go parser, directive checker, typechecker (with full
// multi-file package and import resolution via -I, -importcfg, workspace go.mod,
// and cached GOROOT L1 export data), and emits L1 ExportData when -o is set.
// Explicit export and package actions use the production frontend.
func ToolCompile(ctx context.Context, opts ToolCompileOptions) (*ToolCompileResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(opts.Files) == 0 {
		return nil, errors.New("compile: no source files specified")
	}

	wd := strings.TrimSpace(opts.Dir)
	if wd == "" {
		var err error
		wd, err = os.Getwd()
		if err != nil {
			return nil, err
		}
	}

	envGet := func(key string) string {
		if opts.EnvOverrides != nil {
			if v, ok := opts.EnvOverrides[key]; ok {
				return v
			}
		}
		return os.Getenv(key)
	}

	goos := strings.TrimSpace(opts.GOOS)
	if goos == "" {
		goos = strings.TrimSpace(envGet("GOOS"))
	}
	goarch := strings.TrimSpace(opts.GOARCH)
	if goarch == "" {
		goarch = strings.TrimSpace(envGet("GOARCH"))
	}
	spec, err := target.Resolve(goos, goarch, opts.TargetName)
	if err != nil {
		return nil, fmt.Errorf("compile: resolve target: %w", err)
	}

	goroot := strings.TrimSpace(envGet("GOROOT"))
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{GOROOT: goroot})
	if err != nil {
		return nil, fmt.Errorf("compile: resolve Go toolchain: %w", err)
	}

	explicitLang := strings.TrimSpace(opts.Lang)
	effGoVersion := explicitLang
	if effGoVersion == "" && goTC.Minor > 0 {
		effGoVersion = fmt.Sprintf("go1.%d", goTC.Minor)
	}

	if opts.Emit != "" {
		return emitToolPackage(ctx, opts, spec, effGoVersion)
	}

	explicitCacheDir := strings.TrimSpace(opts.CacheDir) != "" || strings.TrimSpace(envGet("LLGO_CACHE")) != ""
	cacheDir := strings.TrimSpace(opts.CacheDir)
	if cacheDir == "" {
		cacheDir = strings.TrimSpace(envGet("LLGO_CACHE"))
	}
	if cacheDir == "" {
		if defDir, derr := DefaultCacheDir(); derr == nil {
			cacheDir = defDir
		}
	}

	scope := toolCompileScope(opts.PkgPath, opts.Std, opts.CompilingRT)
	fset := token.NewFileSet()
	parseMode := goparser.ParseComments
	if opts.UnlimitedErrs {
		parseMode |= goparser.AllErrors
	}

	astFiles := make([]*ast.File, 0, len(opts.Files))
	fileDirs := make([]*directive.FileDirectives, 0, len(opts.Files))
	var parseDiags []ToolCompileDiagnostic

	for _, filePath := range opts.Files {
		src, rerr := os.ReadFile(filePath)
		if rerr != nil {
			return nil, fmt.Errorf("compile: read %s: %w", filePath, rerr)
		}
		af, perr := goparser.ParseFile(fset, filePath, src, parseMode)
		if perr != nil {
			parseDiags = appendScannerDiagnostics(parseDiags, perr)
		}
		if af != nil {
			astFiles = append(astFiles, af)
			fileDirs = append(fileDirs, directive.ParseFile(fset, af, spec.GOOS, spec.GOARCH, scope))
		}
	}

	if len(parseDiags) > 0 {
		if opts.ShowRawFilename {
			attachRawLinePositions(fset, astFiles, parseDiags)
		}
		if opts.HaltOnErr && len(parseDiags) > 1 {
			parseDiags = parseDiags[:1]
		}
		return &ToolCompileResult{
			Diagnostics: parseDiags,
			Failed:      true,
		}, nil
	}

	if len(astFiles) == 0 {
		return nil, errors.New("compile: no valid Go AST files parsed")
	}

	// Verify all files in the compilation unit share a single package name.
	pkgName := astFiles[0].Name.Name
	for i := 1; i < len(astFiles); i++ {
		if astFiles[i].Name.Name != pkgName {
			p := fset.Position(astFiles[i].Name.Pos())
			return &ToolCompileResult{
				Diagnostics: []ToolCompileDiagnostic{{
					File:    p.Filename,
					Line:    p.Line,
					Col:     p.Column,
					Message: fmt.Sprintf("found packages %s (%s) and %s (%s)", pkgName, filepath.Base(opts.Files[0]), astFiles[i].Name.Name, filepath.Base(opts.Files[i])),
				}},
				Failed: true,
			}, nil
		}
	}

	preDiags := checkImportPaths(fset, astFiles, opts.NoLocalImports)

	pkgPath := strings.TrimSpace(opts.PkgPath)
	if pkgPath == "" {
		pkgPath = pkgName
	}

	imp, err := newToolCompileImporter(wd, opts, spec, goTC, cacheDir, explicitCacheDir, envGet("GOPATH"), envGet("GOEXPERIMENT"))
	if err != nil {
		return nil, err
	}

	info := &gotypes.Info{
		Types:        make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:    make(map[*ast.Ident]gotypes.Instance),
		Defs:         make(map[*ast.Ident]gotypes.Object),
		Uses:         make(map[*ast.Ident]gotypes.Object),
		Implicits:    make(map[ast.Node]gotypes.Object),
		Selections:   make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:       make(map[ast.Node]*gotypes.Scope),
		FileVersions: make(map[*ast.File]string, len(astFiles)),
	}

	tcfg := &types.Config{
		Target:    spec,
		GoVersion: effGoVersion,
		Scope:     scope,
		Importer:  imp,
	}

	tpkg, checkErr := tcfg.Check(fset, pkgPath, astFiles, fileDirs, info)
	fileBuildVers := collectFileBuildVersions(fset, astFiles, info, effGoVersion)
	ignorePre118Linkname := langBefore(explicitLang, 18)

	diags := append([]ToolCompileDiagnostic{}, preDiags...)
	if tpkg != nil {
		for _, d := range tpkg.Diagnostics() {
			if !d.IsError() {
				continue
			}
			// Prior to Go 1.18, ineffectual //go:linkname directives were no-ops.
			if ignorePre118Linkname && (strings.HasPrefix(d.Message, "link directive references undeclared") ||
				strings.HasPrefix(d.Message, "link directive target ")) {
				continue
			}
			// Avoid redundant import error when checkImportPaths already reported an
			// absolute or non-canonical import path at the same file:line.
			if hasDiagAtLine(preDiags, d.Span.File, d.Span.Line) && strings.HasPrefix(d.Message, "could not import ") {
				continue
			}
			diags = append(diags, ToolCompileDiagnostic{
				File:    d.Span.File,
				Line:    d.Span.Line,
				Col:     d.Span.Col,
				Message: annotateLangVersionDiagnostic(d.Message, d.Span.File, explicitLang, fileBuildVers),
			})
		}
	}

	diags = append(diags, checkCompileDirectives(fset, astFiles, fileDirs, explicitLang)...)
	if tpkg != nil && len(diags) == 0 {
		diags = append(diags, checkCompileTypeLimits(fset, astFiles, info, tpkg.Sizes(), spec)...)
	}

	if opts.Complete {
		diags = appendCompleteBodyDiagnostics(diags, fset, astFiles, fileDirs)
	}

	if len(diags) > 0 || (checkErr != nil && !ignorePre118Linkname) {
		if len(diags) == 0 && checkErr != nil {
			diags = append(diags, ToolCompileDiagnostic{Message: checkErr.Error()})
		}
		if opts.ShowRawFilename {
			attachRawLinePositions(fset, astFiles, diags)
		}
		if opts.HaltOnErr {
			diags = truncateAtFirstError(diags)
		}
		return &ToolCompileResult{
			Diagnostics: diags,
			Failed:      true,
		}, nil
	}

	var exportData []byte
	if tpkg != nil {
		exportData = tpkg.ExportData()
	}
	if opts.OutputPath != "" {
		if err := writeFileAtomic(opts.OutputPath, exportData); err != nil {
			return nil, fmt.Errorf("compile: write output %s: %w", opts.OutputPath, err)
		}
	}
	return &ToolCompileResult{
		ExportData: exportData,
		Failed:     false,
	}, nil
}

func toolCompileScope(pkgPath string, std, compilingRT bool) directive.PackageScope {
	if compilingRT || pkgPath == "runtime" || strings.HasPrefix(pkgPath, "runtime/internal/") || strings.HasPrefix(pkgPath, "internal/runtime/") {
		return directive.ScopeRuntime
	}
	if std {
		return directive.ScopeStdPatch
	}
	return directive.ScopeUser
}

func appendScannerDiagnostics(dst []ToolCompileDiagnostic, err error) []ToolCompileDiagnostic {
	var errList scanner.ErrorList
	if errors.As(err, &errList) {
		for _, e := range errList {
			dst = append(dst, ToolCompileDiagnostic{
				File:    e.Pos.Filename,
				Line:    e.Pos.Line,
				Col:     e.Pos.Column,
				Message: e.Msg,
			})
		}
		return dst
	}
	var se *scanner.Error
	if errors.As(err, &se) {
		return append(dst, ToolCompileDiagnostic{
			File:    se.Pos.Filename,
			Line:    se.Pos.Line,
			Col:     se.Pos.Column,
			Message: se.Msg,
		})
	}
	return append(dst, ToolCompileDiagnostic{Message: err.Error()})
}

func appendCompleteBodyDiagnostics(
	dst []ToolCompileDiagnostic,
	fset *token.FileSet,
	files []*ast.File,
	dirs []*directive.FileDirectives,
) []ToolCompileDiagnostic {
	for i, af := range files {
		var fd *directive.FileDirectives
		if i < len(dirs) {
			fd = dirs[i]
		}
		for _, decl := range af.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body != nil {
				continue
			}
			if funcHasExternalLinkDirective(fd, fn) {
				continue
			}
			pos := fset.Position(fn.Pos())
			dst = append(dst, ToolCompileDiagnostic{
				File:    pos.Filename,
				Line:    pos.Line,
				Col:     pos.Column,
				Message: "missing function body",
			})
		}
	}
	return dst
}

func funcHasExternalLinkDirective(fd *directive.FileDirectives, fn *ast.FuncDecl) bool {
	if fd == nil || fn == nil {
		return false
	}
	for _, d := range fd.ForNode(fn) {
		switch d.Kind {
		case directive.KindGoLinkname, directive.KindLLGoLink, directive.KindGoWasmImport,
			directive.KindGoCgoImportDyn, directive.KindGoCgoImportStatic:
			return true
		}
	}
	if fn.Recv == nil && fn.Name != nil {
		for _, d := range fd.All() {
			if d.LocalName == fn.Name.Name {
				switch d.Kind {
				case directive.KindGoLinkname, directive.KindLLGoLink, directive.KindGoWasmImport,
					directive.KindGoCgoImportDyn, directive.KindGoCgoImportStatic:
					return true
				}
			}
		}
	}
	return false
}

func hasDiagAtLine(diags []ToolCompileDiagnostic, file string, line int) bool {
	for _, d := range diags {
		if d.File == file && d.Line == line {
			return true
		}
	}
	return false
}

func isRelativeImportPath(p string) bool {
	return p == "." || p == ".." || strings.HasPrefix(p, "./") || strings.HasPrefix(p, "../")
}

func truncateAtFirstError(diags []ToolCompileDiagnostic) []ToolCompileDiagnostic {
	if len(diags) == 0 {
		return diags
	}
	end := 1
	for end < len(diags) && strings.HasPrefix(diags[end].Message, "\t") {
		end++
	}
	return diags[:end]
}

func attachRawLinePositions(fset *token.FileSet, files []*ast.File, diags []ToolCompileDiagnostic) {
	if fset == nil || len(diags) == 0 {
		return
	}
	type adjKey struct {
		file string
		line int
	}
	type rawLoc struct {
		file string
		line int
	}
	var rev map[adjKey]rawLoc
	for _, af := range files {
		if af == nil {
			continue
		}
		tf := fset.File(af.Pos())
		if tf == nil {
			continue
		}
		nLines := tf.LineCount()
		for rawLine := 1; rawLine <= nLines; rawLine++ {
			pos := tf.LineStart(rawLine)
			adj := fset.Position(pos)
			raw := fset.PositionFor(pos, false)
			if adj.Filename != raw.Filename || adj.Line != raw.Line {
				if rev == nil {
					rev = make(map[adjKey]rawLoc)
				}
				k := adjKey{file: adj.Filename, line: adj.Line}
				if _, exists := rev[k]; !exists {
					rev[k] = rawLoc{file: raw.Filename, line: raw.Line}
				}
			}
		}
	}
	if len(rev) == 0 {
		return
	}
	for i := range diags {
		if rl, ok := rev[adjKey{file: diags[i].File, line: diags[i].Line}]; ok {
			diags[i].RawFile = rl.file
			diags[i].RawLine = rl.line
			diags[i].RawCol = diags[i].Col
		}
	}
}
