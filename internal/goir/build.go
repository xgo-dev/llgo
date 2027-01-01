package goir

import (
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/types"
)

// GenericSourceProvider optionally supplies canonical generic source files
// for an imported package path when instantiating cross-package generic
// functions or methods. When nil (or when it returns (_, false)), BuildPackage
// falls back to L1 ExportData generic bodies recorded on tpkg.
type GenericSourceProvider func(pkgPath string) (*types.GenericPackage, bool)

// BuildConfig configures canonical GoIR construction from a checked
// *types.Package, parsed *ast.File set, and *gotypes.Info.
//
// GoIR construction intentionally ignores binary-specific flags such as
// `-ldflags -X` so the resulting frozen *goir.Package and L2 *RawSummary stay
// 100% shared across builds with different `-X` overrides.
type BuildConfig struct {
	// Dirs optionally supplies pre-parsed per-file directives matching files.
	// When nil, BuildPackage invokes directive.ParseFile using GOOS/GOARCH/Scope.
	Dirs []*directive.FileDirectives

	GOOS   string
	GOARCH string
	Scope  directive.PackageScope

	// Optional target pointer/word widths (4 or 8). When 0, inferred from tpkg.
	GoWordSize   int64
	PhysAddrSize int64

	// Optional static payloads for //go:embed patterns (keyed by embed pattern/name).
	EmbedFiles map[string][]byte

	// Optional inline cost ceiling for RawSummary.InlineCandidate (0 uses default 80).
	MaxInlineCost int32

	// Optional provider for cross-package generic package sources (falling back
	// to L1 ExportData generic bodies carried on tpkg).
	GenericSourceProvider GenericSourceProvider

	// Optional Plan 9 assembly GLOBL symbol names defined in sibling .s files.
	// Uninitialized Go package-level stub vars matching these names are emitted
	// as external declarations so the linker resolves them to the .s definitions.
	AsmGlobalDefs []string

	// Optional Go-style trimpath rules ("prefix=>replacement;prefix2=>replacement2")
	// applied to recorded source paths (SrcLoc and llgo.file).
	TrimPath string
}

const defaultInlineCostLimit int32 = 80

// BuildPackage lowers a type-checked package into a verified, frozen canonical
// *goir.Package with an accurate *RawSummary.
func BuildPackage(
	cfg BuildConfig,
	tpkg *types.Package,
	fset *token.FileSet,
	files []*ast.File,
	info *gotypes.Info,
) (*Package, error) {
	if tpkg == nil || tpkg.GoPackage() == nil {
		return nil, fmt.Errorf("goir: BuildPackage requires a non-nil checked *types.Package")
	}
	if info == nil {
		return nil, fmt.Errorf("goir: BuildPackage requires a non-nil *gotypes.Info")
	}
	if fset == nil {
		fset = token.NewFileSet()
	}

	ws, as := inferTargetWidths(cfg, tpkg)
	pkgPath := tpkg.Path()
	pkg := NewPackage(pkgPath, ws, as)

	dirs := cfg.Dirs
	if dirs == nil && len(files) > 0 {
		dirs = make([]*directive.FileDirectives, len(files))
		for i, f := range files {
			if f != nil {
				dirs[i] = directive.ParseFile(fset, f, cfg.GOOS, cfg.GOARCH, cfg.Scope)
			}
		}
	}

	b := &pkgBuilder{
		cfg:                cfg,
		tpkg:               tpkg,
		rawPkg:             tpkg.GoPackage(),
		fset:               fset,
		files:              files,
		dirs:               dirs,
		info:               info,
		pkg:                pkg,
		symCache:           make(map[string]SymID),
		funcDecls:          make(map[*gotypes.Func]*ast.FuncDecl),
		funcPolicy:         make(map[*gotypes.Func]FuncPolicy),
		varExprs:           make(map[*gotypes.Var]ast.Expr),
		varEmbeds:          make(map[*gotypes.Var][]string),
		staticInitVars:     make(map[*gotypes.Var]bool),
		staticVarPayloads:  make(map[*gotypes.Var]staticGlobalPayload),
		staticCstrSyms:     make(map[string]string),
		mapInitHelpers:     make(map[mapInitHelperKey]string),
		funcSyms:           make(map[*gotypes.Func]string),
		globalSyms:         make(map[*gotypes.Var]string),
		instQueued:         make(map[string]bool),
		thunkEmitted:       make(map[string]bool),
		boxedConcrete:      make(map[TypeID]gotypes.Type),
		boxedTargets:       make(map[boxedPair]struct{}),
		funcBoxedConcretes: make(map[string][]gotypes.Type),
		globalInitRefs:     make(map[string][]string),
		maxInlineCost:      cfg.MaxInlineCost,
		genericDecls:       make(map[*gotypes.Func]*ast.FuncDecl),
		extGenericUnits:    make(map[string]*extGenericUnit),
		extGenericFailed:   make(map[string]bool),
		localNamedScope:    make(map[*gotypes.TypeName]string),
		localNamedGen:      make(map[*gotypes.TypeName]int),
		localSubstNamed:    make(map[localSubstKey]*gotypes.Named),
		indexedLocalTypes:  make(map[*ast.BlockStmt]bool),
		fileByTokFile:      make(map[*token.File]*ast.File, len(files)),
		trimRules:          parseTrimPath(cfg.TrimPath),
		trimmedFiles:       make(map[string]string, max(len(files), 4)),
		varBuiltins:        tpkg.VarBuiltins(),
	}
	if len(b.varBuiltins) > 0 {
		b.varBuiltinByName = make(map[varBuiltinKey]directive.BuiltinOp, len(b.varBuiltins))
		for v, op := range b.varBuiltins {
			if v != nil && v.Pkg() != nil {
				b.varBuiltinByName[varBuiltinKey{pkgPath: v.Pkg().Path(), name: v.Name()}] = op
			}
		}
	}
	for _, f := range files {
		if f != nil && f.Pos().IsValid() {
			if tf := fset.File(f.Pos()); tf != nil {
				b.fileByTokFile[tf] = f
			}
		}
	}
	b.importedPkgs = collectImportedPackages(b.rawPkg)
	// Seed declared Go package names for this package and its direct imports so
	// downstream RTTI formatting preserves package declarations that differ from
	// their import-path basename.
	b.recordGoPkgName(b.rawPkg)
	for _, imp := range b.rawPkg.Imports() {
		b.recordGoPkgName(imp)
	}
	for path, imp := range b.importedPkgs {
		if imp != nil && imp.Name() != "" && imp.Name() != defaultPkgShortName(path) {
			b.pkg.SetPkgName(path, imp.Name())
		}
	}
	if b.maxInlineCost <= 0 {
		b.maxInlineCost = defaultInlineCostLimit
	}
	b.types = newTypeLowerer(b)

	if err := b.build(); err != nil {
		return nil, err
	}
	return pkg, nil
}

func inferTargetWidths(cfg BuildConfig, tpkg *types.Package) (wordSize, addrSize int64) {
	wordSize = cfg.GoWordSize
	if wordSize == 0 {
		if sz := tpkg.Type(gotypes.Typ[gotypes.Int]).Size(); sz == 4 || sz == 8 {
			wordSize = sz
		} else {
			wordSize = 8
		}
	}
	addrSize = cfg.PhysAddrSize
	if addrSize == 0 {
		if cfg.GOARCH == "wasm" {
			addrSize = 4
		} else {
			addrSize = wordSize
		}
	}
	if addrSize > wordSize {
		addrSize = wordSize
	}
	return wordSize, addrSize
}

type boxedPair struct {
	concrete TypeID
	iface    TypeID
}

type pendingInst struct {
	sym           string
	origFunc      *gotypes.Func
	decl          *ast.FuncDecl
	info          *gotypes.Info             // nil => b.info (same-package generic)
	fset          *token.FileSet            // nil => b.fset (same-package generic)
	fileByTokFile map[*token.File]*ast.File // nil => b.fileByTokFile (same-package generic)
	goVersion     string
	isExternal    bool
	typeArgs      []gotypes.Type
	sig           *gotypes.Signature
	linkOnce      bool
}

type pkgBuilder struct {
	cfg    BuildConfig
	tpkg   *types.Package
	rawPkg *gotypes.Package
	fset   *token.FileSet
	files  []*ast.File
	dirs   []*directive.FileDirectives
	info   *gotypes.Info
	pkg    *Package
	types  *typeLowerer

	symCache map[string]SymID

	// Package declaration index (built deterministically in file/decl order).
	funcDecls    map[*gotypes.Func]*ast.FuncDecl
	funcOrder    []*gotypes.Func
	initDecls    []*ast.FuncDecl
	initSyms     []string
	funcPolicy   map[*gotypes.Func]FuncPolicy
	genericDecls map[*gotypes.Func]*ast.FuncDecl

	varExprs           map[*gotypes.Var]ast.Expr
	varEmbeds          map[*gotypes.Var][]string
	staticInitVars     map[*gotypes.Var]bool
	staticVarPayloads  map[*gotypes.Var]staticGlobalPayload
	staticCstrSyms     map[string]string
	mapInitHelpers     map[mapInitHelperKey]string
	staticInitCount    int
	staticFuncCount    int
	staticFuncLits     []pendingStaticFuncLit
	staticMethodThunks []pendingStaticMethodThunk
	staticFuncValSigs  []pendingStaticFuncValSig
	staticIface        staticIfaceState
	zerobaseEmitted    bool
	varOrder           []*gotypes.Var
	funcSyms           map[*gotypes.Func]string
	globalSyms         map[*gotypes.Var]string

	// Generic instantiations discovered while lowering (local and cross-package).
	instQueue        []pendingInst
	instQueued       map[string]bool
	importedPkgs     map[string]*gotypes.Package
	extGenericUnits  map[string]*extGenericUnit
	extGenericFailed map[string]bool
	extGenericErr    error

	// Synthesized method-expression / method-value / defer helper thunks.
	thunkEmitted map[string]bool

	// Local named types declared inside functions (keyed to enclosing function symbol).
	localTypeGen      int
	localNamedScope   map[*gotypes.TypeName]string
	localNamedGen     map[*gotypes.TypeName]int
	localSubstNamed   map[localSubstKey]*gotypes.Named
	indexedLocalTypes map[*ast.BlockStmt]bool
	localTypeInspects int
	curGenScope       *gotypes.Scope
	curGenTypeArgs    []gotypes.Type
	fileByTokFile     map[*token.File]*ast.File
	inExternalGeneric bool
	curGoVersion      string
	selectCaseTID     TypeID
	mapIterBufTID     TypeID

	// Pre-parsed trimpath rules, normalized filename cache, and var-builtin index.
	trimRules        []trimPathRule
	trimmedFiles     map[string]string
	varBuiltins      map[*gotypes.Var]directive.BuiltinOp
	varBuiltinByName map[varBuiltinKey]directive.BuiltinOp

	// Summary tracking collected during AST->GoIR lowering.
	boxedConcrete      map[TypeID]gotypes.Type
	boxedTargets       map[boxedPair]struct{}
	funcBoxedConcretes map[string][]gotypes.Type
	globalInitRefs     map[string][]string
	initStmts          []InitStmtSummary
	hasCCallback       bool
	maxInlineCost      int32
}

func (b *pkgBuilder) recordGoPkgName(gp *gotypes.Package) {
	if gp == nil {
		return
	}
	path, name := gp.Path(), gp.Name()
	if path != "" && name != "" {
		b.pkg.SetPkgName(path, name)
	}
}

func (b *pkgBuilder) recordTypePkgNames(t gotypes.Type, seen map[gotypes.Type]bool) {
	if t == nil {
		return
	}
	u := gotypes.Unalias(t)
	if seen != nil && seen[u] {
		return
	}
	if seen == nil {
		seen = make(map[gotypes.Type]bool, 4)
	}
	seen[u] = true
	switch x := u.(type) {
	case *gotypes.Named:
		if obj := x.Obj(); obj != nil {
			b.recordGoPkgName(obj.Pkg())
		}
		if targs := x.TypeArgs(); targs != nil {
			for i := range targs.Len() {
				b.recordTypePkgNames(targs.At(i), seen)
			}
		}
	case *gotypes.Pointer:
		b.recordTypePkgNames(x.Elem(), seen)
	case *gotypes.Slice:
		b.recordTypePkgNames(x.Elem(), seen)
	case *gotypes.Array:
		b.recordTypePkgNames(x.Elem(), seen)
	case *gotypes.Map:
		b.recordTypePkgNames(x.Key(), seen)
		b.recordTypePkgNames(x.Elem(), seen)
	case *gotypes.Chan:
		b.recordTypePkgNames(x.Elem(), seen)
	case *gotypes.Struct:
		for i := range x.NumFields() {
			f := x.Field(i)
			b.recordGoPkgName(f.Pkg())
			b.recordTypePkgNames(f.Type(), seen)
		}
	case *gotypes.Interface:
		for i := range x.NumMethods() {
			m := x.Method(i)
			b.recordGoPkgName(m.Pkg())
			b.recordTypePkgNames(m.Type(), seen)
		}
	case *gotypes.Signature:
		if p := x.Params(); p != nil {
			for i := range p.Len() {
				b.recordTypePkgNames(p.At(i).Type(), seen)
			}
		}
		if r := x.Results(); r != nil {
			for i := range r.Len() {
				b.recordTypePkgNames(r.At(i).Type(), seen)
			}
		}
	}
}

func (b *pkgBuilder) internSym(s string) SymID {
	if id, ok := b.symCache[s]; ok {
		return id
	}
	id := b.pkg.AddSymbol(s)
	b.symCache[s] = id
	return id
}

func (b *pkgBuilder) build() error {
	// 1. Index package declarations, directives, and package-level policies,
	// and validate standalone //export and directive misannotations.
	b.indexDeclarations()
	if err := b.validateDirectExports(); err != nil {
		return err
	}
	if err := b.validateMisannotations(); err != nil {
		return err
	}

	// 2. Register package-level globals (and //go:embed blobs) with exact static initializers.
	if err := b.registerGlobals(); err != nil {
		return err
	}

	// 3. Lower non-generic package functions and methods: defined bodies first so
	// same-package bodyless //go:linkname and //llgo:link aliases never shadow a
	// local definition (such as //export symbols also referenced via import "C").
	isExternalLinkDecl := func(fn *gotypes.Func, decl *ast.FuncDecl) bool {
		if decl == nil || decl.Body == nil {
			return true
		}
		if obj := b.tpkg.Object(fn); obj != nil {
			if ls, ok := obj.LinkSpec(); ok && ls.IsPullOnly {
				return true
			}
		}
		return false
	}
	for _, fn := range b.funcOrder {
		decl := b.funcDecls[fn]
		if isExternalLinkDecl(fn, decl) {
			continue
		}
		if err := b.buildFuncDecl(fn, decl, b.funcSym(fn), fn.Type().(*gotypes.Signature), nil); err != nil {
			return err
		}
	}
	for _, fn := range b.funcOrder {
		decl := b.funcDecls[fn]
		if !isExternalLinkDecl(fn, decl) {
			continue
		}
		if err := b.buildFuncDecl(fn, decl, b.funcSym(fn), fn.Type().(*gotypes.Signature), nil); err != nil {
			return err
		}
	}

	// 3.5. Materialize static-initializer function literals and method-expression thunks.
	if err := b.materializeStaticInitFuncs(); err != nil {
		return err
	}

	// 4. Lower source `func init()` declarations in exact source order.
	for i, decl := range b.initDecls {
		sym := fmt.Sprintf("%s.init#%d", b.pkg.PkgPath(), i+1)
		b.initSyms = append(b.initSyms, sym)
		sig := gotypes.NewSignatureType(nil, nil, nil, nil, nil, false)
		if err := b.buildFuncBody(sym, sig, decl, nil, b.basePkgPolicy(), nil, nil); err != nil {
			return err
		}
	}

	// 5. Synthesize canonical `pkg.init` (var initializers in info.InitOrder + source init#k calls).
	if len(b.info.InitOrder) > 0 || len(b.initSyms) > 0 {
		if err := b.buildPkgInit(); err != nil {
			return err
		}
	}

	// 6. Drain generic function/method instantiations and any static-literal
	// method-expression thunks discovered while lowering functions or pkg.init.
	b.collectTopLevelInstances()
	for i := 0; ; {
		if err := b.materializeStaticInitFuncs(); err != nil {
			return err
		}
		if i >= len(b.instQueue) {
			break
		}
		inst := b.instQueue[i]
		i++
		if b.pkg.Func(inst.sym).Valid() {
			continue
		}
		if err := b.buildGenericInst(inst); err != nil {
			return err
		}
	}
	if b.extGenericErr != nil {
		return b.extGenericErr
	}

	// 6.5. Synthesize promoted method wrappers for boxed structs with embedded
	// fields (and declare promoted targets for package structs), then drain any
	// remaining forward-declared types queued by lowerFuncSig.
	b.synthesizeBoxedPromotedMethods()
	b.types.drainPending()

	// 6.6. Validate direct //go:nosplit blocking/suspend prohibitions.
	if err := b.validateDirectNoSplitSuspend(); err != nil {
		return err
	}

	// 7. Compute real canonical RawSummary and attach it to Package.
	summary := b.buildRawSummary()
	b.pkg.setOwnedSummary(summary)

	// 8. Strictly verify all GoIR, CFG, SSA, call, and memory invariants and freeze.
	if err := b.pkg.VerifyAndFreeze(); err != nil {
		return fmt.Errorf("goir: BuildPackage(%s) verification failed: %w", b.pkg.PkgPath(), err)
	}
	return nil
}

func (b *pkgBuilder) basePkgPolicy() FuncPolicy {
	var pol FuncPolicy
	if b.pkg.Policy().SuppressLoopPreempt() {
		pol |= PolicyNoLoopPreempt
	}
	if b.pkg.Policy().SkipCrossPkgInline() {
		pol |= PolicySkipCrossInl
	}
	return pol
}

func (b *pkgBuilder) indexDeclarations() {
	dirByNode := make(map[ast.Node][]directive.Directive)
	for _, fd := range b.dirs {
		if fd == nil {
			continue
		}
		for _, d := range fd.All() {
			if d.Target != nil {
				dirByNode[d.Target] = append(dirByNode[d.Target], d)
			}
		}
	}

	varLocalSeen := make(map[string]int)
	for _, file := range b.files {
		if file == nil {
			continue
		}
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Name == nil {
					continue
				}
				if d.Recv == nil && d.Name.Name == "init" {
					b.initDecls = append(b.initDecls, d)
					b.indexLocalNamedTypes(d.Body, fmt.Sprintf("%s.init#%d", b.pkg.PkgPath(), len(b.initDecls)))
					continue
				}
				if d.Name.Name == "_" {
					continue
				}
				fn, ok := b.info.Defs[d.Name].(*gotypes.Func)
				if !ok || fn == nil {
					continue
				}
				b.funcDecls[fn] = d
				pol := b.basePkgPolicy()
				for _, dr := range dirByNode[d] {
					switch dr.Kind {
					case directive.KindGoNoInline:
						pol |= PolicyNoInline
					case directive.KindGoNoSplit:
						pol |= PolicyNoSplit | PolicyNoLoopPreempt
					case directive.KindGoNoRace:
						pol |= PolicyNoRace
					case directive.KindGoNoEscape:
						pol |= PolicyNoEscape
					case directive.KindGoUintptrEscapes, directive.KindGoUintptrKeepAlive:
						pol |= PolicyUintptrEscapes
					case directive.KindLLGoNonBlocking:
						pol |= PolicyNonBlocking
					case directive.KindGoExport, directive.KindGoWasmExport:
						pol |= PolicyExported
					case directive.KindLLGoInternalWeak:
						pol |= PolicyWeak
					case directive.KindGoNoInterface:
						if d.Recv != nil {
							pol |= PolicyNoInterface
						}
					case directive.KindGoNoWriteBarrier:
						pol |= PolicyNoWriteBarrier | PolicyNoLoopPreempt
					case directive.KindGoNoWriteBarrierRec:
						pol |= PolicyNoWriteBarrier | PolicyNoWriteBarrierRec | PolicyNoLoopPreempt
					case directive.KindGoYesWriteBarrierRec:
						pol |= PolicyYesWriteBarrierRec
					case directive.KindGoSystemStack:
						pol |= PolicyNoLoopPreempt
					}
				}
				if b.cfg.Scope == directive.ScopeStdPatch && b.rawPkg.Path() == "syscall" && d.Recv == nil {
					// Go stdlib syscall post-fork child functions must never receive
					// TSan instrumentation or cooperative loop preemption polls (e.g.
					// doCheckClonePidfd and capToIndex/capToMask lack //go:norace, and
					// forkAndExecInChild1/doCheckClonePidfd loops run in the raw child).
					switch d.Name.Name {
					case "forkAndExecInChild", "forkAndExecInChild1", "doCheckClonePidfd", "capToIndex", "capToMask":
						pol |= PolicyNoRace | PolicyNoLoopPreempt
					}
				}
				if obj := b.tpkg.Object(fn); obj != nil {
					if obj.IsNonBlocking() {
						pol |= PolicyNonBlocking
					}
					if obj.IsNoEscape() {
						pol |= PolicyNoEscape
					}
					if ls, ok := obj.LinkSpec(); ok && ls.IsExport {
						pol |= PolicyExported
					}
					if obj.IsWeak() {
						pol |= PolicyWeak
					}
					if obj.IsNoInterface() {
						pol |= PolicyNoInterface
					}
				}
				if pol&PolicyExported != 0 {
					b.hasCCallback = true
				}
				b.funcPolicy[fn] = pol

				b.indexLocalNamedTypes(d.Body, b.funcSym(fn))
				if isGenericFuncDecl(fn, d) {
					b.genericDecls[fn] = d
					continue
				}
				b.funcOrder = append(b.funcOrder, fn)

			case *ast.GenDecl:
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok || d.Tok != token.VAR {
						continue
					}
					for _, valExpr := range vs.Values {
						b.indexLocalNamedTypesNode(valExpr, b.pkg.PkgPath()+".init", varLocalSeen)
					}
					for i, ident := range vs.Names {
						if ident.Name == "_" {
							continue
						}
						v, ok := b.info.Defs[ident].(*gotypes.Var)
						if !ok || v == nil {
							continue
						}
						if len(vs.Values) == len(vs.Names) {
							b.varExprs[v] = vs.Values[i]
						}
						b.varOrder = append(b.varOrder, v)
					}
					// Record any //go:embed directives attached to this ValueSpec.
					for _, dr := range dirByNode[vs] {
						if dr.Kind == directive.KindGoEmbed && len(vs.Names) == 1 {
							if v, ok := b.info.Defs[vs.Names[0]].(*gotypes.Var); ok && v != nil {
								b.varEmbeds[v] = append(b.varEmbeds[v], dr.Patterns...)
							}
						}
					}
				}
			}
		}
	}
}

func (b *pkgBuilder) indexLocalNamedTypes(body *ast.BlockStmt, funcSym string) {
	if body == nil || b.indexedLocalTypes[body] {
		return
	}
	b.indexedLocalTypes[body] = true
	b.indexLocalNamedTypesNode(body, funcSym, make(map[string]int))
}

func (b *pkgBuilder) indexLocalNamedTypesNode(root ast.Node, funcSym string, seen map[string]int) {
	if root == nil {
		return
	}
	b.localTypeInspects++
	ast.Inspect(root, func(n ast.Node) bool {
		if fl, ok := n.(*ast.FuncLit); ok && fl.Body != nil {
			b.indexedLocalTypes[fl.Body] = true
			return true
		}
		ts, ok := n.(*ast.TypeSpec)
		if !ok || ts.Name == nil || ts.Assign.IsValid() {
			return true
		}
		if tn, ok := b.info.Defs[ts.Name].(*gotypes.TypeName); ok && tn != nil {
			if _, exists := b.localNamedScope[tn]; exists {
				return true
			}
			b.localTypeGen++
			gen := b.localTypeGen
			b.localNamedGen[tn] = gen
			tnPkgPath := b.pkg.PkgPath()
			if tn.Pkg() != nil && tn.Pkg().Path() != "" {
				tnPkgPath = tn.Pkg().Path()
			}
			b.localNamedScope[tn] = formatLocalTypeName(tnPkgPath, tn.Name(), nil, nil, gen)
		}
		return true
	})
}

func isGenericFuncDecl(fn *gotypes.Func, decl *ast.FuncDecl) bool {
	if decl != nil && decl.Type != nil && decl.Type.TypeParams != nil && decl.Type.TypeParams.NumFields() > 0 {
		return true
	}
	if sig, ok := fn.Type().(*gotypes.Signature); ok {
		if sig.TypeParams().Len() > 0 || sig.RecvTypeParams().Len() > 0 {
			return true
		}
	}
	return false
}

func (b *pkgBuilder) globalSym(v *gotypes.Var) string {
	if v == nil {
		return ""
	}
	if s, ok := b.globalSyms[v]; ok {
		return s
	}
	if obj := b.lookupObject(v); obj != nil {
		if ls, ok := obj.LinkSpec(); ok && ls.TargetSym != "" {
			b.globalSyms[v] = ls.TargetSym
			return ls.TargetSym
		}
	}
	pkgPath := ""
	if v.Pkg() != nil {
		pkgPath = v.Pkg().Path()
	}
	sym := v.Name()
	if pkgPath != "" {
		sym = pkgPath + "." + v.Name()
	}
	b.globalSyms[v] = sym
	return sym
}

func (b *pkgBuilder) funcSym(fn *gotypes.Func) string {
	if fn == nil {
		return ""
	}
	if s, ok := b.funcSyms[fn]; ok {
		return s
	}
	if _, ok := b.isForeignNonVariadicMethod(fn); ok {
		sym := canonicalFuncSym(fn)
		b.funcSyms[fn] = sym
		return sym
	}
	if obj := b.lookupObject(fn); obj != nil {
		if ls, ok := obj.LinkSpec(); ok {
			switch {
			case ls.WasmModule != "" && ls.WasmName != "":
				s := ls.WasmModule + "." + ls.WasmName
				b.funcSyms[fn] = s
				return s
			case ls.TargetSym != "":
				s := canonicalLinkTargetForFunc(ls.Origin, ls.TargetSym, fn)
				b.funcSyms[fn] = s
				return s
			}
		}
	}
	sym := canonicalFuncSym(fn)
	b.funcSyms[fn] = sym
	return sym
}
