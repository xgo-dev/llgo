package goir_test

import (
	"go/ast"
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

func buildCompilerSemanticsPkg(t *testing.T, pkgPath, src string) *goir.Package {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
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
		GoVersion: "go1.24",
		Scope:     directive.ScopeUser,
	}).Check(fset, pkgPath, []*ast.File{file}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Check: %v", err)
	}
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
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

func TestMultiValBuiltinsAndAsyncForwarding(t *testing.T) {
	src := `package mv

func pairSlice() ([]int, int)       { return []int{1}, 2 }
func tripleSlice() ([]int, int, int) { return []int{1}, 2, 3 }
func pairCopy() ([]byte, []byte)    { return make([]byte, 2), []byte("hi") }
func pairDel() (map[int]int, int)   { return map[int]int{1: 2}, 1 }
func pairCplx() (float64, float64)  { return 1.5, 2.5 }
func pairPrint() (int, string)      { return 7, "ok" }

func UseAll() ([]int, []int, int, complex128) {
	a := append(pairSlice())
	b := append(tripleSlice())
	n := copy(pairCopy())
	delete(pairDel())
	c := complex(pairCplx())
	print(pairPrint())
	println(pairPrint())
	defer delete(pairDel())
	defer copy(pairCopy())
	defer print(pairPrint())
	defer println(pairPrint())
	return a, b, n, c
}
`
	pkg := buildCompilerSemanticsPkg(t, "example.com/mv", src)
	verifyLowerClean(t, pkg, nil)
}

func TestConstBranchPruningAndLinearBlockMerge(t *testing.T) {
	src := `package prune

func deadTarget()
func liveTarget(x int) int { return x + 1 }

func PruneAll(dyn int) int {
	const flag = false
	if flag {
		deadTarget()
	}
	if !flag {
		_ = liveTarget(1)
	} else {
		deadTarget()
	}
	for flag {
		deadTarget()
	}
	switch 1 {
	case 0:
		deadTarget()
	case 1:
		fallthrough
	case 2:
		_ = liveTarget(2)
	default:
		deadTarget()
	}
	switch {
	case false:
		deadTarget()
	case dyn == 3:
		_ = liveTarget(3)
	case true:
		_ = liveTarget(4)
	case dyn == 4:
		deadTarget()
	default:
		deadTarget()
	}
	switch {
	case dyn == 5:
		_ = liveTarget(5)
	case false:
		deadTarget()
	default:
		_ = liveTarget(6)
	}
	switch {
	default:
		_ = liveTarget(7)
	}
	goto L1
L1:
	goto L2
L2:
	return dyn
}

func SwitchWithLabel(x int) int {
	switch 1 {
	case 0:
		goto DeadLbl
	DeadLbl:
		return x + 10
	case 1:
		return x + 20
	}
	return 0
}
`
	pkg := buildCompilerSemanticsPkg(t, "example.com/prune", src)
	fn := pkg.Func("example.com/prune.PruneAll")
	if !fn.Valid() {
		t.Fatalf("missing PruneAll")
	}
	if strings.Contains(fn.String(), "deadTarget") {
		t.Fatalf("deadTarget was not pruned from PruneAll:\n%s", fn.String())
	}
	verifyLowerClean(t, pkg, nil)
}

func TestDeferRangeFuncAndAllCallShapes(t *testing.T) {
	src := `package rfdefer

type Closer interface{ Close() }
type Box struct{ Closer }
type Leaf struct{ V int }
func (l *Leaf) Hit(x int) int { return l.V + x }
func (l *Leaf) NoArg()        {}
type Outer struct {
	Pad int
	Leaf
}
type PtrOuter struct{ *Leaf }
type ValLeaf struct{ V int }
func (v ValLeaf) Read() int { return v.V }
type EmbeddedVal struct{ ValLeaf }
type EmbeddedPtrVal struct{ *ValLeaf }

func yield2(yield func(int) bool) {
	if !yield(1) {
		return
	}
	yield(2)
}

func voidFn()          {}
func argFn(a int) int  { return a }
func noopIface(c Closer) { defer c.Close() }

func AllDeferChainShapes(c Closer, b *Box, l *Leaf, o *Outer, fn0 func(), fn1 func(int) int, m map[int]int, ch chan int, dst, src []int) (ret int) {
	defer voidFn()
	defer argFn(1)
	defer l.NoArg()
	defer l.Hit(2)
	defer o.Hit(3)
	defer c.Close()
	defer b.Close()
	defer (*Leaf).NoArg(l)
	defer (*Outer).Hit(o, 4)
	defer func() { ret++ }()
	defer func(k int) int { return k }(5)
	defer fn0()
	defer fn1(6)
	defer delete(m, 1)
	defer copy(dst, src)
	defer close(ch)
	defer clear(m)
	defer clear(dst)
	defer recover()
	defer print(1, 2)
	defer println("x")

	OuterLoop:
	for i := range yield2 {
		defer func() {
			if i == 2 {
				_ = recover()
			}
		}()
		for j := range yield2 {
			defer argFn(i + j)
			if i == 1 && j == 2 {
				break OuterLoop
			}
			if j == 1 {
				continue OuterLoop
			}
			if i == 99 {
				goto Done
			}
			if i == 100 {
				return i
			}
		}
	}
Done:
	return ret
}

func ReceiverEvalShapes(l *Leaf, o *Outer, po *PtrOuter, ev EmbeddedVal, epv *EmbeddedPtrVal, vl *ValLeaf) int {
	x := (*l).Hit(1) + o.Hit(2) + po.Hit(3) + ev.Read() + epv.Read() + vl.Read()
	f := (*l).Hit
	g := o.Hit
	defer (*Outer).Hit(o, 10)
	defer (*l).Hit(11)
	go (*l).Hit(12)
	return x + f(4) + g(5)
}
`
	pkg := buildCompilerSemanticsPkg(t, "example.com/rfdefer", src)
	if !pkg.Func("example.com/rfdefer.$deferChain").Valid() {
		t.Fatalf("expected package-level $deferChain helper")
	}
	verifyLowerClean(t, pkg, nil)
}

func TestNilArrayRangeOffsetofComplexZeroAndBlankField(t *testing.T) {
	src := `package misc

import "unsafe"

type BlankStruct struct {
	A int
	_ [4]byte
	B int
}

var GlobalBlank = BlankStruct{A: 1, B: 2}

func MakeBlank(side func() [4]byte) BlankStruct {
	return BlankStruct{1, side(), 2}
}

type Gen[T any] struct {
	F1 int
	F2 T
}

func (g *Gen[T]) Off() uintptr {
	return unsafe.Offsetof(g.F2)
}

func ComplexZeroToFloat[T float32 | float64]() T {
	return T(0i)
}

func NilArrayRangeAndLen(p *[4]int, get func() *[4]int, ch chan *[4]int) int {
	n := len(*p) + cap(*p) + len(*get()) + len(*<-ch)
	for range *p {
		n++
	}
	for i, _ := range p {
		n += i
	}
	for i := range (*p) {
		n += i
	}
	for range *get() {
		n++
	}
	return n + int(ComplexZeroToFloat[float32]()) + int(ComplexZeroToFloat[float64]())
}

func UseGen(g *Gen[int64]) uintptr { return g.Off() }

func IndirectMayPanic(p, q func() struct{}) bool {
	return p() == q()
}
`
	pkg := buildCompilerSemanticsPkg(t, "example.com/misc", src)
	s := pkg.Summary()
	if s == nil {
		t.Fatalf("expected RawSummary")
	}
	foundIndirect := false
	for _, fs := range s.Funcs {
		if fs.Sym == "example.com/misc.IndirectMayPanic" {
			foundIndirect = true
			if !fs.LocalMayPanic {
				t.Fatalf("IndirectMayPanic must set LocalMayPanic=true for unchecked OpCallIndirect")
			}
		}
	}
	if !foundIndirect {
		t.Fatalf("missing IndirectMayPanic in RawSummary")
	}
	verifyLowerClean(t, pkg, nil)
}
