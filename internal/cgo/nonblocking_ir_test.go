package cgo_test

import (
	"bytes"
	"context"
	"go/ast"
	goparser "go/parser"
	"go/token"
	gotypes "go/types"
	"os/exec"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/cgo"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lower"
	llgoparser "github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func compileCgoToLLVMIR(t *testing.T, spec *target.Spec, src string) string {
	t.Helper()
	fset := token.NewFileSet()
	pf, err := llgoparser.ParseFile(fset, "main.go", []byte(src), spec.GOOS, spec.GOARCH, directive.ScopeUser)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	cgoRes, err := cgo.Process(context.Background(), []*llgoparser.ParsedFile{pf}, cgo.Options{
		PkgPath: "main",
		PkgName: "main",
		Target:  spec,
		Fset:    fset,
		Sources: map[string][]byte{"main.go": []byte(src)},
	})
	if err != nil {
		t.Fatalf("cgo.Process: %v", err)
	}
	for _, d := range cgoRes.Diagnostics {
		if d.IsError() {
			t.Fatalf("cgo error diagnostic: %s", d.Error())
		}
	}

	checkFset := token.NewFileSet()
	var astFiles []*ast.File
	var dirs []*directive.FileDirectives
	for _, gf := range append(cgoRes.RewrittenFiles, *cgoRes.GeneratedGoFile) {
		af, perr := goparser.ParseFile(checkFset, gf.Filename, gf.Content, goparser.ParseComments)
		if perr != nil {
			t.Fatalf("reparse %s: %v\n%s", gf.Filename, perr, gf.Content)
		}
		astFiles = append(astFiles, af)
		dirs = append(dirs, directive.ParseFile(checkFset, af, spec.GOOS, spec.GOARCH, directive.ScopeUser))
	}

	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	// Minimal stdlib stubs for structs/syscall so this test runs standalone in-memory.
	stubs := map[string]string{
		"structs": "package structs\ntype HostLayout struct{}\n",
		"syscall": "package syscall\ntype Errno uintptr\nfunc (e Errno) Error() string { return \"\" }\n",
	}
	exports := make(map[string][]byte, len(stubs))
	for p, s := range stubs {
		sfs := token.NewFileSet()
		saf, serr := goparser.ParseFile(sfs, p+".go", s, goparser.ParseComments)
		if serr != nil {
			t.Fatalf("parse stub %s: %v", p, serr)
		}
		sfd := directive.ParseFile(sfs, saf, spec.GOOS, spec.GOARCH, directive.ScopeUser)
		stp, cerr := (&types.Config{
			Target:    spec,
			GoVersion: "go1.24",
			Scope:     directive.ScopeUser,
		}).Check(sfs, p, []*ast.File{saf}, []*directive.FileDirectives{sfd}, nil)
		if cerr != nil {
			t.Fatalf("typecheck stub %s: %v", p, cerr)
		}
		exports[p] = stp.ExportData()
	}

	tpkg, err := (&types.Config{
		Target:    spec,
		GoVersion: "go1.24",
		Scope:     directive.ScopeUser,
		Importer:  types.ImporterFromExportData(exports, nil),
	}).Check(checkFset, "main", astFiles, dirs, info)
	if err != nil {
		t.Fatalf("types.Check: %v", err)
	}

	goirPkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         dirs,
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, checkFset, astFiles, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage: %v", err)
	}
	goirPkg.Freeze()
	facts := ipa.Analyze([]*goir.RawSummary{goirPkg.Summary()}, ipa.PlanOptions{EntryID: "main"})
	cgu, err := lower.Run(goirPkg, facts, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
	if err != nil {
		t.Fatalf("llvm.EmitIR: %v", err)
	}
	return ir
}

func extractLLVMFunc(t *testing.T, ir, sym string) string {
	t.Helper()
	needle := `@"` + sym + `"(`
	offset := 0
	for {
		idx := strings.Index(ir[offset:], needle)
		if idx < 0 {
			t.Fatalf("LLVM IR missing definition of %q", sym)
		}
		abs := offset + idx
		lineStart := strings.LastIndex(ir[:abs], "\n") + 1
		if strings.HasPrefix(ir[lineStart:abs], "define ") {
			end := strings.Index(ir[lineStart:], "\n}\n")
			if end < 0 {
				t.Fatalf("LLVM IR unterminated function %q", sym)
			}
			return ir[lineStart : lineStart+end+3]
		}
		offset = abs + len(needle)
	}
}

func TestInlineNonBlockingLoweringIR(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	// Includes a //export Go callback so blocking C calls exercise BOTH
	// m.cState/exitsyscall AND $cfence, proving inferred leaf helpers bypass all of them.
	src := `package main

/*
#include <string.h>
#include <errno.h>

struct Pair {
	int a;
	int b;
};

extern int ext_unknown(int x);
extern int GoCallback(int x);

static inline int c_add(int a, int b) {
	return a + b;
}

static inline int c_pair_sum(const struct Pair *p) {
	return c_add(p->a, p->b);
}

static inline size_t c_str_len(const char *s) {
	return strlen(s);
}

static inline int c_errno_inc(int x) {
	if (x < 0) {
		errno = ERANGE;
		return -1;
	}
	return x + 1;
}

static inline int c_loop_sum(int n) {
	int s = 0;
	for (int i = 0; i < n; i++) {
		s += i;
	}
	return s;
}

static inline int c_call_ext(int x) {
	return ext_unknown(x) + 1;
}

static inline int c_call_cb(int x) {
	return GoCallback(x);
}
*/
import "C"

//export GoCallback
func GoCallback(x C.int) C.int { return x + 1 }

//go:noinline
func CallLeafAdd(a, b C.int) C.int {
	return C.c_add(a, b)
}

//go:noinline
func CallLeafStructAndHelper(p *C.struct_Pair) C.int {
	return C.c_pair_sum(p)
}

//go:noinline
func CallLeafStrlen(s *C.char) C.size_t {
	return C.c_str_len(s)
}

//go:noinline
func CallLeafErrno(x C.int) (C.int, error) {
	return C.c_errno_inc(x)
}

//go:noinline
func CallBlockingLoop(n C.int) C.int {
	return C.c_loop_sum(n)
}

//go:noinline
func CallBlockingExt(x C.int) C.int {
	return C.c_call_ext(x)
}

//go:noinline
func CallBlockingGoCallback(x C.int) C.int {
	return C.c_call_cb(x)
}

//go:noinline
func CallBlockingBodylessExtern(x C.int) C.int {
	return C.ext_unknown(x)
}

func main() {
	var p C.struct_Pair
	var ch C.char
	_ = CallLeafAdd(1, 2)
	_ = CallLeafStructAndHelper(&p)
	_ = CallLeafStrlen(&ch)
	_, _ = CallLeafErrno(3)
	_ = CallBlockingLoop(4)
	_ = CallBlockingExt(5)
	_ = CallBlockingGoCallback(6)
	_ = CallBlockingBodylessExtern(7)
}
`

	ir := compileCgoToLLVMIR(t, spec, src)

	// Positive controls: bare direct C calls with zero blocking/cfence/unwind overhead.
	positive := []struct {
		goSym string
		cSym  string
	}{
		{"main.CallLeafAdd", "@_llgo_cgo_static_c_add("},
		{"main.CallLeafStructAndHelper", "@_llgo_cgo_static_c_pair_sum("},
		{"main.CallLeafStrlen", "@_llgo_cgo_static_c_str_len("},
	}
	for _, tc := range positive {
		fnIR := extractLLVMFunc(t, ir, tc.goSym)
		if !strings.Contains(fnIR, "call ") || !strings.Contains(fnIR, tc.cSym) {
			t.Errorf("%s: expected bare call to %s:\n%s", tc.goSym, tc.cSym, fnIR)
		}
		for _, forbidden := range []string{
			"store atomic", "cmpxchg", "invoke ", "landingpad",
			"runtime.exitsyscall", "$cfence", "__llgo_cfence_safe_token",
		} {
			if strings.Contains(fnIR, forbidden) {
				t.Errorf("%s: inferred nonblocking helper must NOT contain %q:\n%s", tc.goSym, forbidden, fnIR)
			}
		}
	}

	// Positive control with two-return errno wrapper: wrapper itself must also have
	// zero blocking overhead on the C call (both __errno_location and c_errno_inc are nonblocking).
	errnoWrapIR := extractLLVMFunc(t, ir, "main._Cfunc_c_errno_inc_errno")
	if !strings.Contains(errnoWrapIR, "@_llgo_cgo_static_c_errno_inc(") || !strings.Contains(errnoWrapIR, "@__errno_location(") {
		t.Errorf("expected bare calls to _llgo_cgo_static_c_errno_inc and __errno_location:\n%s", errnoWrapIR)
	}
	for _, forbidden := range []string{"store atomic", "cmpxchg", "invoke ", "runtime.exitsyscall", "$cfence"} {
		if strings.Contains(errnoWrapIR, forbidden) {
			t.Errorf("_Cfunc_c_errno_inc_errno must NOT contain %q:\n%s", forbidden, errnoWrapIR)
		}
	}

	// Negative controls: looping, external-calling, callback-calling, and bodyless extern
	// MUST retain full m.cState / exitsyscall / $cfence protection.
	negative := []struct {
		goSym string
		cSym  string
	}{
		{"main.CallBlockingLoop", "@_llgo_cgo_static_c_loop_sum("},
		{"main.CallBlockingExt", "@_llgo_cgo_static_c_call_ext("},
		{"main.CallBlockingGoCallback", "@_llgo_cgo_static_c_call_cb("},
		{"main.CallBlockingBodylessExtern", "@ext_unknown("},
	}
	for _, tc := range negative {
		fnIR := extractLLVMFunc(t, ir, tc.goSym)
		for _, required := range []string{
			tc.cSym, "store atomic", "cmpxchg", "invoke ", "runtime.exitsyscall", "$cfence",
		} {
			if !strings.Contains(fnIR, required) {
				t.Errorf("%s: blocking C helper MUST retain %q:\n%s", tc.goSym, required, fnIR)
			}
		}
	}

	// Verify generated LLVM IR compiles cleanly to -O2 assembly via clang and
	// that inferred leaf helpers lower to zero-overhead direct jumps/calls.
	if clangPath, lookErr := exec.LookPath("clang"); lookErr == nil {
		cmd := exec.Command(clangPath, "-x", "ir", "--target=x86_64-unknown-linux-gnu", "-O2", "-S", "-o", "-", "-")
		cmd.Stdin = strings.NewReader(ir)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("clang -O2 -S IR verification failed: %v\n%s", err, stderr.String())
		}
		asm := stdout.String()
		leafAsm := extractAsmFunc(t, asm, "main.CallLeafAdd")
		if !strings.Contains(leafAsm, "_llgo_cgo_static_c_add") {
			t.Errorf("CallLeafAdd asm missing _llgo_cgo_static_c_add:\n%s", leafAsm)
		}
		for _, forbidden := range []string{"cmpxchg", "xchg", "exitsyscall", "$cfence"} {
			if strings.Contains(leafAsm, forbidden) {
				t.Errorf("CallLeafAdd asm must NOT contain %q:\n%s", forbidden, leafAsm)
			}
		}
		blkAsm := extractAsmFunc(t, asm, "main.CallBlockingLoop")
		if !strings.Contains(blkAsm, "cmpxchg") || !strings.Contains(blkAsm, "$cfence") {
			t.Errorf("CallBlockingLoop asm must retain cmpxchg and $cfence:\n%s", blkAsm)
		}
	}
}

func extractAsmFunc(t *testing.T, asm, sym string) string {
	t.Helper()
	idx := -1
	for _, label := range []string{"\n" + sym + ":", "\n\"" + sym + "\":"} {
		if i := strings.Index(asm, label); i >= 0 {
			idx = i + 1
			break
		}
	}
	if idx < 0 {
		t.Fatalf("asm missing label for %s", sym)
	}
	end := strings.Index(asm[idx:], ".Lfunc_end")
	if end < 0 {
		return asm[idx:]
	}
	return asm[idx : idx+end]
}
