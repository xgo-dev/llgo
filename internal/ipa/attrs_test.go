package ipa_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func buildAttrTestSummary(t *testing.T, pkgPath, src string, scope directive.PackageScope) *goir.RawSummary {
	t.Helper()
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	fd := directive.ParseFile(fset, file, spec.GOOS, spec.GOARCH, scope)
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
		Scope:     scope,
	}).Check(fset, pkgPath, []*ast.File{file}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Check: %v", err)
	}
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        scope,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("BuildPackage: %v", err)
	}
	return pkg.Summary()
}

func TestParseFuncAttrAndExpectations(t *testing.T) {
	cases := map[string]ipa.FuncAttr{
		"NoSuspend":    ipa.AttrNoSuspend,
		"nosuspend":    ipa.AttrNoSuspend,
		"no-suspend":   ipa.AttrNoSuspend,
		"no_alloc":     ipa.AttrNoAlloc,
		"NoEscape":     ipa.AttrNoEscape,
		"nopanic":      ipa.AttrNoPanic,
		"no-safepoint": ipa.AttrNoSafepoint,
		"PureLeaf":     ipa.AttrPureLeaf,
	}
	for raw, want := range cases {
		got, err := ipa.ParseFuncAttr(raw)
		if err != nil || got != want {
			t.Errorf("ParseFuncAttr(%q) = (%v, %v), want (%v, nil)", raw, got, err, want)
		}
	}
	if _, err := ipa.ParseFuncAttr("NoSuchAttr"); err == nil {
		t.Error("expected error for unknown attribute")
	}

	exp, err := ipa.ParseAttrExpectation("main.hot=NoSuspend, NoAlloc, pure-leaf")
	if err != nil {
		t.Fatalf("ParseAttrExpectation: %v", err)
	}
	if exp.Sym != "main.hot" || len(exp.Attrs) != 3 {
		t.Fatalf("unexpected expectation: %+v", exp)
	}
	for _, bad := range []string{"", "main.hot", "=NoAlloc", "main.hot=", "main.hot=BadAttr"} {
		if _, err := ipa.ParseAttrExpectation(bad); err == nil {
			t.Errorf("expected ParseAttrExpectation(%q) to fail", bad)
		}
	}
}

func TestExplainAndAssertFuncAttrsEndToEnd(t *testing.T) {
	const src = `package main

var sink *int

//llgo:link cFast C.fast_calc
//llgo:nonblocking
func cFast(x int32) int32 { return 0 }

//llgo:link cSlow C.slow_io
func cSlow(x int32) int32 { return 0 }

//go:noinline
func pureAdd(a, b int) int { return a + b }

//go:noinline
func nonEscRead(p *int) int {
	if p == nil {
		return 0
	}
	return *p + 1
}

//go:noinline
func fastCWrap(x int32) int32 { return cFast(x) }

//go:noinline
func slowCWrap(x int32) int32 { return cSlow(x) }

//go:noinline
func callSlowCWrap(x int32) int32 { return slowCWrap(x) }

//go:noinline
func leafAlloc() *int { return new(int) }

//go:noinline
func midAlloc() *int { return leafAlloc() }

//go:noinline
func topAlloc() *int { return midAlloc() }

//go:noinline
func escapeParam(p *int) { sink = p }

//go:noinline
func leafDivPanic(x int) int { return 100 / x }

//go:noinline
func callerDivPanic(x int) int { return leafDivPanic(x) }

//go:noinline
func leafPanic(x int) int {
	if x < 0 {
		panic("neg")
	}
	return x
}

//go:noinline
func callerPanic(x int) int { return leafPanic(x) }

//go:noinline
func leafSuspend(ch chan int) int { return <-ch }

//go:noinline
func midSuspend(ch chan int) int { return leafSuspend(ch) }

//go:noinline
func topSuspend(ch chan int) int { return midSuspend(ch) }

func main() {
	v := pureAdd(1, 2)
	_ = nonEscRead(&v)
	_ = fastCWrap(3)
	_ = callSlowCWrap(4)
	_ = topAlloc()
	escapeParam(&v)
	_ = callerDivPanic(v)
	_ = callerPanic(v)
	ch := make(chan int, 1)
	_ = topSuspend(ch)
}
`
	sum := buildAttrTestSummary(t, "main", src, directive.ScopeUser)
	opts := ipa.PlanOptions{EntryID: "main"}
	rep := ipa.ExplainFuncAttrs([]*goir.RawSummary{sum}, opts)

	// 1. Positive assertions across all 6 attributes (via both AssertFuncAttrs and AttrReport.Assert).
	positive := []ipa.FuncAttrExpectation{
		{Sym: "main.pureAdd", Attrs: []ipa.FuncAttr{
			ipa.AttrNoSuspend, ipa.AttrNoAlloc, ipa.AttrNoEscape,
			ipa.AttrNoPanic, ipa.AttrNoSafepoint, ipa.AttrPureLeaf,
		}},
		{Sym: "main.nonEscRead", Attrs: []ipa.FuncAttr{
			ipa.AttrNoSuspend, ipa.AttrNoAlloc, ipa.AttrNoEscape, ipa.AttrNoSafepoint,
		}},
		{Sym: "main.fastCWrap", Attrs: []ipa.FuncAttr{
			ipa.AttrNoSuspend, ipa.AttrNoAlloc, ipa.AttrNoEscape,
			ipa.AttrNoPanic, ipa.AttrNoSafepoint,
		}},
		{Sym: "main.slowCWrap", Attrs: []ipa.FuncAttr{
			ipa.AttrNoSuspend, ipa.AttrNoAlloc,
		}},
		{Sym: "main.topAlloc", Attrs: []ipa.FuncAttr{ipa.AttrNoSuspend}},
		{Sym: "main.callerDivPanic", Attrs: []ipa.FuncAttr{ipa.AttrNoSuspend, ipa.AttrNoAlloc}},
		{Sym: "main.callerPanic", Attrs: []ipa.FuncAttr{ipa.AttrNoSuspend}},
	}
	if err := ipa.AssertFuncAttrs(rep.Facts, positive); err != nil {
		t.Fatalf("AssertFuncAttrs positive failed: %v", err)
	}
	if err := rep.Assert(positive); err != nil {
		t.Fatalf("AttrReport.Assert positive failed: %v", err)
	}

	// 2. Negative assertions verifying exact propagation chains for EVERY attribute.
	negCases := []struct {
		name     string
		sym      string
		attr     ipa.FuncAttr
		contains []string
	}{
		{
			name:     "nosuspend_chain",
			sym:      "main.topSuspend",
			attr:     ipa.AttrNoSuspend,
			contains: []string{"main.topSuspend", "main.midSuspend", "main.leafSuspend"},
		},
		{
			name:     "noalloc_chain",
			sym:      "main.topAlloc",
			attr:     ipa.AttrNoAlloc,
			contains: []string{"main.topAlloc", "main.midAlloc", "main.leafAlloc", "local heap allocation"},
		},
		{
			name:     "noescape_param_index",
			sym:      "main.escapeParam",
			attr:     ipa.AttrNoEscape,
			contains: []string{"main.escapeParam", "param#0"},
		},
		{
			name:     "nopanic_chain",
			sym:      "main.callerPanic",
			attr:     ipa.AttrNoPanic,
			contains: []string{"main.callerPanic", "main.leafPanic"},
		},
		{
			name:     "nosafepoint_blocking_c",
			sym:      "main.callSlowCWrap",
			attr:     ipa.AttrNoSafepoint,
			contains: []string{"main.callSlowCWrap", "main.slowCWrap", "local GC safepoint"},
		},
		{
			name:     "pureleaf_violation",
			sym:      "main.topAlloc",
			attr:     ipa.AttrPureLeaf,
			contains: []string{"main.topAlloc", "MayAlloc"},
		},
	}
	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			exp := []ipa.FuncAttrExpectation{{Sym: tc.sym, Attrs: []ipa.FuncAttr{tc.attr}}}
			if err := ipa.AssertFuncAttrs(rep.Facts, exp); err == nil {
				t.Fatalf("AssertFuncAttrs(%s, %s) unexpectedly passed", tc.sym, tc.attr)
			}
			err := rep.Assert(exp)
			if err == nil {
				t.Fatalf("AttrReport.Assert(%s, %s) unexpectedly passed", tc.sym, tc.attr)
			}
			msg := err.Error()
			for _, want := range tc.contains {
				if !strings.Contains(msg, want) {
					t.Errorf("error missing %q:\n%s", want, msg)
				}
			}
		})
	}

	// 3. Verify Format output includes entry symbols and verbose chains.
	formatted := rep.Format(map[string]bool{"main": true}, true)
	for _, want := range []string{"main.pureAdd\t[", "PureLeaf", "main.topAlloc\t[", "may_alloc:"} {
		if !strings.Contains(formatted, want) {
			t.Errorf("Format output missing %q:\n%s", want, formatted)
		}
	}
}

func TestExplainFuncAttrsIncludesParamIfaceCalls(t *testing.T) {
	const src = `package main

type doer interface{ Do() }
type impl struct{}

//go:noinline
func (impl) Do() { _ = new(int) }

//go:noinline
func callDoer(d doer) { d.Do() }

//go:noinline
func wrapDoer(d doer) { callDoer(d) }

func main() { wrapDoer(impl{}) }
`
	sum := buildAttrTestSummary(t, "main", src, directive.ScopeUser)
	rep := ipa.ExplainFuncAttrs([]*goir.RawSummary{sum}, ipa.PlanOptions{EntryID: "main"})
	fr := rep.Funcs["main.wrapDoer"]
	if fr == nil || !fr.Reachable || fr.NoAlloc || fr.NoSafepoint || fr.NoPanic {
		t.Fatalf("unexpected wrapDoer report: %+v", fr)
	}
	if !strings.Contains(fr.ExplainViolation(ipa.AttrNoAlloc), "main.callDoer") {
		t.Fatalf("wrapDoer NoAlloc chain missing callDoer: %s", fr.ExplainViolation(ipa.AttrNoAlloc))
	}
	if !strings.Contains(fr.ExplainViolation(ipa.AttrNoSafepoint), "main.callDoer") {
		t.Fatalf("wrapDoer NoSafepoint chain missing callDoer: %s", fr.ExplainViolation(ipa.AttrNoSafepoint))
	}
}
