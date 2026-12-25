package types

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

func checkEmbeddedSource(t *testing.T, pkgPath, src string, spec *target.Spec) (*Package, *gotypes.Info, error) {
	t.Helper()
	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, "emb.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	fd := directive.ParseFile(fset, af, spec.GOOS, spec.GOARCH, directive.ScopeUser)
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	tpkg, err := (&Config{
		Target:    spec,
		Scope:     directive.ScopeUser,
		GoVersion: "go1.24",
	}).Check(fset, pkgPath, []*ast.File{af}, []*directive.FileDirectives{fd}, info)
	return tpkg, info, err
}

func TestEmbeddedDirectivesMetadataAndExportRoundTrip(t *testing.T) {
	// Verify nil-receiver safety on embedded metadata getters.
	var nilObj *Object
	if nilObj.Section() != "" || nilObj.Align() != 0 || nilObj.Interrupt() != "" || nilObj.IsWeak() || nilObj.IsVolatile() {
		t.Fatal("nil *Object embedded getters must return zero values")
	}

	spec, err := target.Resolve("", "", "riscv32-none")
	if err != nil {
		t.Fatal(err)
	}
	src := `package emb

//llgo:section .isr_vector
//llgo:align 16
//llgo:weak
var Vectors [4]uint32

//llgo:volatile
var StatusReg uint32

//llgo:section .text.isr
//llgo:interrupt machine
//llgo:weak
func TimerISR() {}

//llgo:volatile
func PollStatus() uint32 {
	return StatusReg
}
`
	tpkg, _, err := checkEmbeddedSource(t, "example.com/emb", src, spec)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}

	scope := tpkg.GoPackage().Scope()
	vecObj := tpkg.Object(scope.Lookup("Vectors"))
	if vecObj.Section() != ".isr_vector" || vecObj.Align() != 16 || !vecObj.IsWeak() || vecObj.IsVolatile() {
		t.Fatalf("Vectors meta = section=%q align=%d weak=%v volatile=%v",
			vecObj.Section(), vecObj.Align(), vecObj.IsWeak(), vecObj.IsVolatile())
	}
	statObj := tpkg.Object(scope.Lookup("StatusReg"))
	if !statObj.IsVolatile() || statObj.IsWeak() {
		t.Fatalf("StatusReg meta = volatile=%v weak=%v", statObj.IsVolatile(), statObj.IsWeak())
	}
	isrObj := tpkg.Object(scope.Lookup("TimerISR"))
	if isrObj.Section() != ".text.isr" || isrObj.Interrupt() != "machine" || !isrObj.IsWeak() {
		t.Fatalf("TimerISR meta = section=%q interrupt=%q weak=%v",
			isrObj.Section(), isrObj.Interrupt(), isrObj.IsWeak())
	}
	pollObj := tpkg.Object(scope.Lookup("PollStatus"))
	if !pollObj.IsVolatile() {
		t.Fatalf("PollStatus expected IsVolatile=true")
	}

	// Verify L1 ExportData round-trip preserves Section, Align, Interrupt, Weak, Volatile.
	raw := tpkg.ExportData()
	sum, err := DecodeExportData(raw)
	if err != nil {
		t.Fatalf("DecodeExportData: %v", err)
	}
	var gotVec, gotStat, gotISR, gotPoll bool
	for _, ev := range sum.Vars {
		switch ev.Name {
		case "Vectors":
			gotVec = true
			if ev.Section != ".isr_vector" || ev.Align != 16 || !ev.Weak || ev.Volatile {
				t.Fatalf("decoded ExportVar Vectors = %+v", ev)
			}
		case "StatusReg":
			gotStat = true
			if !ev.Volatile || ev.Weak {
				t.Fatalf("decoded ExportVar StatusReg = %+v", ev)
			}
		}
	}
	for _, ef := range sum.Funcs {
		switch ef.Name {
		case "TimerISR":
			gotISR = true
			if ef.Section != ".text.isr" || ef.Interrupt != "machine" || !ef.Weak {
				t.Fatalf("decoded ExportFunc TimerISR = %+v", ef)
			}
		case "PollStatus":
			gotPoll = true
			if !ef.Volatile {
				t.Fatalf("decoded ExportFunc PollStatus = %+v", ef)
			}
		}
	}
	if !gotVec || !gotStat || !gotISR || !gotPoll {
		t.Fatalf("missing exported symbols: vec=%v stat=%v isr=%v poll=%v", gotVec, gotStat, gotISR, gotPoll)
	}
}

func TestEmbeddedDirectiveValidationErrors(t *testing.T) {
	spec, err := target.Resolve("", "", "riscv32-none")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name     string
		src      string
		wantCode string
	}{
		{
			name:     "section_bodyless_func",
			src:      "package bad\n//llgo:section .text.foo\nfunc F()\n",
			wantCode: "LLGO0207",
		},
		{
			name:     "duplicate_section_var",
			src:      "package bad\n//llgo:section .a\n//llgo:section .b\nvar X int32\n",
			wantCode: "LLGO0204",
		},
		{
			name:     "duplicate_align_var",
			src:      "package bad\n//llgo:align 8\n//llgo:align 16\nvar X int32\n",
			wantCode: "LLGO0204",
		},
		{
			name:     "interrupt_bodyless",
			src:      "package bad\n//llgo:interrupt\nfunc ISR()\n",
			wantCode: "LLGO0207",
		},
		{
			name:     "interrupt_with_params",
			src:      "package bad\n//llgo:interrupt\nfunc ISR(x int32) {}\n",
			wantCode: "LLGO0207",
		},
		{
			name:     "interrupt_with_result",
			src:      "package bad\n//llgo:interrupt\nfunc ISR() int32 { return 0 }\n",
			wantCode: "LLGO0207",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := checkEmbeddedSource(t, "example.com/bad", tc.src, spec)
			if err == nil || !strings.Contains(err.Error(), tc.wantCode) {
				t.Fatalf("expected error containing %s, got: %v", tc.wantCode, err)
			}
		})
	}
}
