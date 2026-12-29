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

func TestGenericIfaceCallSlotKeySubstitutesTypeParams(t *testing.T) {
	src := `package geniface

type Value[T any] interface {
	Get() (T, string)
}

type box[T any] struct {
	v T
}

func (b *box[T]) Get() (T, string) {
	return b.v, "ok"
}

func CallDirect[T any](v Value[T]) (T, string) {
	return v.Get()
}

func CallMVal[T any](v Value[T]) (T, string) {
	fn := v.Get
	return fn()
}

func CallMExpr[T any](v Value[T]) (T, string) {
	fn := Value[T].Get
	return fn(v)
}

func CallDefer[T any](v Value[T]) {
	defer v.Get()
}

func CallGo[T any](v Value[T]) {
	go v.Get()
}

func Use() ([]byte, string) {
	var v Value[[]byte] = &box[[]byte]{v: []byte("hi")}
	CallDefer(v)
	CallGo(v)
	_, _ = CallMVal(v)
	_, _ = CallMExpr(v)
	return CallDirect(v)
}
`
	pkg := buildFromSource(t, "example.com/geniface", src, nil, directive.ScopeUser, nil, nil)
	sum := pkg.Summary()

	const wantSlot = "Get()([]uint8,string)"
	foundBoxed := false
	for _, bi := range sum.BoxedImpls {
		if bi.SlotKey == wantSlot && strings.Contains(bi.ConcreteMethod, "box[[]uint8]).Get") {
			foundBoxed = true
		}
	}
	if !foundBoxed {
		t.Fatalf("BoxedImpls missing %q for *box[[]uint8]; got %+v", wantSlot, sum.BoxedImpls)
	}

	callCount := 0
	for i := range pkg.NumFuncs() {
		fn := pkg.FuncAt(i)
		if !fn.IsDefined() {
			continue
		}
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op() != goir.OpIfaceCall {
					continue
				}
				callCount++
				got := goir.IfaceCallSlotKey(v)
				if got != wantSlot {
					t.Fatalf("func %s OpIfaceCall slotKey = %q, want %q", fn.Sym(), got, wantSlot)
				}
			}
		}
	}
	if callCount < 5 {
		t.Fatalf("expected at least 5 substituted OpIfaceCall sites, got %d", callCount)
	}
}

func TestAsmGlobalDefsMarksOnlyStubVarsExternal(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	src := `package asmg

var libc_foo_trampoline_addr uintptr
var libc_bar_trampoline_addr uintptr = 42
var regular_var uintptr

func Read() uintptr {
	return libc_foo_trampoline_addr + libc_bar_trampoline_addr + regular_var
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "asmg.go", src, parser.ParseComments)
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
	tcfg := types.Config{
		Target:    spec,
		GoVersion: "go1.24",
		Scope:     directive.ScopeUser,
	}
	tpkg, err := tcfg.Check(fset, "example.com/asmg", []*ast.File{file}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Check: %v", err)
	}
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs: []*directive.FileDirectives{fd},
		AsmGlobalDefs: []string{
			"libc_foo_trampoline_addr",
			"libc_bar_trampoline_addr",
		},
	}, tpkg, fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("BuildPackage: %v", err)
	}

	gotExt := map[string]bool{}
	for i := range pkg.NumGlobals() {
		g := pkg.Global(i)
		gotExt[g.Sym] = g.External
	}
	if !gotExt["example.com/asmg.libc_foo_trampoline_addr"] {
		t.Fatalf("expected stub asm global to be External, got %+v", gotExt)
	}
	if gotExt["example.com/asmg.libc_bar_trampoline_addr"] {
		t.Fatalf("expected initialized var not to be External, got %+v", gotExt)
	}
	if gotExt["example.com/asmg.regular_var"] {
		t.Fatalf("expected normal var not to be External, got %+v", gotExt)
	}
}
