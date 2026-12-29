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

func buildTestPkgInternal(t *testing.T, pkgPath, src string) *Package {
	t.Helper()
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
	tpkg, err := (&types.Config{
		Target:    spec,
		Scope:     directive.ScopeUser,
		GoVersion: "go1.24",
	}).Check(fset, pkgPath, []*ast.File{file}, dirs, info)
	if err != nil {
		t.Fatalf("types.Check: %v", err)
	}
	pkg, err := BuildPackage(BuildConfig{
		Dirs:         dirs,
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("BuildPackage: %v", err)
	}
	return pkg
}

func TestFuncBodyHasherMatchesStandalone(t *testing.T) {
	src := `package p

type Node struct {
	Next   *Node
	Other  *Other
	Items  []*Node
	Lookup map[string]*Other
	Done   chan *Node
	Hook   func(*Node) (*Other, error)
}

type Other struct {
	Back *Node
	Name string
}

type Box[T any] struct {
	Val  T
	Next *Box[T]
}

func (n *Node) Step() *Other {
	if n == nil {
		return nil
	}
	return n.Other
}

func (o *Other) BackNode() *Node {
	if o == nil {
		return nil
	}
	return o.Back
}

func UseBox(b *Box[*Node]) *Node {
	if b == nil {
		return nil
	}
	return b.Val
}

func MakePair(n *Node, o *Other) int {
	if n == nil || o == nil {
		return 0
	}
	return len(o.Name) + len(n.Items)
}
`
	pkg := buildTestPkgInternal(t, "example.com/bodyhash", src)
	sharedDense := newFuncBodyHasher(pkg)
	sharedSparse := NewBodyHasher()
	for i := range pkg.NumFuncs() {
		f := pkg.FuncAt(i)
		want := newFuncBodyHasher(pkg).hashFunc(f)
		if got := sharedDense.hashFunc(f); got != want {
			t.Fatalf("dense funcBodyHasher mismatch for %s: got %x want %x", f.Sym(), got, want)
		}
		if got := sharedSparse.Hash(f); got != want {
			t.Fatalf("BodyHasher.Hash mismatch for %s: got %x want %x", f.Sym(), got, want)
		}
		if got := FuncBodyHash(f); got != want {
			t.Fatalf("FuncBodyHash mismatch for %s: got %x want %x", f.Sym(), got, want)
		}
	}
}

func TestBoxedTypeNodesDeduplicationAndSummaryHelpers(t *testing.T) {
	src := `package p

type Base struct{ X int }
func (b Base) Tag() int { return b.X }
func (b *Base) Inc()    { b.X++ }

type Derived struct {
	Base
	Children []*Derived
}

var sink any

func BoxA(d *Derived) { sink = d }
func BoxB(d *Derived) { sink = d }
func BoxSlice(ds []Derived) { sink = ds }

func SmallInline(x int) int { return x + 1 }
`
	pkg := buildTestPkgInternal(t, "example.com/boxeddedup", src)
	sum := pkg.Summary()
	if sum == nil {
		t.Fatal("missing RawSummary")
	}
	if !sum.HasFuncBoxedImpls {
		t.Fatal("expected HasFuncBoxedImpls == true")
	}
	if len(sum.BoxedTypeNodes) == 0 {
		t.Fatal("expected non-empty deduplicated BoxedTypeNodes")
	}

	for _, sym := range []string{"example.com/boxeddedup.BoxA", "example.com/boxeddedup.BoxB", "example.com/boxeddedup.BoxSlice"} {
		fs, ok := sum.Func(sym)
		if !ok {
			t.Fatalf("missing FuncSummary for %s", sym)
		}
		if len(fs.BoxedImpls) != 0 {
			t.Fatalf("%s should store BoxedTypeRoots instead of inline BoxedImpls (got %d)", sym, len(fs.BoxedImpls))
		}
		if len(fs.BoxedTypeRoots) == 0 {
			t.Fatalf("%s missing BoxedTypeRoots", sym)
		}
		resolved := sum.ResolveFuncBoxedImpls(&fs)
		var sawTag, sawInc bool
		for _, bi := range resolved {
			if bi.Receiver == "*example.com/boxeddedup.Derived" && bi.SlotKey == "Tag()(int)" {
				sawTag = true
			}
			if bi.Receiver == "*example.com/boxeddedup.Derived" && bi.SlotKey == "Inc()()" {
				sawInc = true
			}
		}
		if !sawTag || !sawInc {
			t.Fatalf("%s ResolveFuncBoxedImpls missing methods: sawTag=%v sawInc=%v resolved=%+v", sym, sawTag, sawInc, resolved)
		}
	}

	// Verify RawSummary binary round-trip preserves BoxedTypeNodes and Digest.
	rawBytes, err := EncodeRawSummary(sum)
	if err != nil {
		t.Fatalf("EncodeRawSummary: %v", err)
	}
	decoded, err := DecodeRawSummary(rawBytes)
	if err != nil {
		t.Fatalf("DecodeRawSummary: %v", err)
	}
	if decoded.Digest() != sum.Digest() {
		t.Fatalf("decoded RawSummary digest mismatch: got %x want %x", decoded.Digest(), sum.Digest())
	}
	if len(decoded.BoxedTypeNodes) != len(sum.BoxedTypeNodes) {
		t.Fatalf("decoded BoxedTypeNodes len = %d, want %d", len(decoded.BoxedTypeNodes), len(sum.BoxedTypeNodes))
	}

	// Verify zero-clone inline candidate queries survive Derive().
	derived := pkg.Derive()
	if !derived.IsSummaryInlineCandidate("example.com/boxeddedup.SmallInline") {
		t.Fatal("expected SmallInline to be a summary inline candidate")
	}
	if derived.IsSummaryInlineCandidate("example.com/boxeddedup.NonExistent") {
		t.Fatal("unexpected inline candidate match for NonExistent")
	}
	inlines := derived.SummaryInlineSyms(false)
	if !inlines["example.com/boxeddedup.SmallInline"] {
		t.Fatalf("SummaryInlineSyms missing SmallInline: %+v", inlines)
	}
}
