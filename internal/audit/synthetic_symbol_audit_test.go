package audit_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt/preempt"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func buildSyntheticAuditGoIR(t *testing.T, pkgPath, src string) (*goir.Package, *target.Spec) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "audit.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	spec, err := target.Resolve("linux", "amd64", "")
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
		t.Fatalf("goir.BuildPackage: %v", err)
	}
	return pkg, spec
}

func countGoIROp(fn goir.Func, op goir.Op) int {
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == op {
				n++
			}
		}
	}
	return n
}

func extractSuffixLiterals(src, fileName, funcName, calleeName string) (map[string]bool, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, fileName, src, 0)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", fileName, err)
	}
	var targetFn *ast.FuncDecl
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == funcName && fn.Body != nil {
			targetFn = fn
			break
		}
	}
	if targetFn == nil {
		return nil, fmt.Errorf("%s missing function %s", fileName, funcName)
	}
	out := make(map[string]bool)
	ast.Inspect(targetFn.Body, func(n ast.Node) bool {
		ce, ok := n.(*ast.CallExpr)
		if !ok || len(ce.Args) == 0 {
			return true
		}
		var name string
		switch fun := ce.Fun.(type) {
		case *ast.Ident:
			name = fun.Name
		case *ast.SelectorExpr:
			name = fun.Sel.Name
		}
		if name != calleeName {
			return true
		}
		last := ce.Args[len(ce.Args)-1]
		if bl, ok := last.(*ast.BasicLit); ok && bl.Kind == token.STRING {
			if s, uerr := strconv.Unquote(bl.Value); uerr == nil {
				out[s] = true
			}
		}
		return true
	})
	return out, nil
}

func extractConstString(src, fileName, funcName, constName string) (string, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, fileName, src, 0)
	if err != nil {
		return "", fmt.Errorf("parse %s: %w", fileName, err)
	}
	var targetFn *ast.FuncDecl
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == funcName && fn.Body != nil {
			targetFn = fn
			break
		}
	}
	if targetFn == nil {
		return "", fmt.Errorf("%s missing function %s", fileName, funcName)
	}
	var found string
	ast.Inspect(targetFn.Body, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, id := range vs.Names {
			if id.Name == constName && i < len(vs.Values) {
				if bl, ok := vs.Values[i].(*ast.BasicLit); ok && bl.Kind == token.STRING {
					if s, uerr := strconv.Unquote(bl.Value); uerr == nil {
						found = s
					}
				}
			}
		}
		return true
	})
	if found == "" {
		return "", fmt.Errorf("%s:%s missing const %s", fileName, funcName, constName)
	}
	return found, nil
}

func extractStringEqLiterals(src, fileName, funcName string) (map[string]bool, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, fileName, src, 0)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", fileName, err)
	}
	var targetFn *ast.FuncDecl
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == funcName && fn.Body != nil {
			targetFn = fn
			break
		}
	}
	if targetFn == nil {
		return nil, fmt.Errorf("%s missing function %s", fileName, funcName)
	}
	out := make(map[string]bool)
	ast.Inspect(targetFn.Body, func(n ast.Node) bool {
		be, ok := n.(*ast.BinaryExpr)
		if !ok || be.Op != token.EQL {
			return true
		}
		for _, side := range []ast.Expr{be.X, be.Y} {
			if bl, ok := side.(*ast.BasicLit); ok && bl.Kind == token.STRING {
				if s, uerr := strconv.Unquote(bl.Value); uerr == nil {
					out[s] = true
				}
			}
		}
		return true
	})
	return out, nil
}

func checkDeferUnwindPredicateParity(
	runtimePCLN map[string]bool,
	lowerCoroUnw map[string]bool,
	lowerMayRec map[string]bool,
	lowerCallAttrs map[string]bool,
	lowerResumeAttrs map[string]bool,
) []string {
	var errs []string
	const deferChainSuffix = ".$deferChain"
	sharedUnwindSuffixes := []string{
		coro.DeferUnwindSymSuffix,
		coro.ResumeUnwindSymSuffix,
		coro.DeferUnwindSymSuffix + coro.ResumeSymSuffix,
		deferChainSuffix,
	}
	for _, suf := range []string{coro.DeferUnwindSymSuffix, coro.ResumeUnwindSymSuffix, deferChainSuffix} {
		if !runtimePCLN[suf] {
			errs = append(errs, fmt.Sprintf("pclntab.go:rtIsDeferUnwindSymName missing suffix %q", suf))
		}
	}
	for _, sub := range []string{coro.DeferUnwindSymSuffix + "$", deferChainSuffix + "$"} {
		if !runtimePCLN[sub] {
			errs = append(errs, fmt.Sprintf("pclntab.go:rtIsDeferUnwindSymName missing resume-prefix substring %q", sub))
		}
	}
	for _, suf := range sharedUnwindSuffixes {
		if !lowerCoroUnw[suf] {
			errs = append(errs, fmt.Sprintf("unwind_attrs.go:isCoroDeferUnwindFunc missing suffix %q", suf))
		}
		if !lowerMayRec[suf] {
			errs = append(errs, fmt.Sprintf("unwind_attrs.go:computePkgMayRecover missing suffix %q", suf))
		}
		if !lowerCallAttrs[suf] {
			errs = append(errs, fmt.Sprintf("unwind_attrs.go:applyDeferRecoverCallAttrs missing suffix %q", suf))
		}
	}
	chainResume := deferChainSuffix + coro.ResumeSymSuffix
	if !lowerCoroUnw[chainResume] {
		errs = append(errs, fmt.Sprintf("unwind_attrs.go:isCoroDeferUnwindFunc missing suffix %q", chainResume))
	}
	for _, suf := range []string{coro.DeferUnwindSymSuffix, coro.ResumeUnwindSymSuffix, coro.ResumeSymSuffix} {
		if !lowerResumeAttrs[suf] {
			errs = append(errs, fmt.Sprintf("unwind_attrs.go:applyResumeFuncAttrs missing suffix %q", suf))
		}
	}
	return errs
}

// TestFormalSyntheticSymbolConsistency verifies zero-drift agreement on
// synthetic coroutine and defer-unwind symbols ($resume, $deferUnwind,
// $resumeUnwind, .$deferChain) across goir, preempt, coro, lower/unwind_attrs,
// and runtime/overlay pclntab.go, and confirms $mval method-value thunks
// lower cleanly from GoIR through LIR.
func TestFormalSyntheticSymbolConsistency(t *testing.T) {
	const pkgPath = "main"
	const src = `package main

type Box struct{ N int }
func (b *Box) Inc() int { b.N++; return b.N }

func iterOne(yield func(int) bool) {
	yield(1)
}

func RangeDeferRecover(x int) (out int) {
	for v := range iterOne {
		defer func(k int) {
			if recover() != nil {
				out = k
			}
		}(v + x)
	}
	return x
}

func SpinLoop(n int) int {
	sum := 0
	for i := 0; i < n; i++ {
		sum += i * 3
	}
	return sum
}

func SuspendWithDefer(ch chan int) int {
	defer func() {
		_ = recover()
	}()
	return <-ch
}

func MethodValUser(b *Box) func() int {
	return b.Inc
}

func main() {
	ch := make(chan int)
	go func() { ch <- 7 }()
	b := &Box{N: 1}
	mv := MethodValUser(b)
	_ = RangeDeferRecover(mv()) + SpinLoop(10000) + SuspendWithDefer(ch)
}
`

	t.Run("EndToEnd_GoIR_Preempt_Coro_Lower_Agreement", func(t *testing.T) {
		pkg, spec := buildSyntheticAuditGoIR(t, pkgPath, src)

		deferChainSym := pkgPath + ".$deferChain"
		dcFn := pkg.Func(deferChainSym)
		if !dcFn.Valid() || !dcFn.IsDefined() {
			t.Fatalf("missing synthesized %s in GoIR", deferChainSym)
		}
		if !dcFn.HasLoops() {
			t.Fatalf("%s must contain a drain loop", deferChainSym)
		}
		if !dcFn.SuppressLoopPreempt() {
			t.Fatalf("%s must carry PolicyNoLoopPreempt", deferChainSym)
		}
		mvalSym := pkgPath + ".MethodValUser$mval1"
		if !pkg.Func(mvalSym).Valid() {
			t.Fatalf("missing synthesized method-value thunk %s", mvalSym)
		}

		facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{
			EntryID:           pkgPath,
			EnableLoopPreempt: true,
		})
		if !facts.LoopPreemptActive() {
			t.Fatalf("expected LoopPreemptActive() == true due to goroutine spawn")
		}

		// 1. Real preempt.Run must poll user loops and MUST NOT poll .$deferChain.
		work := pkg.Derive()
		if err := preempt.Run(work, facts, preempt.Options{}); err != nil {
			t.Fatalf("preempt.Run: %v", err)
		}
		if polls := countGoIROp(work.Func(deferChainSym), goir.OpPreemptCheck); polls != 0 {
			t.Fatalf("preempt.Run injected %d OpPreemptCheck(s) into %s (want 0)", polls, deferChainSym)
		}
		spinFn := work.Func(pkgPath + ".SpinLoop")
		if polls := countGoIROp(spinFn, goir.OpPreemptCheck); polls == 0 {
			t.Fatalf("preempt.Run injected 0 OpPreemptCheck(s) into user SpinLoop (expected active preemption)")
		}

		// Negative mutant: stripping PolicyNoLoopPreempt from .$deferChain must
		// cause preempt.Run to inject OpPreemptCheck (proving the policy flag
		// is load-bearing and prevents accidental loop-preemption splitting).
		mutWork := pkg.Derive()
		mutDC := mutWork.Func(deferChainSym)
		fb := mutDC.CloneInto(mutWork)
		fb.SetPolicy(mutDC.Policy() &^ goir.PolicyNoLoopPreempt)
		mutWork.ReplaceFunc(fb)
		if err := preempt.Run(mutWork, facts, preempt.Options{}); err != nil {
			t.Fatalf("mutant preempt.Run: %v", err)
		}
		if polls := countGoIROp(mutWork.Func(deferChainSym), goir.OpPreemptCheck); polls == 0 {
			t.Fatalf("negative mutant expected OpPreemptCheck in %s when PolicyNoLoopPreempt is stripped", deferChainSym)
		}

		// 2. Real coro.LowerInto must emit canonical $resume / $deferUnwind / $resumeUnwind symbols.
		if err := coro.LowerInto(work, facts, coro.Options{Mode: coro.ModeStackless}); err != nil {
			t.Fatalf("coro.LowerInto: %v", err)
		}
		baseSusp := pkgPath + ".SuspendWithDefer"
		for _, wantSym := range []string{
			baseSusp + coro.ResumeSymSuffix,
			baseSusp + coro.DeferUnwindSymSuffix,
			baseSusp + coro.ResumeUnwindSymSuffix,
		} {
			fn := work.Func(wantSym)
			if !fn.Valid() || !fn.IsDefined() {
				t.Fatalf("coro.LowerInto missing expected synthetic symbol %s", wantSym)
			}
		}

		// 3. Real lower.Run must apply matching unwind/noinline/visibility attrs.
		cgu, err := lower.Run(work, facts, lower.Options{
			Target: spec,
			GCCaps: gc.ProfilePrecise.Caps(),
			Cache:  &ssa.Cache{},
		})
		if err != nil {
			t.Fatalf("lower.Run: %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}

		// $deferUnwind and $resumeUnwind must be internal+hidden+noinline+cold.
		for _, suf := range []string{coro.DeferUnwindSymSuffix, coro.ResumeUnwindSymSuffix} {
			lf := cgu.Func(baseSusp + suf)
			if lf == nil {
				t.Fatalf("missing LIR func %s", baseSusp+suf)
			}
			if lf.Spec.Linkage != lir.LinkInternal || lf.Spec.Vis != lir.VisHidden {
				t.Fatalf("%s linkage/vis = (%v,%v), want (Internal,Hidden)", lf.Spec.Sym, lf.Spec.Linkage, lf.Spec.Vis)
			}
			if !lf.Spec.HasAttr(lir.AttrNoInline) || !lf.Spec.HasAttr(lir.AttrCold) {
				t.Fatalf("%s missing AttrNoInline|AttrCold: %#x", lf.Spec.Sym, lf.Spec.Attr)
			}
		}

		// .$deferChain indirect call must carry FlagNoInline so recover() sees the frame.
		dcLIR := cgu.Func(deferChainSym)
		if dcLIR == nil {
			t.Fatalf("missing LIR func %s", deferChainSym)
		}
		indirectCalls := 0
		for bi := range dcLIR.NumBlocks() {
			b := dcLIR.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := dcLIR.Value(b.ValueID(vi))
				if v.Op == lir.OpCallIndirect {
					indirectCalls++
					if !v.HasFlag(lir.FlagNoInline) {
						t.Fatalf("%s OpCallIndirect missing FlagNoInline", deferChainSym)
					}
				}
			}
		}
		if indirectCalls == 0 {
			t.Fatalf("%s expected >= 1 OpCallIndirect in LIR", deferChainSym)
		}

		// RangeDeferRecover reaches recover() via .$deferChain and must preserve its frame.
		rdLIR := cgu.Func(pkgPath + ".RangeDeferRecover")
		if rdLIR == nil || !rdLIR.Spec.HasAttr(lir.AttrNoInline) || !rdLIR.Spec.HasAttr(lir.AttrNoTailCalls) {
			t.Fatalf("RangeDeferRecover must carry AttrNoInline|AttrNoTailCalls via .$deferChain recover propagation")
		}

		// Method-value thunk must survive coro + LIR lowering cleanly.
		if cgu.Func(mvalSym) == nil {
			t.Fatalf("missing lowered LIR func for method-value thunk %s", mvalSym)
		}
	})

	t.Run("ZeroDrift_AST_Predicate_Parity_Coro_Lower_Runtime", func(t *testing.T) {
		pclntabPath := filepath.Join("..", "runtime", "overlay", "_files", "runtime", "pclntab.go")
		pclntabBytes, err := os.ReadFile(pclntabPath)
		if err != nil {
			t.Fatalf("read %s: %v", pclntabPath, err)
		}
		runtimePCLN, err := extractStringEqLiterals(string(pclntabBytes), "pclntab.go", "rtIsDeferUnwindSymName")
		if err != nil {
			t.Fatal(err)
		}

		unwindAttrsPath := filepath.Join("..", "lower", "unwind_attrs.go")
		unwindBytes, err := os.ReadFile(unwindAttrsPath)
		if err != nil {
			t.Fatalf("read %s: %v", unwindAttrsPath, err)
		}
		unwindAttrsSrc := string(unwindBytes)

		lowerCoroUnw, err := extractSuffixLiterals(unwindAttrsSrc, "unwind_attrs.go", "isCoroDeferUnwindFunc", "HasSuffix")
		if err != nil {
			t.Fatal(err)
		}
		lowerMayRec, err := extractSuffixLiterals(unwindAttrsSrc, "unwind_attrs.go", "computePkgMayRecover", "HasSuffix")
		if err != nil {
			t.Fatal(err)
		}
		lowerCallAttrs, err := extractSuffixLiterals(unwindAttrsSrc, "unwind_attrs.go", "applyDeferRecoverCallAttrs", "HasSuffix")
		if err != nil {
			t.Fatal(err)
		}
		lowerResumeAttrs, err := extractSuffixLiterals(unwindAttrsSrc, "unwind_attrs.go", "applyResumeFuncAttrs", "HasSuffix")
		if err != nil {
			t.Fatal(err)
		}

		if errs := checkDeferUnwindPredicateParity(runtimePCLN, lowerCoroUnw, lowerMayRec, lowerCallAttrs, lowerResumeAttrs); len(errs) > 0 {
			t.Fatalf("cross-layer defer-unwind suffix drift detected:\n%s", strings.Join(errs, "\n"))
		}

		// Negative mutants: dropping ".$deferChain$" from runtime pclntab.go or
		// ".$deferChain" from unwind_attrs.go must be caught immediately.
		mutRT := make(map[string]bool, len(runtimePCLN))
		for k, v := range runtimePCLN {
			if k != ".$deferChain$" {
				mutRT[k] = v
			}
		}
		if errs := checkDeferUnwindPredicateParity(mutRT, lowerCoroUnw, lowerMayRec, lowerCallAttrs, lowerResumeAttrs); len(errs) == 0 {
			t.Fatal("parity gate failed to catch missing .$deferChain$ in pclntab.go:rtIsDeferUnwindSymName")
		}

		mutLower := make(map[string]bool, len(lowerMayRec))
		for k, v := range lowerMayRec {
			if k != ".$deferChain" {
				mutLower[k] = v
			}
		}
		if errs := checkDeferUnwindPredicateParity(runtimePCLN, lowerCoroUnw, mutLower, lowerCallAttrs, lowerResumeAttrs); len(errs) == 0 {
			t.Fatal("parity gate failed to catch missing .$deferChain in computePkgMayRecover")
		}
	})
}
