package goir_test

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func buildWave4GoIRErr(t *testing.T, pkgPath, src string, embedFiles map[string][]byte) (*goir.Package, error) {
	t.Helper()
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	fd := directive.ParseFile(fset, file, spec.GOOS, spec.GOARCH, directive.ScopeUser)
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	tpkg, err := (&types.Config{
		Target:    spec,
		GoVersion: "go1.27",
		Scope:     directive.ScopeUser,
		Importer:  importer.Default(),
	}).Check(fset, pkgPath, []*ast.File{file}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Check: %v (diags: %v)", err, tpkg.Diagnostics())
	}
	return goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
		EmbedFiles:   embedFiles,
	}, tpkg, fset, []*ast.File{file}, info)
}

func buildWave4GoIR(t *testing.T, pkgPath, src string, embedFiles map[string][]byte) *goir.Package {
	t.Helper()
	pkg, err := buildWave4GoIRErr(t, pkgPath, src, embedFiles)
	if err != nil {
		t.Fatalf("goir.BuildPackage: %v", err)
	}
	if err := pkg.Verify(); err != nil {
		t.Fatalf("pkg.Verify: %v", err)
	}
	return pkg
}

func TestWave4Bucket1NilCheckElidedPtrComplitAndMapIndex(t *testing.T) {
	src := `package p

type Inner struct{ N int }
func (p *Inner) CheckNil() bool { return p == nil }
func (v Inner) ValMethod() int  { return v.N }

type Outer struct{ *Inner }
type OuterVal struct{ Inner }

type I interface{ M() }

type Pair struct{ A, B int }

func PromotedPtrMethod(o Outer) bool {
	return o.CheckNil()
}

func BoxPromotedOuter(o Outer) (interface{ CheckNil() bool }, interface{ ValMethod() int }, interface{ ValMethod() int }) {
	var a interface{ CheckNil() bool } = o
	var b interface{ ValMethod() int } = o
	var c interface{ ValMethod() int } = &o
	_ = Outer.CheckNil(o)
	_ = (*Outer).CheckNil(&o)
	_ = Outer.ValMethod(o)
	_ = (*Outer).ValMethod(&o)
	f := o.CheckNil
	_ = f()
	return a, b, c
}

func IfaceMethodVal(x I) func() {
	return x.M
}

func ElidedPtrComplit() []*Pair {
	return []*Pair{{1, 2}, {3, 4}}
}

func MapArrayElem(m map[int][2]int, k int) int {
	return m[k][1]
}
`
	pkg := buildWave4GoIR(t, "example.com/b1", src, nil)

	// 1. Promoted pointer-receiver method on embedded *Inner must NOT emit OpNilCheck
	// before calling (*Inner).CheckNil (calling a pointer method on nil *Inner is valid Go).
	fnProm := pkg.Func("example.com/b1.PromotedPtrMethod")
	if !fnProm.Valid() {
		t.Fatal("missing PromotedPtrMethod")
	}
	for bi := range fnProm.NumBlocks() {
		b := fnProm.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpNilCheck {
				t.Fatalf("PromotedPtrMethod unexpectedly emitted OpNilCheck:\n%s", fnProm.String())
			}
		}
	}

	// 2. Method value on interface (x.M) must emit OpNilCheck directly on the
	// interface value without an out-of-line OpIfaceType (runtime.itabType) call.
	fnMV := pkg.Func("example.com/b1.IfaceMethodVal")
	if !fnMV.Valid() {
		t.Fatal("missing IfaceMethodVal")
	}
	var sawIfaceType, sawIfaceNilCheck bool
	for bi := range fnMV.NumBlocks() {
		b := fnMV.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case goir.OpIfaceType:
				sawIfaceType = true
			case goir.OpNilCheck:
				if v.NumArgs() >= 1 && v.Arg(0).Type().Kind() == goir.TypeInterface {
					sawIfaceNilCheck = true
				}
			}
		}
	}
	if sawIfaceType || !sawIfaceNilCheck {
		t.Fatalf("IfaceMethodVal expected direct OpNilCheck(iface) without OpIfaceType (ifaceType=%v, ifaceNilCheck=%v)\n%s",
			sawIfaceType, sawIfaceNilCheck, fnMV.String())
	}

	// 3. ElidedPtrComplit must heap-allocate *Pair elements (OpHeapAlloc) instead of nil/zero pointer.
	fnComp := pkg.Func("example.com/b1.ElidedPtrComplit")
	if !fnComp.Valid() {
		t.Fatal("missing ElidedPtrComplit")
	}
	var allocCount int
	for bi := range fnComp.NumBlocks() {
		b := fnComp.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpHeapAlloc {
				allocCount++
			}
		}
	}
	if allocCount < 2 {
		t.Fatalf("ElidedPtrComplit expected >= 2 OpHeapAlloc for elided *Pair literals, got %d\n%s", allocCount, fnComp.String())
	}

	// 4. MapArrayElem must use OpMapLookup (not taking address of map index directly).
	fnMap := pkg.Func("example.com/b1.MapArrayElem")
	if !fnMap.Valid() {
		t.Fatal("missing MapArrayElem")
	}
	var sawMapLookup bool
	for bi := range fnMap.NumBlocks() {
		b := fnMap.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpMapLookup {
				sawMapLookup = true
			}
		}
	}
	if !sawMapLookup {
		t.Fatalf("MapArrayElem missing OpMapLookup:\n%s", fnMap.String())
	}
}

func TestWave4Bucket3EmbedVarSymAndPatternMatching(t *testing.T) {
	src := `package p

import "embed"

//go:embed data/a.txt
var textStr string

//go:embed data/a.txt
var textBytes []byte

//go:embed missing.txt
var missingStr string

//go:embed data
var dirFS embed.FS

//go:embed all:data
var allFS embed.FS

//go:embed ../escape.txt
var badPatFS embed.FS

func Keep() (string, []byte, string, embed.FS, embed.FS, embed.FS) {
	return textStr, textBytes, missingStr, dirFS, allFS, badPatFS
}
`
	files := map[string][]byte{
		"data/a.txt":        []byte("hello"),
		"data/.hidden.txt":  []byte("secret"),
		"data/_ignored.txt": []byte("under"),
		"data/sub/b.txt":    []byte("nested"),
	}
	pkg := buildWave4GoIR(t, "example.com/b3", src, files)

	var dirFiles, allFiles []string
	seenBlobSyms := make(map[string]bool)
	for i := range pkg.NumEmbeds() {
		eb := pkg.Embed(i)
		if eb.Sym == eb.VarSym {
			t.Fatalf("embed blob %q collides with VarSym %q", eb.Sym, eb.VarSym)
		}
		if seenBlobSyms[eb.Sym] {
			t.Fatalf("duplicate embed blob sym %q", eb.Sym)
		}
		seenBlobSyms[eb.Sym] = true
		switch eb.VarSym {
		case "example.com/b3.dirFS":
			dirFiles = append(dirFiles, eb.Name)
		case "example.com/b3.allFS":
			allFiles = append(allFiles, eb.Name)
		}
	}
	if strings.Join(dirFiles, ",") != "data/a.txt,data/sub/b.txt" {
		t.Fatalf("dirFS matched = %v, want [data/a.txt data/sub/b.txt]", dirFiles)
	}
	if strings.Join(allFiles, ",") != "data/.hidden.txt,data/_ignored.txt,data/a.txt,data/sub/b.txt" {
		t.Fatalf("allFS matched = %v, want all 4 files", allFiles)
	}
}

func TestWave4Bucket4GenericMethodsGo127(t *testing.T) {
	src := `package p

type Scale struct{ Factor int64 }

func (s *Scale) Mul[T ~int | ~int64](v T) T {
	return v * T(s.Factor)
}

type Box[A any] struct{ V A }

func (b Box[A]) Map[B any](f func(A) B) Box[B] {
	return Box[B]{V: f(b.V)}
}

func (b Box[A]) Pair[B, C any](x B, y C) (A, B, C) {
	return b.V, x, y
}

func Exercise() (int, int64) {
	sc := &Scale{Factor: 3}
	a := sc.Mul[int](7)
	b := sc.Mul(int64(9))
	mv := sc.Mul[int]
	a += mv(2)
	me := (*Scale).Mul[int64]
	b += me(sc, 4)
	b += (*Scale).Mul[int64](sc, 5)
	a += (*Scale).Mul(sc, 6)

	bx := Box[int]{V: a}
	mapped := bx.Map(func(x int) int64 { return int64(x) + b })
	mapped2 := Box[int].Map[int64](bx, func(x int) int64 { return int64(x) })
	// Pointer-receiver auto-deref method expression on 2-type-arg generic method.
	pairExpr := (*Box[int]).Pair[int64, bool]
	_, pv, _ := pairExpr(&bx, 1, true)
	defer sc.Mul(int64(1))
	defer sc.Mul[int](2)
	go sc.Mul[int64](3)
	return a, mapped.V + mapped2.V + pv
}
`
	pkg := buildWave4GoIR(t, "example.com/b4", src, nil)

	wantSyms := []string{
		"(*example.com/b4.Scale).Mul[int]",
		"(*example.com/b4.Scale).Mul[int64]",
		"(example.com/b4.Box[int]).Map[int64]",
	}
	for _, sym := range wantSyms {
		fn := pkg.Func(sym)
		if !fn.Valid() || !fn.IsDefined() {
			t.Fatalf("missing instantiated generic method %q", sym)
		}
	}
}

func TestWave4FieldValIndexCallsAndEmbedErrors(t *testing.T) {
	// 1. Struct field holding slice/array/map of functions and direct func field
	// (Selections[sel].Kind() == FieldVal) must lower via OpCallIndirect, never dropped.
	src := `package p

type Holder struct {
	fns  []func(int) int
	farr [2]func(int) int
	fmap map[string]func(int) int
	fn   func(int) int
}

type Wrap[T any] struct{ V T }

func CallFieldVals(h Holder) int {
	a := h.fns[0](7)
	b := h.farr[1](5)
	c := h.fmap["k"](9)
	d := h.fn(3)
	defer h.fns[0](1)
	var w Wrap[chan (<-chan int)]
	_ = w
	return a + b + c + d
}
`
	pkg := buildWave4GoIR(t, "example.com/fv", src, nil)
	fn := pkg.Func("example.com/fv.CallFieldVals")
	if !fn.Valid() {
		t.Fatal("missing CallFieldVals")
	}
	var indirectCalls, deferPushes int
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			switch b.Value(vi).Op() {
			case goir.OpCallIndirect:
				indirectCalls++
			case goir.OpDeferPush:
				deferPushes++
			}
		}
	}
	if indirectCalls != 4 || deferPushes != 1 {
		t.Fatalf("CallFieldVals got indirectCalls=%d deferPushes=%d, want 4/1:\n%s",
			indirectCalls, deferPushes, fn.String())
	}
	var sawChanParen bool
	for i := range pkg.NumTypes() {
		if strings.Contains(pkg.Type(goir.TypeID(i+1)).Name(), "Wrap[chan (<-chan int)]") {
			sawChanParen = true
			break
		}
	}
	if !sawChanParen {
		t.Fatal("expected Wrap[chan (<-chan int)] canonical type name with parenthesized recv chan")
	}

	// 2. Multi-file //go:embed into string or []byte must return an error.
	multiFiles := map[string][]byte{
		"data/a.txt": []byte("a"),
		"data/b.txt": []byte("b"),
	}
	for _, tc := range []struct {
		name string
		src  string
		want string
	}{
		{
			name: "multi_string",
			src:  "package p\nimport _ \"embed\"\n//go:embed data/*.txt\nvar s string\n",
			want: "multiple files",
		},
		{
			name: "multi_bytes",
			src:  "package p\nimport _ \"embed\"\n//go:embed data/*.txt\nvar b []byte\n",
			want: "multiple files",
		},
		{
			name: "unsupported_type",
			src:  "package p\nimport _ \"embed\"\n//go:embed data/a.txt\nvar n int\n",
			want: "cannot apply",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := buildWave4GoIRErr(t, "example.com/bad/"+tc.name, tc.src, multiFiles)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("BuildPackage(%s) err = %v, want substring %q", tc.name, err, tc.want)
			}
		})
	}
}
