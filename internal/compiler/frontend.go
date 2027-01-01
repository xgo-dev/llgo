package compiler

import (
	"context"
	"crypto/sha256"
	"fmt"
	"go/ast"
	goparser "go/parser"
	"go/scanner"
	"go/token"
	gotypes "go/types"
	"maps"
	"slices"
	"time"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/midway"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/internal/plan9asm"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

// SourceFile carries the effective contents after overlays and generation.
// Name is used for positions and need not exist on the compiler's filesystem.
type SourceFile struct {
	Name string
	Data []byte
}

// Contents always returns a non-nil slice, even if an empty file was
// decoded as nil. Passing nil to the parser would reopen Name on disk.
func (s SourceFile) Contents() []byte {
	if s.Data == nil {
		return []byte{}
	}
	return s.Data
}

// ExportFileRef locates an immutable L1 ExportData payload inside an on-disk
// cache file so Exec workers can read cached exports directly without piping
// them across processes.
type ExportFileRef struct {
	Path   string
	Offset int64
}

// CompileRequest describes one package, with files in the driver's chosen
// order. DepExports includes the transitive exports needed to decode types.
type CompileRequest struct {
	PkgPath        string
	GoVersion      string
	Target         *target.Spec
	Scope          directive.PackageScope
	Files          []SourceFile
	Embeds         map[string][]byte
	DepExports     map[string][]byte
	DepExportFiles map[string]ExportFileRef // Wire-only on-disk L1 locations for Exec workers.
	LazyDepPaths   []string                 // Wire-only sorted paths fetched on demand by Exec workers.
	HasAsm         bool
	AsmGlobalDefs  []string
	ExportOnly     bool // Stop after type checking and exporting type information.
	SnapshotOnly   bool // Return the encoded package directly for artifact publication.
	RejectEmbed    bool // The caller cannot supply embedded assets.
	MaxInlineCost  int32
	TrimPath       string
	ToolChecks     *ToolCheckOptions // nil for normal builds

	// These local hints never enter the wire format or replay recordings.
	fset          *token.FileSet
	parsed        []*parser.ParsedFile
	parseHook     func(string)
	exportHook    func(data []byte, hash [32]byte) error
	depPaths      []string
	depLookup     func(string) ([]byte, bool)
	depFileLookup func(string) (ExportFileRef, bool)
}

// SetDepExportLookup lets local compiles load L1 data on demand. The driver
// supplies the sorted transitive dependency paths and keeps them immutable.
func (r *CompileRequest) SetDepExportLookup(paths []string, lookup func(string) ([]byte, bool)) {
	r.depPaths, r.depLookup = paths, lookup
}

// SetDepExportFileLookup supplies optional on-disk L1 cache locations for paths
// in depPaths so Exec workers can read cached L1 exports directly from disk.
func (r *CompileRequest) SetDepExportFileLookup(lookup func(string) (ExportFileRef, bool)) {
	r.depFileLookup = lookup
}

// HasDepExport checks graph membership without loading a dependency from disk.
func (r *CompileRequest) HasDepExport(path string) bool {
	if _, ok := r.DepExports[path]; ok {
		return true
	}
	_, ok := slices.BinarySearch(r.depPaths, path)
	return ok
}

func (r *CompileRequest) importer() gotypes.Importer {
	if r.depLookup == nil {
		return types.ImporterFromExportData(r.DepExports, nil)
	}
	// Include generated CGo imports in vendor resolution, and never query
	// the driver for a package outside this action's dependency graph.
	paths := slices.Clip(r.depPaths)
	for path := range r.DepExports {
		paths = append(paths, path)
	}
	return types.ImporterFromExportDataLazy(paths, func(path string) ([]byte, bool) {
		if data, ok := r.DepExports[path]; ok {
			return data, true
		}
		if _, ok := slices.BinarySearch(r.depPaths, path); !ok {
			return nil, false
		}
		return r.depLookup(path)
	}, nil)
}

// WithDepExportObserver returns a shallow copy of r whose lazy dependency
// lookup invokes onRead whenever a dependency export is fetched. It disables
// direct on-disk file bypass so every actually-read dependency is observed for
// self-contained replay captures. Returns r unchanged if r has no lazy lookup.
func (r *CompileRequest) WithDepExportObserver(onRead func(path string, data []byte)) *CompileRequest {
	if r == nil || r.depLookup == nil || onRead == nil {
		return r
	}
	orig := r.depLookup
	out := *r
	out.depFileLookup = nil
	out.depLookup = func(path string) ([]byte, bool) {
		data, ok := orig(path)
		if ok {
			onRead(path, data)
		}
		return data, ok
	}
	return &out
}

// WithResolvedExports materializes the complete input for a subprocess or
// replay recording without modifying the caller's request.
func (r *CompileRequest) WithResolvedExports() *CompileRequest {
	if r.depLookup == nil {
		return r
	}
	out := *r
	out.depPaths, out.depLookup = nil, nil
	out.DepExports = make(map[string][]byte, len(r.depPaths)+len(r.DepExports))
	maps.Copy(out.DepExports, r.DepExports)
	for _, path := range r.depPaths {
		if _, ok := out.DepExports[path]; ok {
			continue
		}
		if data, ok := r.depLookup(path); ok {
			out.DepExports[path] = data
		}
	}
	return &out
}

// ReuseParsedFiles transfers ownership of a matching pre-parsed file set to Local.
// Midway may rewrite these ASTs. Files still carries the authoritative sources.
func (r *CompileRequest) ReuseParsedFiles(fset *token.FileSet, files []*parser.ParsedFile) {
	if fset == nil || len(files) != len(r.Files) {
		return
	}
	for i, pf := range files {
		src := r.Files[i]
		if pf == nil || pf.AST == nil || pf.Filename != src.Name || pf.ContentSHA != sha256.Sum256(src.Data) {
			return
		}
	}
	r.fset, r.parsed = fset, files
}

// SetParseHook observes fresh parses by the in-process compiler.
func (r *CompileRequest) SetParseHook(hook func(string)) {
	r.parseHook = hook
}

// SetExportHook observes L1 export data as soon as type checking completes in
// Local.CompilePackage, before GoIR construction begins. Returning an error
// aborts GoIR construction cleanly.
func (r *CompileRequest) SetExportHook(hook func(data []byte, hash [32]byte) error) {
	r.exportHook = hook
}

// CompileOutput contains the frontend results that accompany the frozen GoIR.
// Diagnostics are available even if parsing or type checking fails.
// Callers should inspect these diagnostics for source errors. The subprocess
// protocol preserves the error message but not Go error types or wrapping.
type CompileOutput struct {
	HasGCRoots, HasTypelinks bool
	Diagnostics              []diag.Diagnostic
	ExportData               []byte
	ExportHash               [32]byte
	AsmSigs                  map[string]plan9asm.FuncSig
	AsmGoAsmH                string
	AsmSymAliases            map[string]string
	HasCgoLDFlag             bool
	ToolChecksPassed         bool // Require confirmation before publishing explicit tool outputs.

	// Report compiler time separately from input preparation and transport.
	Start                   time.Time
	ParseTypeTime, GoIRTime time.Duration
}

type CompileResult struct {
	CompileOutput
	Package  *goir.Package // nil on failure and for export-only or snapshot-only requests
	Snapshot []byte        // Set only for snapshot-only requests
}

// CompilePackage runs stages 1 and 2. CGo rewriting is a driver step that
// supplies the resulting Go files and any synthetic imports in the request.
func (*Local) CompilePackage(ctx context.Context, req *CompileRequest) (*CompileResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := req.validate(); err != nil {
		return nil, err
	}
	var checker ToolChecker
	if req.ToolChecks != nil {
		checker, _ = ctx.Value(toolCheckerKey{}).(ToolChecker)
		if checker == nil {
			return nil, fmt.Errorf("compile: requested tool checks are unavailable")
		}
	}
	res := &CompileResult{}
	res.Start = time.Now()
	// The wire omits derived ABI data and callers may override target fields.
	// Finalize a private copy in both modes. Finalize can append build tags.
	spec := *req.Target
	spec.BuildTags = slices.Clip(spec.BuildTags)
	spec.Finalize()
	fset := req.fset
	if fset == nil {
		fset = token.NewFileSet()
	}
	var parseMode goparser.Mode
	if req.ToolChecks != nil && req.ToolChecks.UnlimitedErrs {
		parseMode = goparser.AllErrors
	}
	var parseErr error
	files := make([]*ast.File, len(req.Files))
	dirs := make([]*directive.FileDirectives, len(req.Files))
	for i, src := range req.Files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if req.parsed != nil {
			files[i], dirs[i] = req.parsed[i].AST, req.parsed[i].Directives
			continue
		}
		if req.parseHook != nil {
			req.parseHook(src.Name)
		}
		pf, err := parser.ParseFileWithMode(fset, src.Name, src.Contents(), spec.GOOS, spec.GOARCH, req.Scope, parseMode)
		if err != nil && parseMode&goparser.AllErrors != 0 {
			// Match plain tool compile -e, including its scanner diagnostic
			// refinements. Never type-check a collection of partial ASTs.
			res.Diagnostics = append(res.Diagnostics, checker.ParseDiagnostics(src.Contents(), err)...)
			if parseErr == nil {
				parseErr = fmt.Errorf("parse %s: %w", src.Name, err)
			}
			continue
		}
		if err != nil {
			for _, fd := range dirs[:i] {
				res.Diagnostics = append(res.Diagnostics, fd.Diagnostics()...)
			}
			res.Diagnostics = append(res.Diagnostics, pf.Diagnostics()...)
			if list, ok := err.(scanner.ErrorList); ok {
				for _, e := range list {
					res.Diagnostics = append(res.Diagnostics, diag.Diagnostic{
						Severity: diag.SeverityError,
						Span:     diag.Span{File: e.Pos.Filename, Line: e.Pos.Line, Col: e.Pos.Column},
						Message:  e.Msg,
					})
				}
			}
			return res, fmt.Errorf("parse %s: %w", src.Name, err)
		}
		files[i], dirs[i] = pf.AST, pf.Directives
	}
	if parseErr != nil {
		return res, parseErr
	}

	// An empty embed map would silently turn file contents into zero values.
	if req.RejectEmbed {
		for i, fd := range dirs {
			if fd.HasKind(directive.KindGoEmbed) {
				return res, fmt.Errorf("compile: unsupported //go:embed in %s", req.Files[i].Name)
			}
		}
	}

	if checker != nil {
		if errs := checker.CheckSource(req, fset, files, dirs); len(errs) != 0 {
			res.Diagnostics = errs
			return res, fmt.Errorf("compile: source checks failed for %s", req.PkgPath)
		}
	}
	info := newTypeInfo()
	cfg := &types.Config{
		Target:    &spec,
		GoVersion: req.GoVersion,
		Scope:     req.Scope,
		Importer:  req.importer(),
	}
	tpkg, err := cfg.Check(fset, req.PkgPath, files, dirs, info)
	// Check includes the directive diagnostics for every parsed file.
	if tpkg != nil {
		res.Diagnostics = tpkg.Diagnostics()
	}
	if err != nil {
		return res, fmt.Errorf("typecheck %s: %w", req.PkgPath, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if checker != nil {
		if errs := checker.CheckTypes(fset, files, tpkg, info, cfg, req.ToolChecks.Fieldtrack); len(errs) != 0 {
			res.Diagnostics = append(res.Diagnostics, errs...)
			return res, fmt.Errorf("compile: type checks failed for %s", req.PkgPath)
		}
		res.ToolChecksPassed = true
	}
	if changed, _, err := midway.Rewrite(fset, tpkg.GoPackage(), info, files, spec.GOARCH); err != nil {
		return res, fmt.Errorf("midway %s: %w", req.PkgPath, err)
	} else if changed {
		for i, f := range files {
			dirs[i] = directive.ParseFile(fset, f, spec.GOOS, spec.GOARCH, req.Scope)
		}
		info = newTypeInfo()
		tpkg, err = cfg.Check(fset, req.PkgPath, files, dirs, info)
		if tpkg != nil {
			res.Diagnostics = append(res.Diagnostics, tpkg.Diagnostics()...)
		}
		if err != nil {
			return res, fmt.Errorf("midway re-typecheck %s: %w", req.PkgPath, err)
		}
	}
	res.ExportData, res.ExportHash = tpkg.ExportData(), tpkg.ExportHash()
	for _, fd := range dirs {
		if fd.HasKind(directive.KindGoCgoLDFlag) {
			res.HasCgoLDFlag = true
			break
		}
	}
	res.ParseTypeTime = time.Since(res.Start)
	if req.ExportOnly {
		return res, nil
	}
	if req.exportHook != nil {
		if err := req.exportHook(res.ExportData, res.ExportHash); err != nil {
			return nil, err
		}
	}
	if req.HasAsm {
		res.AsmSigs = plan9asm.ExtractSigs(req.PkgPath, files, dirs, info, &spec)
		res.AsmGoAsmH = plan9asm.GenerateGoAsmHeader(tpkg)
		res.AsmSymAliases = plan9asm.ExtractSymAliases(dirs)
	}

	start := time.Now()
	res.Package, err = goir.BuildPackage(goir.BuildConfig{
		Dirs:          dirs,
		GOOS:          spec.GOOS,
		GOARCH:        spec.GOARCH,
		Scope:         req.Scope,
		GoWordSize:    spec.WordSize(),
		PhysAddrSize:  spec.PtrSize(),
		EmbedFiles:    req.Embeds,
		AsmGlobalDefs: req.AsmGlobalDefs,
		MaxInlineCost: req.MaxInlineCost,
		TrimPath:      req.TrimPath,
	}, tpkg, fset, files, info)
	if err != nil {
		return res, fmt.Errorf("goir %s: %w", req.PkgPath, err)
	}
	res.HasGCRoots = lower.HasGlobalGCRoots(res.Package)
	res.HasTypelinks = lower.HasTypelinks(res.Package)
	res.GoIRTime = time.Since(start)
	if req.SnapshotOnly {
		res.Snapshot, err = goir.EncodePackage(res.Package)
		if err != nil {
			return nil, err
		}
		res.Package = nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return res, nil
}

func newTypeInfo() *gotypes.Info {
	return &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
}

func (req *CompileRequest) validate() error {
	if req == nil || req.Target == nil || req.PkgPath == "" || len(req.Files) == 0 {
		return fmt.Errorf("compile: package path, target and files are required")
	}
	if req.ExportOnly && req.SnapshotOnly {
		return fmt.Errorf("compile: cannot request both export-only and snapshot-only output")
	}
	return nil
}
