package toolcompile

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestToolCompileFrontendCompatibilityChecks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cacheDir := sharedToolCompileCache(t)

	writeFile := func(name, src string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// 1. Misplaced compiler directives (before package, //go:build after package,
	// trailing on code line, before non-func decl, inside func, and at EOF;
	// blank-line-separated //go:noinline before func remains valid).
	dirSrc := `//go:noinline
package p

//go:build bad

//go:noinline

var x int

type T int //go:noinline

//go:noinline

func okFunc() {
	//go:noinline
	_ = x
}

//go:noinline
`
	res, err := Compile(context.Background(), Options{
		Dir: dir, Files: []string{writeFile("dir.go", dirSrc)}, UnlimitedErrs: true, CacheDir: cacheDir,
	})
	if err != nil || !res.Failed {
		t.Fatalf("expected misplaced directive failures, got res=%+v err=%v", res, err)
	}
	wantLines := map[int]bool{1: true, 4: true, 6: true, 10: true, 15: true, 19: true}
	gotLines := make(map[int]bool)
	for _, d := range res.Diagnostics {
		if d.Message != "misplaced compiler directive" {
			t.Fatalf("unexpected directive message at line %d: %q", d.Line, d.Message)
		}
		gotLines[d.Line] = true
	}
	if len(gotLines) != len(wantLines) {
		t.Fatalf("misplaced directive lines = %v, want %v (diags=%+v)", gotLines, wantLines, res.Diagnostics)
	}
	for ln := range wantLines {
		if !gotLines[ln] {
			t.Fatalf("missing misplaced directive on line %d (got %v)", ln, gotLines)
		}
	}

	// 2. Runtime-only pragmas rejected in user scope, accepted in runtime scope.
	wbPath := writeFile("wb.go", "package main\n//go:nowritebarrier\nfunc main() {}\n")
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{wbPath}, CacheDir: cacheDir})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "//go:nowritebarrier only allowed in runtime") {
		t.Fatalf("expected runtime-only pragma diagnostic, got res=%+v err=%v", res, err)
	}
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{wbPath}, CompilingRT: true, CacheDir: cacheDir})
	if err != nil || res.Failed {
		t.Fatalf("expected runtime-scope nowritebarrier to pass, got res=%+v err=%v", res, err)
	}

	// 3. //go:cgo_ldflag usage validation.
	ldPath := writeFile("ldflag.go", "package main\n//go:cgo_ldflag\nfunc main() {}\n")
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{ldPath}, CacheDir: cacheDir})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), `usage: //go:cgo_ldflag "arg"`) {
		t.Fatalf("expected cgo_ldflag usage diagnostic, got res=%+v err=%v", res, err)
	}

	// 4. //go:linkname diagnostics (undeclared, non-func/var, duplicate, instantiation).
	lnSrc := `package p
import _ "unsafe"
type t int
var x int
func F[T any](T) {}
//go:linkname x ok
//go:linkname missing missing
//go:linkname t notvar
//go:linkname x dup
//go:linkname inst F[go.shape.int]
`
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{writeFile("ln.go", lnSrc)}, UnlimitedErrs: true, CacheDir: cacheDir,
	})
	if err != nil || !res.Failed {
		t.Fatalf("expected linkname errors, got res=%+v err=%v", res, err)
	}
	lnMsg := joinDiagMessages(res.Diagnostics)
	for _, want := range []string{
		"//go:linkname must refer to declared function or variable",
		"duplicate //go:linkname for x",
		"//go:linkname reference of an instantiation is not allowed",
	} {
		if !strings.Contains(lnMsg, want) {
			t.Fatalf("missing %q in linkname diagnostics:\n%s", want, lnMsg)
		}
	}

	// 5. Anonymous recursive interfaces (self, mutual, and no duplicate on embedding).
	recSrc := `package p
type i interface{ m() interface{ i } }
type _ interface{ i }
type j interface{ m() interface{ k } }
type k interface{ m() interface{ j } }
`
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{writeFile("rec.go", recSrc)}, UnlimitedErrs: true, CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || len(res.Diagnostics) != 2 {
		t.Fatalf("expected 2 anonymous interface cycle diagnostics, got res=%+v err=%v", res, err)
	}
	if !strings.Contains(res.Diagnostics[0].Message, "invalid recursive type: anonymous interface refers to itself") {
		t.Fatalf("unexpected cycle message: %q", res.Diagnostics[0].Message)
	}

	// 6. Map key/element >= 2GiB limit.
	mapPath := writeFile("bigmap.go", "package p\ntype T [1 << 31]byte\nfunc F(m map[int]T) { _ = m[0] }\nfunc G(m map[T]int) { _ = m[T{}] }\n")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{mapPath}, GOOS: "linux", GOARCH: "amd64", UnlimitedErrs: true, CacheDir: cacheDir,
	})
	if err != nil || !res.Failed {
		t.Fatalf("expected map size limit errors, got res=%+v err=%v", res, err)
	}
	mapMsg := joinDiagMessages(res.Diagnostics)
	if !strings.Contains(mapMsg, "map element type too large") || !strings.Contains(mapMsg, "map key type too large") {
		t.Fatalf("unexpected map size diagnostics:\n%s", mapMsg)
	}

	// 7. print / println reject aggregate operands (arrays and structs).
	prPath := writeFile("printbad.go", "package main\nfunc main() { println([1]byte{}); print(struct{}{}) }\n")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{prPath}, UnlimitedErrs: true, CacheDir: cacheDir,
	})
	if err != nil || !res.Failed {
		t.Fatalf("expected print/println operand errors, got res=%+v err=%v", res, err)
	}
	prMsg := joinDiagMessages(res.Diagnostics)
	if !strings.Contains(prMsg, "illegal types for operand: println") || !strings.Contains(prMsg, "illegal types for operand: print") {
		t.Fatalf("unexpected print/println diagnostics:\n%s", prMsg)
	}

	// 8. Not-in-heap type argument restriction (cgo.Incomplete rejected, *cgo.Incomplete allowed).
	nihSrc := `package p
import (
	"runtime/cgo"
	"sync/atomic"
)
var _ atomic.Pointer[cgo.Incomplete]
var _ atomic.Pointer[*cgo.Incomplete]
func g[T any](_ *T) {}
func use(ptr *cgo.Incomplete) { g(ptr); g(&ptr) }
`
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{writeFile("nih.go", nihSrc)}, UnlimitedErrs: true, CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || len(res.Diagnostics) != 2 {
		t.Fatalf("expected 2 incomplete type argument errors, got res=%+v err=%v", res, err)
	}
	for _, d := range res.Diagnostics {
		if !strings.Contains(d.Message, "cannot use incomplete (or unallocatable) type as a type argument: runtime/cgo.Incomplete") {
			t.Fatalf("unexpected nih diagnostic: %+v", d)
		}
	}

	// 9. //go:nointerface enforcement under GOEXPERIMENT=fieldtrack.
	niSrc := `package p
type Fooer interface { Foo() string }
type T struct{}
//go:nointerface
func (*T) m() {}
//go:nointerface
func (T) Foo() string { return "" }
func f(interface{ m() }) {}
func toIface[X Fooer](x X) Fooer { return x }
func g() {
	f(new(T))
	_ = toIface(T{})
}
`
	niPath := writeFile("noiface.go", niSrc)
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{niPath}, CacheDir: cacheDir})
	if err != nil || res.Failed {
		t.Fatalf("expected nointerface without fieldtrack to compile, got res=%+v err=%v", res, err)
	}
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{niPath}, UnlimitedErrs: true, CacheDir: cacheDir,
		EnvOverrides: map[string]string{"GOEXPERIMENT": "fieldtrack"},
	})
	if err != nil || !res.Failed {
		t.Fatalf("expected nointerface errors under GOEXPERIMENT=fieldtrack, got res=%+v err=%v", res, err)
	}
	niMsg := joinDiagMessages(res.Diagnostics)
	if !strings.Contains(niMsg, "m method is marked 'nointerface'") || !strings.Contains(niMsg, "does not satisfy Fooer") {
		t.Fatalf("unexpected nointerface diagnostics:\n%s", niMsg)
	}

	// 10. //go:build go1.21 takes precedence even when -lang=go1.21.
	bvPath := writeFile("bvsame.go", "//go:build go1.21\n\npackage p\nfunc f() { for _ = range 10 {} }\n")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{bvPath}, Lang: "go1.21", CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "file declares //go:build go1.21") {
		t.Fatalf("expected //go:build go1.21 annotation, got res=%+v err=%v", res, err)
	}

	// 11. goto jumps into block includes target block start location.
	gotoPath := writeFile("goto_blk.go", "package p\nfunc f() {\n\tgoto L\n\t{\n\tL:\n\t}\n}\n")
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{gotoPath}, CacheDir: cacheDir})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "goto L jumps into block starting at "+gotoPath+":4") {
		t.Fatalf("expected goto block location diagnostic, got res=%+v err=%v", res, err)
	}

	// 12. Continuable parse diagnostics: 3-index slice of string + multi-var channel range.
	slicePath := writeFile("slice3.go", "package p\nfunc f(s string, a [4]int) {\n\t_ = s[::]\n\t_ = a[2:1]\n}\n")
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{slicePath}, UnlimitedErrs: true, CacheDir: cacheDir})
	if err != nil || !res.Failed {
		t.Fatalf("expected continuable slice3 diagnostics, got res=%+v err=%v", res, err)
	}
	sMsg := joinDiagMessages(res.Diagnostics)
	for _, want := range []string{"middle index required in 3-index slice", "final index required in 3-index slice", "3-index slice of string", "invalid slice indices"} {
		if !strings.Contains(sMsg, want) {
			t.Fatalf("missing %q in slice3 diagnostics:\n%s", want, sMsg)
		}
	}

	rangePath := writeFile("range3.go", "package p\nfunc f(c chan int, s []int) {\n\tvar a, b, d int\n\t_, _, _ = a, b, d\n\tfor a, b, d = range s {}\n\tfor a, b, d = range c {}\n}\n")
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{rangePath}, UnlimitedErrs: true, CacheDir: cacheDir})
	if err != nil || !res.Failed {
		t.Fatalf("expected range diagnostics, got res=%+v err=%v", res, err)
	}
	rMsg := joinDiagMessages(res.Diagnostics)
	if !strings.Contains(rMsg, "range clause permits at most two iteration variables") ||
		!strings.Contains(rMsg, "range over c (variable of type chan int) permits only one iteration variable") {
		t.Fatalf("unexpected range diagnostics:\n%s", rMsg)
	}
}

func TestToolCompileParserAndLexicalDiagnosticRefinements(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cacheDir := sharedToolCompileCache(t)

	compileSrc := func(name, src string) *Result {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := Compile(context.Background(), Options{
			Dir: dir, Files: []string{p}, UnlimitedErrs: true, CacheDir: cacheDir,
		})
		if err != nil || !res.Failed {
			t.Fatalf("%s: expected compile failure, got res=%+v err=%v", name, res, err)
		}
		return res
	}

	// Lexical refinements: BOM, empty/multi-char rune, non-ASCII digit ident, invalid char in ident, control char.
	bomRes := compileSrc("bom.go", "package main\nfunc main() {\n\t\ufeff// bom\n}\n")
	if len(bomRes.Diagnostics) != 1 || !strings.Contains(bomRes.Diagnostics[0].Message, "BOM") {
		t.Fatalf("bom diagnostics = %+v", bomRes.Diagnostics)
	}
	runeRes := compileSrc("rune.go", "package p\nconst (\n\t_ = ''\n\t_ = 'abc'\n)\n")
	runeMsg := joinDiagMessages(runeRes.Diagnostics)
	if !strings.Contains(runeMsg, "empty rune literal") || !strings.Contains(runeMsg, "more than one character in rune literal") {
		t.Fatalf("rune diagnostics:\n%s", runeMsg)
	}
	digitRes := compileSrc("digit.go", "package p\nvar \u06f6 = 0\n")
	if len(digitRes.Diagnostics) != 1 || digitRes.Diagnostics[0].Message != "identifier cannot begin with digit" {
		t.Fatalf("non-ASCII digit diagnostics = %+v", digitRes.Diagnostics)
	}
	identRes := compileSrc("ident.go", "package p\nvar x\u229by int\n")
	if len(identRes.Diagnostics) != 1 || !strings.Contains(identRes.Diagnostics[0].Message, "invalid character") || !strings.Contains(identRes.Diagnostics[0].Message, "in identifier") {
		t.Fatalf("ident diagnostics = %+v", identRes.Diagnostics)
	}
	ctrlRes := compileSrc("ctrl.go", "package p\nconst (\n\t_ = iota\n\t_\x0c\n)\n")
	if len(ctrlRes.Diagnostics) != 1 || !strings.Contains(ctrlRes.Diagnostics[0].Message, "invalid character") {
		t.Fatalf("ctrl diagnostics = %+v", ctrlRes.Diagnostics)
	}

	// EOF unwind suppression and primary EOF selection.
	semiRes := compileSrc("semi5.go", "package main\nfunc main()\n{\n\n")
	if len(semiRes.Diagnostics) != 1 || semiRes.Diagnostics[0].Line != 3 {
		t.Fatalf("semi5 diagnostics (want single line-3 error, no EOF cascades) = %+v", semiRes.Diagnostics)
	}
	eofRes := compileSrc("eof.go", "package main\nfunc foo() {\n\tbar(1,")
	if len(eofRes.Diagnostics) != 1 || !strings.Contains(eofRes.Diagnostics[0].Message, "unexpected EOF") {
		t.Fatalf("eof diagnostics = %+v", eofRes.Diagnostics)
	}

	// Standard Go phrasing for common syntax errors.
	ifRes := compileSrc("ifnl.go", "package p\nfunc f() {\n\tif x\n\t{}\n}\n")
	if len(ifRes.Diagnostics) != 1 || !strings.Contains(ifRes.Diagnostics[0].Message, "unexpected newline, expected { after if clause") {
		t.Fatalf("if newline diagnostics = %+v", ifRes.Diagnostics)
	}
	chanRes := compileSrc("chan.go", "package p\nfunc f(y chan) {}\n")
	if len(chanRes.Diagnostics) != 1 || !strings.Contains(chanRes.Diagnostics[0].Message, "missing channel element type") {
		t.Fatalf("chan diagnostics = %+v", chanRes.Diagnostics)
	}
}
