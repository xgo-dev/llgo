package overlay_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

// TestTLABABIRuntimeLayoutParity deterministically verifies that every struct
// offset, size-class table, MemProfile threshold, and concurrent-mark flush
// invariant shared between compiler inline TLAB bump lowering (internal/runtime/gc)
// and the Go runtime overlay matches 100% identically.
func TestTLABABIRuntimeLayoutParity(t *testing.T) {
	t.Parallel()

	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:  &target.Spec{GOOS: "linux", GOARCH: "amd64"},
		GoMinor: 27,
	})
	if err != nil {
		t.Fatalf("Resolve(runtime): %v", err)
	}
	srcByName := make(map[string]string, len(ps.Sources))
	for _, sf := range ps.Sources {
		srcByName[sf.Name] = string(sf.Src)
	}

	parseFile := func(name string) *ast.File {
		src := srcByName[name]
		if src == "" {
			t.Fatalf("missing runtime overlay source %s", name)
		}
		f, perr := parser.ParseFile(token.NewFileSet(), name, src, 0)
		if perr != nil {
			t.Fatalf("parse %s: %v", name, perr)
		}
		return f
	}

	// 1. Verify tlsState.mcache byte offset on 64-bit matches gc.TLSLayoutForTarget(8, 8).MCacheOffset.
	schedFile := parseFile("sched.go")
	fieldSize64 := func(expr ast.Expr) (int64, int64) {
		switch x := expr.(type) {
		case *ast.StarExpr:
			return 8, 8
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok && id.Name == "unsafe" && x.Sel.Name == "Pointer" {
				return 8, 8
			}
		case *ast.Ident:
			switch x.Name {
			case "uint32", "int32":
				return 4, 4
			case "uint64", "int64", "uintptr", "int", "uint":
				return 8, 8
			}
		}
		t.Fatalf("unsupported tlsState field type %T", expr)
		return 0, 0
	}

	var foundTLS, foundMState bool
	for _, decl := range schedFile.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, sp := range gd.Specs {
			ts, ok := sp.(*ast.TypeSpec)
			if !ok {
				continue
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				continue
			}
			switch ts.Name.Name {
			case "tlsState":
				foundTLS = true
				var off int64
				mcacheOff := int64(-1)
				for _, f := range st.Fields.List {
					sz, al := fieldSize64(f.Type)
					for _, name := range f.Names {
						if rem := off % al; rem != 0 {
							off += al - rem
						}
						if name.Name == "mcache" {
							mcacheOff = off
						}
						off += sz
					}
				}
				wantOff := gc.TLSLayoutForTarget(8, 8).MCacheOffset
				if mcacheOff != wantOff {
					t.Errorf("sched.go tlsState.mcache offset = %d, want %d", mcacheOff, wantOff)
				}

			case "mState":
				foundMState = true
				var tlabField *ast.Field
				for _, f := range st.Fields.List {
					for _, name := range f.Names {
						if name.Name == "tlab" {
							tlabField = f
						}
					}
				}
				if tlabField == nil {
					t.Fatal("sched.go mState missing tlab field")
				}
				// Expect exact SoA type [2][48]unsafe.Pointer so cur=[0][bin], end=[1][bin].
				outer, ok := tlabField.Type.(*ast.ArrayType)
				if !ok {
					t.Fatalf("mState.tlab is %T, want [2][48]unsafe.Pointer", tlabField.Type)
				}
				outerLen, _ := strconv.Atoi(outer.Len.(*ast.BasicLit).Value)
				inner, ok := outer.Elt.(*ast.ArrayType)
				if !ok {
					t.Fatalf("mState.tlab element is %T, want [48]unsafe.Pointer", outer.Elt)
				}
				innerLen, _ := strconv.Atoi(inner.Len.(*ast.BasicLit).Value)
				sel, ok := inner.Elt.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "Pointer" {
					t.Fatalf("mState.tlab leaf is %T, want unsafe.Pointer", inner.Elt)
				}
				if outerLen != 2 || innerLen != gc.TLABNumBins {
					t.Errorf("mState.tlab dims = [%d][%d], want [2][%d]", outerLen, innerLen, gc.TLABNumBins)
				}
				for bin := 0; bin < gc.TLABNumBins; bin++ {
					if got := gc.TLABCurOffset(bin, 8); got != int64(bin*8) {
						t.Fatalf("TLABCurOffset(%d) = %d, want %d", bin, got, bin*8)
					}
					if got := gc.TLABEndOffset(bin, 8); got != int64((gc.TLABNumBins+bin)*8) {
						t.Fatalf("TLABEndOffset(%d) = %d, want %d", bin, got, (gc.TLABNumBins+bin)*8)
					}
				}
			}
		}
	}
	if !foundTLS || !foundMState {
		t.Fatalf("sched.go missing structs: foundTLS=%v foundMState=%v", foundTLS, foundMState)
	}

	// 2. Verify gcSmallClassTable and gcClassSizeTab[0:12] in gc_heap.go match internal/runtime/gc.
	heapFile := parseFile("gc_heap.go")
	var evalStr func(ast.Expr) string
	evalStr = func(e ast.Expr) string {
		switch x := e.(type) {
		case *ast.BasicLit:
			s, err := strconv.Unquote(x.Value)
			if err != nil {
				t.Fatalf("unquote %s: %v", x.Value, err)
			}
			return s
		case *ast.BinaryExpr:
			if x.Op == token.ADD {
				return evalStr(x.X) + evalStr(x.Y)
			}
		}
		t.Fatalf("unexpected gcSmallClassTable expr %T", e)
		return ""
	}
	var gotSmallTab string
	var gotClassSizes []int
	for _, decl := range heapFile.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, sp := range gd.Specs {
			vs, ok := sp.(*ast.ValueSpec)
			if !ok || len(vs.Names) == 0 || len(vs.Values) == 0 {
				continue
			}
			switch vs.Names[0].Name {
			case "gcSmallClassTable":
				gotSmallTab = evalStr(vs.Values[0])
			case "gcClassSizeTab":
				cl, ok := vs.Values[0].(*ast.CompositeLit)
				if !ok {
					t.Fatalf("gcClassSizeTab is %T", vs.Values[0])
				}
				for _, el := range cl.Elts {
					bl := el.(*ast.BasicLit)
					v, err := strconv.Atoi(bl.Value)
					if err != nil {
						t.Fatalf("atoi %s: %v", bl.Value, err)
					}
					gotClassSizes = append(gotClassSizes, v)
				}
			}
		}
	}
	if len(gotSmallTab) != len(gc.TLABSmallClassTable) {
		t.Fatalf("gcSmallClassTable len = %d, want %d", len(gotSmallTab), len(gc.TLABSmallClassTable))
	}
	for i := range gc.TLABSmallClassTable {
		if gotSmallTab[i] != gc.TLABSmallClassTable[i] {
			t.Errorf("gcSmallClassTable[%d] = %d, want %d", i, gotSmallTab[i], gc.TLABSmallClassTable[i])
		}
	}
	if len(gotClassSizes) != gc.TLABNumTotalClasses {
		t.Fatalf("gcClassSizeTab len = %d, want %d", len(gotClassSizes), gc.TLABNumTotalClasses)
	}
	for i := 0; i < gc.TLABNumSmallClasses; i++ {
		if gotClassSizes[i] != int(gc.TLABClassSizeTab[i]) {
			t.Errorf("gcClassSizeTab[%d] = %d, want %d", i, gotClassSizes[i], gc.TLABClassSizeTab[i])
		}
	}

	// 3. Verify gcMProfDirectMaxRate matches across all MemProfile overlay variants.
	for _, cfg := range []struct {
		name string
		cfg  overlay.Config
		file string
	}{
		{"enabled", overlay.Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, GoMinor: 27}, "pprof_sampling.go"},
		{"pruned", overlay.Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, GoMinor: 27, DisableMemProfile: true}, "pprof_mprof_pruned.go"},
		{"freestanding", overlay.Config{Target: &target.Spec{GOOS: "wasip1", GOARCH: "wasm"}, GoMinor: 27, Freestanding: true}, "pprof_mprof_stub.go"},
	} {
		rps, rerr := overlay.Resolve("runtime", cfg.cfg)
		if rerr != nil {
			t.Fatalf("Resolve(%s): %v", cfg.name, rerr)
		}
		var src string
		for _, sf := range rps.Sources {
			if sf.Name == cfg.file {
				src = string(sf.Src)
			}
		}
		if src == "" {
			t.Fatalf("%s: missing %s", cfg.name, cfg.file)
		}
		f, perr := parser.ParseFile(token.NewFileSet(), cfg.file, src, 0)
		if perr != nil {
			t.Fatalf("parse %s: %v", cfg.file, perr)
		}
		foundRate := false
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, sp := range gd.Specs {
				vs, ok := sp.(*ast.ValueSpec)
				if !ok || len(vs.Names) == 0 || vs.Names[0].Name != "gcMProfDirectMaxRate" {
					continue
				}
				v, err := strconv.ParseInt(vs.Values[0].(*ast.BasicLit).Value, 10, 64)
				if err != nil {
					t.Fatalf("%s gcMProfDirectMaxRate: %v", cfg.file, err)
				}
				if v != gc.TLABMemProfileDirectMaxRate {
					t.Errorf("%s gcMProfDirectMaxRate = %d, want %d", cfg.file, v, gc.TLABMemProfileDirectMaxRate)
				}
				foundRate = true
			}
		}
		if !foundRate {
			t.Errorf("%s missing gcMProfDirectMaxRate const", cfg.file)
		}
	}

	// 4. Verify concurrent-mark bounded TLAB refill, allocate-black ordering,
	//    unallocated tail rollback, and mcache attachment points.
	mcacheSrc := strings.ReplaceAll(srcByName["gc_mcache.go"], "\r\n", "\n")
	if !strings.Contains(mcacheSrc, "inMark := rtAtomicLoad32(&gcPhase) == gcPhaseMark") ||
		!strings.Contains(mcacheSrc, "gcTLABMarkMaxBytes") ||
		!strings.Contains(mcacheSrc, "gcTLABMarkMaxSlots") ||
		!strings.Contains(mcacheSrc, "gcSetBitRangeAtomic(&sp.markBits, startSlot, run)") ||
		!strings.Contains(mcacheSrc, "gcClearBitRangeAtomic(&sp.markBits, curSlot, unused)") {
		t.Fatal("gc_mcache.go lost concurrent-mark bounded TLAB refill / allocate-black rollback invariants")
	}
	if !strings.Contains(mcacheSrc, "gcSetTLABPtr(&mp.tlab[0][bin], nil)") ||
		!strings.Contains(mcacheSrc, "gcSetTLABPtr(&mp.tlab[1][bin], nil)") {
		t.Fatal("gc_mcache.go:gcSetTLABRange lost SoA TLAB nil-clearing on run <= 1")
	}
	collectSrc := srcByName["gc_collect_multim.go"]
	if strings.Count(collectSrc, "gcFlushAllTLABs()") < 2 {
		t.Fatal("gc_collect_multim.go must flush all TLABs via gcFlushAllTLABs() at STW mark start/end")
	}
	schedMSrc := srcByName["sched_m.go"]
	if !strings.Contains(schedMSrc, "unsafe.Pointer(&gMainM.tlab[0])") ||
		!strings.Contains(schedMSrc, "unsafe.Pointer(&mp.tlab[0])") {
		t.Fatal("sched_m.go must attach gTLS.mcache to &m.tlab[0]")
	}
}
