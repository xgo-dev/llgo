package cgo

import (
	"context"
	"go/token"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/target"
)

func parseCgoTestFiles(t *testing.T, spec *target.Spec, srcs map[string]string) (*token.FileSet, []*parser.ParsedFile, map[string][]byte) {
	t.Helper()
	fset := token.NewFileSet()
	raw := make(map[string][]byte, len(srcs))
	var files []*parser.ParsedFile
	for name, content := range srcs {
		raw[name] = []byte(content)
		pf, err := parser.ParseFile(fset, name, raw[name], spec.GOOS, spec.GOARCH, directive.ScopeUser)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		files = append(files, pf)
	}
	return fset, files, raw
}

func TestMultiFilePreamble_StaticFunctionIsolation(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("resolve target: %v", err)
	}
	srcs := map[string]string{
		"a.go": `package multi

/*
#cgo CFLAGS: -DFLAG_A=10
static int helper(int x) { return x + 1; }
static int only_a(int x) { return x + 2; }
*/
import "C"

func CallA(x int) int { return int(C.helper(C.int(x))) + int(C.only_a(C.int(x))) }
`,
		"b.go": `package multi

/*
#cgo CFLAGS: -DFLAG_B=20
static int helper(int x) { return x * 10; }
*/
import "C"

func CallB(x int) int { return int(C.helper(C.int(x))) }
`,
	}

	fset, files, raw := parseCgoTestFiles(t, spec, srcs)
	res, err := Process(context.Background(), files, Options{
		PkgPath: "example.com/multi",
		PkgName: "multi",
		Target:  spec,
		Fset:    fset,
		Sources: raw,
	})
	if err != nil {
		t.Fatalf("Process failed: %v", err)
	}
	for _, d := range res.Diagnostics {
		if d.IsError() {
			t.Fatalf("unexpected diagnostic: %s", d.Error())
		}
	}
	if len(res.CompanionCSources) != 2 {
		t.Fatalf("got %d companion C units, want 2", len(res.CompanionCSources))
	}

	unit0 := string(res.CompanionCSources[0].Content)
	unit1 := string(res.CompanionCSources[1].Content)
	if !strings.Contains(unit0, "_llgo_cgo_static_u0_helper") || !strings.Contains(unit0, "_llgo_cgo_static_only_a") {
		t.Fatalf("unit0 missing expected wrappers:\n%s", unit0)
	}
	if strings.Contains(unit0, "x * 10") {
		t.Fatalf("unit0 leaked b.go preamble:\n%s", unit0)
	}
	if !strings.Contains(unit1, "_llgo_cgo_static_u1_helper") {
		t.Fatalf("unit1 missing expected wrapper:\n%s", unit1)
	}
	if strings.Contains(unit1, "only_a") {
		t.Fatalf("unit1 leaked a.go preamble:\n%s", unit1)
	}

	gotypes := string(res.GeneratedGoFile.Content)
	for _, want := range []string{
		"//llgo:link _Cfunc_u0_helper C._llgo_cgo_static_u0_helper",
		"//llgo:link _Cfunc_u1_helper C._llgo_cgo_static_u1_helper",
		"//llgo:link _Cfunc_only_a C._llgo_cgo_static_only_a",
	} {
		if !strings.Contains(gotypes, want) {
			t.Fatalf("generated gotypes missing %q:\n%s", want, gotypes)
		}
	}

	rewritten := make(map[string]string, len(res.RewrittenFiles))
	for _, rf := range res.RewrittenFiles {
		rewritten[rf.Filename] = string(rf.Content)
	}
	if !strings.Contains(rewritten["a.go"], "_Cfunc_u0_helper") || !strings.Contains(rewritten["a.go"], "_Cfunc_only_a") {
		t.Fatalf("rewritten a.go mismatch:\n%s", rewritten["a.go"])
	}
	if !strings.Contains(rewritten["b.go"], "_Cfunc_u1_helper") {
		t.Fatalf("rewritten b.go mismatch:\n%s", rewritten["b.go"])
	}
}

func TestMultiFilePreamble_StaticVsExternSeparation(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("resolve target: %v", err)
	}
	srcs := map[string]string{
		"a.go": `package mix

/*
static int work(int x) { return x + 100; }
*/
import "C"

func LocalWork(x int) int { return int(C.work(C.int(x))) }
`,
		"b.go": `package mix

/*
extern int work(int x);
*/
import "C"

func ExternWork(x int) int { return int(C.work(C.int(x))) }
`,
	}

	fset, files, raw := parseCgoTestFiles(t, spec, srcs)
	res, err := Process(context.Background(), files, Options{
		PkgPath: "example.com/mix",
		PkgName: "mix",
		Target:  spec,
		Fset:    fset,
		Sources: raw,
	})
	if err != nil {
		t.Fatalf("Process failed: %v", err)
	}
	for _, d := range res.Diagnostics {
		if d.IsError() {
			t.Fatalf("unexpected diagnostic: %s", d.Error())
		}
	}
	gotypes := string(res.GeneratedGoFile.Content)
	if !strings.Contains(gotypes, "//llgo:link _Cfunc_u0_work C._llgo_cgo_static_u0_work") {
		t.Fatalf("missing scoped static binding:\n%s", gotypes)
	}
	if !strings.Contains(gotypes, "//llgo:link _Cfunc_work C.work") {
		t.Fatalf("missing extern binding:\n%s", gotypes)
	}
	if len(res.CompanionCSources) != 1 {
		t.Fatalf("expected 1 companion C unit (only a.go has code), got %d", len(res.CompanionCSources))
	}
}

func TestMultiFilePreamble_RejectsCrossFileStaticRef(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("resolve target: %v", err)
	}

	cases := []struct {
		name string
		bSrc string
	}{
		{
			name: "other_file_with_preamble",
			bSrc: `package cross

/*
static int other(int x) { return x * 2; }
*/
import "C"

func CallFromB(x int) int { return int(C.helper(C.int(x))) + int(C.other(C.int(x))) }
`,
		},
		{
			name: "other_file_without_preamble",
			bSrc: `package cross

import "C"

func CallFromB(x int) int { return int(C.helper(C.int(x))) }
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srcs := map[string]string{
				"a.go": `package cross

/*
static int helper(int x) { return x + 1; }
*/
import "C"

func CallFromA(x int) int { return int(C.helper(C.int(x))) }
`,
				"b.go": tc.bSrc,
			}

			fset, files, raw := parseCgoTestFiles(t, spec, srcs)
			res, err := Process(context.Background(), files, Options{
				PkgPath: "example.com/cross",
				PkgName: "cross",
				Target:  spec,
				Fset:    fset,
				Sources: raw,
			})
			if err != nil {
				t.Fatalf("Process failed: %v", err)
			}

			foundDiag := false
			for _, d := range res.Diagnostics {
				if d.Code == "LLGO0155" && d.IsError() &&
					strings.Contains(d.Message, "C.helper") &&
					d.Span.File == "b.go" {
					foundDiag = true
				}
			}
			if !foundDiag {
				t.Fatalf("expected LLGO0155 error for C.helper in b.go, got diagnostics: %+v", res.Diagnostics)
			}

			if res.GeneratedGoFile != nil {
				gotypes := string(res.GeneratedGoFile.Content)
				if strings.Contains(gotypes, "C._llgo_cgo_static_helper") {
					t.Fatalf("generated gotypes leaked dangling unscoped static wrapper:\n%s", gotypes)
				}
			}
			if _, leaked := res.Analysis.Funcs["helper"]; leaked {
				t.Fatalf("unexpected unscoped helper entry in Analysis.Funcs: %+v", res.Analysis.Funcs)
			}
		})
	}
}
