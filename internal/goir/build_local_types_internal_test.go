package goir

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func TestIndexLocalNamedTypesAvoidsRedundantInspect(t *testing.T) {
	src := `package localidx

func init() {
	type initLocal struct{ a int }
	_ = initLocal{a: 1}
}

var varFn = func() int {
	type varLocal struct{ v int }
	return varLocal{v: 2}.v
}

func Regular() int {
	type regLocal struct{ x int }
	fn := func() int {
		type innerLocal struct{ y int }
		return innerLocal{y: 3}.y
	}
	return regLocal{x: fn()}.x
}

func Gen[T any](v T) T {
	type genLocal struct{ val T }
	return genLocal{val: v}.val
}

func UseGen() (int, string) {
	return Gen[int](1), Gen[string]("ok")
}
`
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	dirs := []*directive.FileDirectives{directive.ParseFile(fset, file, spec.GOOS, spec.GOARCH, directive.ScopeUser)}
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
	tpkg, err := (&types.Config{Target: spec, Scope: directive.ScopeUser, GoVersion: "go1.24"}).Check(fset, "example.com/localidx", []*ast.File{file}, dirs, info)
	if err != nil {
		t.Fatalf("types.Check: %v", err)
	}

	b := &pkgBuilder{
		cfg: BuildConfig{
			Dirs:         dirs,
			GOOS:         spec.GOOS,
			GOARCH:       spec.GOARCH,
			Scope:        directive.ScopeUser,
			GoWordSize:   spec.WordSize(),
			PhysAddrSize: spec.PtrSize(),
		},
		tpkg:              tpkg,
		rawPkg:            tpkg.GoPackage(),
		fset:              fset,
		files:             []*ast.File{file},
		dirs:              dirs,
		info:              info,
		pkg:               NewPackage("example.com/localidx", spec.WordSize(), spec.PtrSize()),
		symCache:          make(map[string]SymID),
		funcDecls:         make(map[*gotypes.Func]*ast.FuncDecl),
		funcPolicy:        make(map[*gotypes.Func]FuncPolicy),
		varExprs:          make(map[*gotypes.Var]ast.Expr),
		staticInitVars:    make(map[*gotypes.Var]bool),
		funcSyms:          make(map[*gotypes.Func]string),
		globalSyms:        make(map[*gotypes.Var]string),
		instQueued:        make(map[string]bool),
		thunkEmitted:      make(map[string]bool),
		boxedConcrete:     make(map[TypeID]gotypes.Type),
		boxedTargets:      make(map[boxedPair]struct{}),
		globalInitRefs:    make(map[string][]string),
		maxInlineCost:     defaultInlineCostLimit,
		genericDecls:      make(map[*gotypes.Func]*ast.FuncDecl),
		extGenericUnits:   make(map[string]*extGenericUnit),
		extGenericFailed:  make(map[string]bool),
		localNamedScope:   make(map[*gotypes.TypeName]string),
		localSubstNamed:   make(map[localSubstKey]*gotypes.Named),
		indexedLocalTypes: make(map[*ast.BlockStmt]bool),
		fileByTokFile:     make(map[*token.File]*ast.File, 1),
	}
	b.importedPkgs = collectImportedPackages(b.rawPkg)
	b.types = newTypeLowerer(b)
	if err := b.build(); err != nil {
		t.Fatalf("build failed: %v", err)
	}

	// Expected ast.Inspect count: 1 (init) + 1 (varFn expr) + 1 (Regular) + 1 (Gen) + 1 (UseGen) = 5.
	// Neither buildFuncBody (for Regular/init/UseGen/nested FuncLit/varFn FuncLit)
	// nor repeated buildGenericInst (for Gen[int] and Gen[string]) may re-walk any body.
	const wantInspects = 5
	if b.localTypeInspects != wantInspects {
		t.Fatalf("localTypeInspects = %d, want %d (redundant ast.Inspect walks detected)", b.localTypeInspects, wantInspects)
	}
}
