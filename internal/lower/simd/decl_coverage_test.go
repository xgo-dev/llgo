package simd_test

import (
	"bytes"
	"fmt"
	"go/ast"
	gobuild "go/build"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

type simdGap struct {
	id     string
	reason string
}

type simdCheck struct {
	id     string
	passed bool
	detail string
}

func evaluateSIMDRatchet(checks []simdCheck, gaps []simdGap) (passed, tracked int, violations []string) {
	gapReason := make(map[string]string, len(gaps))
	for _, g := range gaps {
		if strings.TrimSpace(g.id) == "" || strings.TrimSpace(g.reason) == "" {
			violations = append(violations, fmt.Sprintf("invalid-gap: %+v", g))
			continue
		}
		if _, dup := gapReason[g.id]; dup {
			violations = append(violations, fmt.Sprintf("duplicate-gap: %s", g.id))
			continue
		}
		gapReason[g.id] = g.reason
	}
	seen := make(map[string]bool, len(checks))
	for _, c := range checks {
		if seen[c.id] {
			violations = append(violations, fmt.Sprintf("duplicate-check: %s", c.id))
			continue
		}
		seen[c.id] = true
		reason, isGap := gapReason[c.id]
		if c.passed {
			if isGap {
				violations = append(violations, fmt.Sprintf("unexpected-pass: %s (remove from simdDeclGapManifest; old reason: %s)", c.id, reason))
			} else {
				passed++
			}
		} else {
			if isGap {
				tracked++
			} else {
				violations = append(violations, fmt.Sprintf("unexpected-fail: %s (%s)", c.id, c.detail))
			}
		}
	}
	for _, g := range gaps {
		if g.id != "" && !seen[g.id] {
			violations = append(violations, fmt.Sprintf("stale-gap: %s (never evaluated; reason: %s)", g.id, g.reason))
		}
	}
	return passed, tracked, violations
}

type gorootSIMDDecl struct {
	sym     string
	recv    string
	name    string
	params  []ast.Expr
	results []ast.Expr
}

type gorootVecDef struct {
	name     string
	elemName string
	lanes    int64
}

type archCoverageAudit struct {
	arch        string
	total       int
	lowered     int
	opTotals    map[string]int
	opLowered   map[string]int
	missingSyms []string
	verifyErr   error
}

func parseGorootArchSIMDDecls(goos, goarch string) (map[string]gorootVecDef, []gorootSIMDDecl, error) {
	dir := filepath.Join(runtime.GOROOT(), "src", "simd", "archsimd")
	ctx := gobuild.Default
	ctx.GOOS = goos
	ctx.GOARCH = goarch
	ctx.GOROOT = runtime.GOROOT()
	ctx.CgoEnabled = false
	ctx.BuildTags = []string{"goexperiment.simd"}

	bpkg, err := ctx.ImportDir(dir, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("ImportDir(simd/archsimd, %s/%s): %w", goos, goarch, err)
	}

	vecs := make(map[string]gorootVecDef)
	var decls []gorootSIMDDecl
	fset := token.NewFileSet()

	for _, fname := range bpkg.GoFiles {
		f, err := parser.ParseFile(fset, filepath.Join(dir, fname), nil, 0)
		if err != nil {
			return nil, nil, fmt.Errorf("parse %s: %w", fname, err)
		}
		for _, d := range f.Decls {
			switch node := d.(type) {
			case *ast.GenDecl:
				if node.Tok != token.TYPE {
					continue
				}
				for _, spec := range node.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok {
						continue
					}
					st, ok := ts.Type.(*ast.StructType)
					if !ok || st.Fields == nil {
						continue
					}
					for _, fld := range st.Fields.List {
						if len(fld.Names) == 1 && fld.Names[0].Name == "vals" {
							arr, ok := fld.Type.(*ast.ArrayType)
							if !ok {
								continue
							}
							bl, ok := arr.Len.(*ast.BasicLit)
							if !ok {
								continue
							}
							lanes, err := strconv.ParseInt(bl.Value, 10, 64)
							if err != nil {
								continue
							}
							elemID, ok := arr.Elt.(*ast.Ident)
							if !ok {
								continue
							}
							vecs[ts.Name.Name] = gorootVecDef{
								name:     ts.Name.Name,
								elemName: elemID.Name,
								lanes:    lanes,
							}
						}
					}
				}
			case *ast.FuncDecl:
				if node.Body != nil || node.Name == nil {
					continue
				}
				recvName := ""
				var params []ast.Expr
				if node.Recv != nil && len(node.Recv.List) > 0 {
					rt := node.Recv.List[0].Type
					recvName = baseTypeIdent(rt)
					params = append(params, rt)
				}
				if node.Type.Params != nil {
					for _, fld := range node.Type.Params.List {
						n := max(len(fld.Names), 1)
						for range n {
							params = append(params, fld.Type)
						}
					}
				}
				var results []ast.Expr
				if node.Type.Results != nil {
					for _, fld := range node.Type.Results.List {
						n := max(len(fld.Names), 1)
						for range n {
							results = append(results, fld.Type)
						}
					}
				}
				sym := "simd/archsimd." + node.Name.Name
				if recvName != "" {
					sym = "(simd/archsimd." + recvName + ")." + node.Name.Name
				}
				decls = append(decls, gorootSIMDDecl{
					sym:     sym,
					recv:    recvName,
					name:    node.Name.Name,
					params:  params,
					results: results,
				})
			}
		}
	}
	slices.SortFunc(decls, func(a, b gorootSIMDDecl) int {
		return strings.Compare(a.sym, b.sym)
	})
	return vecs, decls, nil
}

func baseTypeIdent(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.StarExpr:
		return baseTypeIdent(x.X)
	}
	return ""
}

func goirBasicForName(name string) (goir.TypeKind, bool) {
	switch name {
	case "bool":
		return goir.TypeBool, true
	case "int":
		return goir.TypeInt, true
	case "int8":
		return goir.TypeInt8, true
	case "int16":
		return goir.TypeInt16, true
	case "int32":
		return goir.TypeInt32, true
	case "int64":
		return goir.TypeInt64, true
	case "uint":
		return goir.TypeUint, true
	case "uint8", "byte":
		return goir.TypeUint8, true
	case "uint16":
		return goir.TypeUint16, true
	case "uint32":
		return goir.TypeUint32, true
	case "uint64":
		return goir.TypeUint64, true
	case "uintptr":
		return goir.TypeUintptr, true
	case "float32":
		return goir.TypeFloat32, true
	case "float64":
		return goir.TypeFloat64, true
	case "string":
		return goir.TypeString, true
	default:
		return 0, false
	}
}

func isLoweredSIMDDecl(fn *lir.Func) bool {
	if fn == nil || fn.NumBlocks() == 0 {
		return false
	}
	if fn.NumBlocks() == 1 {
		b := fn.Block(0)
		if b.Kind() == lir.BlockUnreachable {
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op == lir.OpHWIntrinsic && v.AuxInt == int64(lir.HWTrap) {
					return false
				}
			}
		}
	}
	return true
}

func verifySIMDModuleIR(irText, modName string) error {
	var optCands, asCands, clangCands []string
	optCands = append(optCands, "opt")
	asCands = append(asCands, "llvm-as")
	clangCands = append(clangCands, "clang")
	for _, v := range []string{"23", "22", "21", "20", "19", "18"} {
		optCands = append(optCands, "opt-"+v)
		asCands = append(asCands, "llvm-as-"+v)
		clangCands = append(clangCands, "clang-"+v)
	}
	optCands = append(optCands, "/opt/homebrew/opt/llvm/bin/opt", "/opt/homebrew/bin/opt", "/usr/local/opt/llvm/bin/opt")

	runVerify := func(cmd *exec.Cmd, tool string) error {
		cmd.Stdin = strings.NewReader(irText)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("%s verify %s: %v\n%s", tool, modName, err, strings.TrimSpace(stderr.String()))
		}
		return nil
	}
	for _, cand := range optCands {
		if p, err := exec.LookPath(cand); err == nil {
			return runVerify(exec.Command(p, "-passes=verify", "-disable-output"), "opt")
		}
	}
	for _, cand := range asCands {
		if p, err := exec.LookPath(cand); err == nil {
			return runVerify(exec.Command(p, "-o", os.DevNull), "llvm-as")
		}
	}
	for _, cand := range clangCands {
		if p, err := exec.LookPath(cand); err == nil {
			return runVerify(exec.Command(p, "-x", "ir", "-O0", "-S", "-emit-llvm", "-Wno-override-module", "-o", os.DevNull, "-"), "clang")
		}
	}
	return nil
}

func auditArchSIMDDeclarations(archName, goos, goarch string) archCoverageAudit {
	res := archCoverageAudit{
		arch:      archName,
		opTotals:  make(map[string]int),
		opLowered: make(map[string]int),
	}
	spec, err := target.Resolve(goos, goarch, "")
	if err != nil {
		res.verifyErr = err
		return res
	}
	vecs, decls, err := parseGorootArchSIMDDecls(goos, goarch)
	if err != nil {
		res.verifyErr = err
		return res
	}

	pkg := goir.NewPackage("simd/archsimd", spec.WordSize(), spec.PtrSize())
	vecTypeIDs := make(map[string]goir.TypeID, len(vecs))
	basicCache := make(map[goir.TypeKind]goir.TypeID)
	getBasic := func(k goir.TypeKind) goir.TypeID {
		if id, ok := basicCache[k]; ok {
			return id
		}
		id := pkg.AddBasicType(k)
		basicCache[k] = id
		return id
	}
	for name, vd := range vecs {
		ek, ok := goirBasicForName(vd.elemName)
		if !ok {
			res.verifyErr = fmt.Errorf("%s: unknown vector element %q for %s", archName, vd.elemName, name)
			return res
		}
		id := pkg.DeclareNamedType("simd/archsimd." + name)
		pkg.CompleteVectorType(id, getBasic(ek), vd.lanes, 16)
		vecTypeIDs[name] = id
	}

	var resolveType func(e ast.Expr) (goir.TypeID, error)
	resolveType = func(e ast.Expr) (goir.TypeID, error) {
		switch x := e.(type) {
		case *ast.Ident:
			if id, ok := vecTypeIDs[x.Name]; ok {
				return id, nil
			}
			if k, ok := goirBasicForName(x.Name); ok {
				return getBasic(k), nil
			}
			return 0, fmt.Errorf("unknown ident type %q", x.Name)
		case *ast.StarExpr:
			elem, err := resolveType(x.X)
			if err != nil {
				return 0, err
			}
			return pkg.AddPointerType(elem), nil
		case *ast.ArrayType:
			elem, err := resolveType(x.Elt)
			if err != nil {
				return 0, err
			}
			if x.Len == nil {
				return pkg.AddSliceType(elem), nil
			}
			bl, ok := x.Len.(*ast.BasicLit)
			if !ok {
				return 0, fmt.Errorf("non-literal array len %T", x.Len)
			}
			n, err := strconv.ParseInt(bl.Value, 10, 64)
			if err != nil {
				return 0, err
			}
			return pkg.AddArrayType(elem, n), nil
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok && id.Name == "unsafe" && x.Sel.Name == "Pointer" {
				return getBasic(goir.TypeUnsafePtr), nil
			}
			return 0, fmt.Errorf("unknown selector type %s.%s", baseTypeIdent(x.X), x.Sel.Name)
		default:
			return 0, fmt.Errorf("unsupported type expr %T", e)
		}
	}

	for _, d := range decls {
		pTypes := make([]goir.TypeID, 0, len(d.params))
		for _, pe := range d.params {
			tid, err := resolveType(pe)
			if err != nil {
				res.verifyErr = fmt.Errorf("%s: param type for %s: %w", archName, d.sym, err)
				return res
			}
			pTypes = append(pTypes, tid)
		}
		rTypes := make([]goir.TypeID, 0, len(d.results))
		for _, re := range d.results {
			tid, err := resolveType(re)
			if err != nil {
				res.verifyErr = fmt.Errorf("%s: result type for %s: %w", archName, d.sym, err)
				return res
			}
			rTypes = append(rTypes, tid)
		}
		sig := pkg.AddFuncType(pTypes, rTypes, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder(d.sym, sig)
		pkg.AddFunc(fb)
	}

	pkg.Freeze()
	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec})
	if err != nil {
		res.verifyErr = fmt.Errorf("lower.Run(%s): %w", archName, err)
		return res
	}
	if err := cgu.Verify(); err != nil {
		res.verifyErr = fmt.Errorf("cgu.Verify(%s): %w", archName, err)
		return res
	}

	for _, d := range decls {
		res.total++
		res.opTotals[d.name]++
		if isLoweredSIMDDecl(cgu.Func(d.sym)) {
			res.lowered++
			res.opLowered[d.name]++
		} else {
			res.missingSyms = append(res.missingSyms, d.sym)
		}
	}
	slices.Sort(res.missingSyms)

	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
	if err != nil {
		res.verifyErr = fmt.Errorf("EmitIR(%s): %w", archName, err)
		return res
	}
	res.verifyErr = verifySIMDModuleIR(ir, "archsimd/"+archName)
	return res
}

// checkBridgeNamedVectorConvert probes the real frontend -> goir -> lower ->
// EmitIR -> opt-verify path for defined vector types wrapping simd/archsimd
// (the exact pattern used by simd/internal/bridge: `type Int32x4 archsimd.Int32x4`).
func checkBridgeNamedVectorConvert() error {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		return err
	}
	checkOne := func(pkgPath, src string, imp gotypes.Importer) (*types.Package, *token.FileSet, *ast.File, *directive.FileDirectives, *gotypes.Info, error) {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "pkg.go", src, parser.ParseComments)
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		fd := directive.ParseFile(fset, f, spec.GOOS, spec.GOARCH, directive.ScopeStdPatch)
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
			Scope:     directive.ScopeStdPatch,
			Importer:  imp,
		}).Check(fset, pkgPath, []*ast.File{f}, []*directive.FileDirectives{fd}, info)
		return tpkg, fset, f, fd, info, err
	}

	const archStubSrc = `package archsimd
type v128 struct { _128 [0]func() }
type Int32x4 struct { int32x4 v128; vals [4]int32 }
`
	archTP, _, _, _, _, err := checkOne("simd/archsimd", archStubSrc, nil)
	if err != nil {
		return fmt.Errorf("typecheck archsimd stub: %w", err)
	}
	const bridgeSrc = `package bridge
import "simd/archsimd"
type Int32x4 archsimd.Int32x4
func Wrap(x archsimd.Int32x4) Int32x4 { return Int32x4(x) }
func Unwrap(x Int32x4) archsimd.Int32x4 { return archsimd.Int32x4(x) }
`
	imp := types.ImporterFromExportData(map[string][]byte{"simd/archsimd": archTP.ExportData()}, nil)
	bridgeTP, fset, file, fd, info, err := checkOne("simd/internal/bridge", bridgeSrc, imp)
	if err != nil {
		return fmt.Errorf("typecheck bridge: %w", err)
	}
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeStdPatch,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, bridgeTP, fset, []*ast.File{file}, info)
	if err != nil {
		return fmt.Errorf("goir.BuildPackage(bridge): %w", err)
	}
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec})
	if err != nil {
		return fmt.Errorf("lower.Run(bridge): %w", err)
	}
	if err := cgu.Verify(); err != nil {
		return fmt.Errorf("cgu.Verify(bridge): %w", err)
	}
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
	if err != nil {
		return fmt.Errorf("EmitIR(bridge): %w", err)
	}
	if strings.Contains(ir, "bitcast <") && strings.Contains(ir, " to {") {
		return fmt.Errorf("invalid vector-to-struct bitcast emitted for defined archsimd wrapper type")
	}
	return verifySIMDModuleIR(ir, "simd/internal/bridge")
}

func countPortableSIMDStubs() (stubCount, bridgeFiles int, err error) {
	simdDir := filepath.Join(runtime.GOROOT(), "src", "simd")
	fset := token.NewFileSet()
	full := filepath.Join(simdDir, "simd_stubs.go")
	if _, serr := os.Stat(full); serr == nil {
		f, perr := parser.ParseFile(fset, full, nil, 0)
		if perr != nil {
			return 0, 0, perr
		}
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Body == nil {
				stubCount++
			}
		}
	}
	if entries, rerr := os.ReadDir(filepath.Join(simdDir, "internal", "bridge")); rerr == nil {
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".go") {
				bridgeFiles++
			}
		}
	}
	return stubCount, bridgeFiles, nil
}

// simdDeclGapManifest explicitly tracks every missing Go 1.27 SIMD declaration
// family on dev. The moment a future change implements any tracked op, the
// ratchet fails with unexpected-pass until removed from this manifest.
var simdDeclGapManifest = []simdGap{
	{id: "archsimd/wasm:op:BitSelect", reason: "Wasm SIMD128 BitSelect (v128.bitselect) not yet lowered in internal/lower/simd"},
	{id: "archsimd/wasm:op:BroadcastFloat32x4", reason: "Wasm SIMD128 package-level Broadcast* decls not yet lowered in internal/lower/simd"},
	{id: "archsimd/wasm:op:BroadcastFloat64x2", reason: "Wasm SIMD128 package-level Broadcast* decls not yet lowered in internal/lower/simd"},
	{id: "archsimd/wasm:op:BroadcastInt16x8", reason: "Wasm SIMD128 package-level Broadcast* decls not yet lowered in internal/lower/simd"},
	{id: "archsimd/wasm:op:BroadcastInt32x4", reason: "Wasm SIMD128 package-level Broadcast* decls not yet lowered in internal/lower/simd"},
	{id: "archsimd/wasm:op:BroadcastInt64x2", reason: "Wasm SIMD128 package-level Broadcast* decls not yet lowered in internal/lower/simd"},
	{id: "archsimd/wasm:op:BroadcastInt8x16", reason: "Wasm SIMD128 package-level Broadcast* decls not yet lowered in internal/lower/simd"},
	{id: "archsimd/wasm:op:BroadcastUint16x8", reason: "Wasm SIMD128 package-level Broadcast* decls not yet lowered in internal/lower/simd"},
	{id: "archsimd/wasm:op:BroadcastUint32x4", reason: "Wasm SIMD128 package-level Broadcast* decls not yet lowered in internal/lower/simd"},
	{id: "archsimd/wasm:op:BroadcastUint64x2", reason: "Wasm SIMD128 package-level Broadcast* decls not yet lowered in internal/lower/simd"},
	{id: "archsimd/wasm:op:BroadcastUint8x16", reason: "Wasm SIMD128 package-level Broadcast* decls not yet lowered in internal/lower/simd"},
	{id: "archsimd/wasm:op:MulWidenHi", reason: "Wasm SIMD128 MulWidenHi not yet lowered in internal/lower/simd"},
	{id: "archsimd/wasm:op:RotateAllLeft", reason: "Wasm SIMD128 RotateAllLeft not yet lowered in internal/lower/simd"},
	{id: "archsimd/wasm:op:RotateAllRight", reason: "Wasm SIMD128 RotateAllRight not yet lowered in internal/lower/simd"},
	{id: "archsimd/wasm:op:ToMask", reason: "Wasm SIMD128 ToMask not yet lowered in internal/lower/simd"},
	{id: "simd/internal/bridge:named_vec_bitcast", reason: "goir archsimdVectorShape only matches pkg simd/archsimd; defined wrapper types like bridge.Int32x4 lower as struct and emit invalid LLVM bitcast from <4 x i32> to struct"},
	{id: "portable_simd:midway_rewriter", reason: "portable simd Midway AST/type specialization rewriter for simd_stubs.go not yet implemented on dev"},
}

func TestSIMDDeclarationCoverageRatchet(t *testing.T) {
	if _, err := os.Stat(filepath.Join(runtime.GOROOT(), "src", "simd", "archsimd")); err != nil {
		t.Skipf("host GOROOT lacks src/simd/archsimd (requires Go 1.27+): %v", err)
	}

	targets := []struct {
		name   string
		goos   string
		goarch string
	}{
		{"amd64", "linux", "amd64"},
		{"arm64", "linux", "arm64"},
		{"wasm", "wasip1", "wasm"},
	}

	audits := make([]archCoverageAudit, len(targets))
	var wg sync.WaitGroup
	for i, tc := range targets {
		wg.Add(1)
		go func(idx int, name, goos, goarch string) {
			defer wg.Done()
			audits[idx] = auditArchSIMDDeclarations(name, goos, goarch)
		}(i, tc.name, tc.goos, tc.goarch)
	}
	wg.Wait()

	var checks []simdCheck
	for _, a := range audits {
		t.Logf("archsimd/%s: %d / %d bodyless decls lowered (%d missing); IR verify=%v",
			a.arch, a.lowered, a.total, len(a.missingSyms), a.verifyErr)
		checks = append(checks, simdCheck{
			id:     "archsimd/" + a.arch + ":ir_verify",
			passed: a.verifyErr == nil,
			detail: fmt.Sprintf("%v", a.verifyErr),
		})
		opNames := make([]string, 0, len(a.opTotals))
		for op := range a.opTotals {
			opNames = append(opNames, op)
		}
		slices.Sort(opNames)
		for _, op := range opNames {
			got := a.opLowered[op]
			want := a.opTotals[op]
			checks = append(checks, simdCheck{
				id:     "archsimd/" + a.arch + ":op:" + op,
				passed: got == want,
				detail: fmt.Sprintf("%d/%d lowered", got, want),
			})
		}
	}

	bridgeErr := checkBridgeNamedVectorConvert()
	checks = append(checks, simdCheck{
		id:     "simd/internal/bridge:named_vec_bitcast",
		passed: bridgeErr == nil,
		detail: fmt.Sprintf("%v", bridgeErr),
	})

	stubCount, bridgeFiles, err := countPortableSIMDStubs()
	if err != nil {
		t.Fatalf("countPortableSIMDStubs: %v", err)
	}
	t.Logf("portable simd: 0 / %d simd_stubs.go decls lowered; %d files in simd/internal/bridge; bridge bitcast=%v",
		stubCount, bridgeFiles, bridgeErr)

	_, midwayErr := os.Stat(filepath.Join("..", "..", "midway"))
	checks = append(checks,
		simdCheck{
			id:     "portable_simd:goroot_stubs_discovered",
			passed: stubCount > 0 && bridgeFiles > 0,
			detail: fmt.Sprintf("stubs=%d bridgeFiles=%d", stubCount, bridgeFiles),
		},
		simdCheck{
			id:     "portable_simd:midway_rewriter",
			passed: midwayErr == nil,
			detail: fmt.Sprintf("0/%d portable simd_stubs.go declarations lowered; Midway rewriter not yet on dev", stubCount),
		},
	)

	passed, tracked, violations := evaluateSIMDRatchet(checks, simdDeclGapManifest)
	t.Logf("[SIMD declaration ratchet] %d / %d op checks passed, %d tracked gaps", passed, len(checks), tracked)
	for _, v := range violations {
		t.Error(v)
	}
}
