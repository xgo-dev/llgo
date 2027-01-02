package overlay_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/typelayout"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

type schedStructBudget struct {
	goirName  string
	shortName string
	maxSize   int64
	align     int64
	// requiredOffsets asserts exact ABI/cache-line field offsets; any listed
	// field must exist.
	requiredOffsets map[string]int64
	// maxFieldOffsets asserts upper bounds on field offsets (e.g. rtAllocG
	// clears [0, offsetof(g.allNext)) via memclrNoHeapPointers on reuse); any
	// listed field must exist.
	maxFieldOffsets map[string]int64
	// multipleOf asserts total struct size is a multiple of cache-line stride.
	multipleOf int64
	// requireZeroPad asserts total_padding == 0 B across all struct fields and tail.
	requireZeroPad bool
}

// 64-bit scheduler struct size ceilings enforced by TestSchedCostStructSizeBudget.
// Tighten these ceilings whenever a compaction lands; never raise them without
// updating the measured baseline and justifying the per-G / cache-line impact.
var schedStructBudgets64 = []schedStructBudget{
	{
		goirName:       "runtime.g",
		shortName:      "g",
		maxSize:        232, // 224B + 8B cached *rtTimer for zero-alloc time.Sleep; still fits in 256B GC size class.
		align:          8,
		requireZeroPad: true,
		requiredOffsets: map[string]int64{
			"gcFrame":    0,
			"coro":       8,
			"m":          24,
			"execKind":   64,
			"role":       92,
			"inlineWait": 96,
			"inlineLeaf": 152,
			"timer":      224,
		},
	},
	{
		goirName:       "runtime.gCoroState",
		shortName:      "gCoroState",
		maxSize:        16, // rootFrame (+0) + activeFrame (+8); embedded at g+8 for bit-for-bit debugabi v4 parity.
		align:          8,
		requireZeroPad: true,
		requiredOffsets: map[string]int64{
			"rootFrame":   0,
			"activeFrame": 8,
		},
	},
	{
		goirName:   "runtime.pState",
		shortName:  "pState",
		maxSize:    2688, // 21 x 128B cache lines (head/tail/counters+gFree + 256-slot runq + isolated pTimers).
		align:      8,
		multipleOf: 128,
		requiredOffsets: map[string]int64{
			"id":                0,
			"m":                 8, // Isolated on cache line 0 (>= 120B from runqHead, >= 248B from runqTail/runnext).
			"runqHead":          128,
			"runqTail":          256,
			"runnext":           280,
			"runnextSliceStart": 296,
			"runq":              384,
			"coroDelta":         2432,
			"gFreeCnt":          2452,
			"gFreeHead":         2456,
			"timers":            2560,
		},
	},
	{
		goirName:  "runtime.mState",
		shortName: "mState",
		maxSize:   1960,
		align:     8,
		requiredOffsets: map[string]int64{
			"cState": 0, // Must remain at offset 0 for atomic syscall state transitions.
		},
	},
	{
		goirName:  "runtime.rtChan",
		shortName: "rtChan",
		maxSize:   88,
		align:     8,
		requiredOffsets: map[string]int64{
			"lock":       0,
			"qcount":     4,
			"closedFlag": 52,
		},
	},
	{
		goirName:       "runtime.sudog",
		shortName:      "sudog",
		maxSize:        56, // Down from 80B (selectState + packed completed/meta); 0B padding.
		align:          8,
		requireZeroPad: true,
	},
	{
		goirName:       "runtime.gInlineLeaf",
		shortName:      "gInlineLeaf",
		maxSize:        72, // Down from 96B (16B cframeHeader + 32B frame + 24B buf); 0B padding.
		align:          8,
		requireZeroPad: true,
	},
	{
		goirName:  "runtime.semaWaiter",
		shortName: "semaWaiter",
		maxSize:   32,
		align:     8,
	},
	{
		goirName:  "runtime.rtGFreeBatchPoolState",
		shortName: "rtGFreeBatchPoolState",
		maxSize:   1800, // 128B leading pad + 64 * 24B batches + 4B len + 124B tail pad.
		align:     8,
		requiredOffsets: map[string]int64{
			"batches": 128,
		},
	},
}

func buildRuntimeGoIRForLayout(t *testing.T, spec *target.Spec) (*types.Package, *goir.Package) {
	t.Helper()
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:       spec,
		GoMinor:      27,
		Freestanding: true,
	})
	if err != nil {
		t.Fatalf("overlay.Resolve(runtime %s/%s): %v", spec.GOOS, spec.GOARCH, err)
	}
	fset := token.NewFileSet()
	astFiles := make([]*ast.File, 0, len(ps.Sources))
	fileDirs := make([]*directive.FileDirectives, 0, len(ps.Sources))
	for _, sf := range ps.Sources {
		f, perr := parser.ParseFile(fset, sf.Name, sf.Src, parser.ParseComments)
		if perr != nil {
			t.Fatalf("parse %s: %v", sf.Name, perr)
		}
		fd := directive.ParseFile(fset, f, spec.GOOS, spec.GOARCH, directive.ScopeRuntime)
		if ds := fd.Diagnostics(); len(ds) != 0 {
			t.Fatalf("directive errors in %s: %v", sf.Name, ds)
		}
		astFiles = append(astFiles, f)
		fileDirs = append(fileDirs, fd)
	}
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
	tpkg, err := (&types.Config{
		Target:    spec,
		Scope:     directive.ScopeRuntime,
		GoVersion: "go1.27",
	}).Check(fset, "runtime", astFiles, fileDirs, info)
	if err != nil {
		t.Fatalf("types.Check(runtime %s/%s): %v", spec.GOOS, spec.GOARCH, err)
	}
	goPkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         fileDirs,
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeRuntime,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, astFiles, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage(runtime %s/%s): %v", spec.GOOS, spec.GOARCH, err)
	}
	goPkg.Freeze()
	return tpkg, goPkg
}

func findGoIRNamedStruct(pkg *goir.Package, fullName string) (goir.Type, bool) {
	for i := 1; i < pkg.NumTypes(); i++ {
		ty := pkg.Type(goir.TypeID(i))
		if ty.Kind() == goir.TypeStruct && ty.Name() == fullName {
			return ty, true
		}
	}
	return goir.Type{}, false
}

func structTotalPadding(ty goir.Type) int64 {
	var cursor, totalPad int64
	for i := range ty.NumFields() {
		f := ty.Field(i)
		ft := ty.FieldType(i)
		if f.Offset > cursor {
			totalPad += f.Offset - cursor
		}
		cursor = f.Offset + ft.Size()
	}
	if ty.Size() > cursor {
		totalPad += ty.Size() - cursor
	}
	return totalPad
}

func formatStructBreakdown(ty goir.Type) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s: size=%dB align=%dB fields=%d\n", ty.Name(), ty.Size(), ty.Align(), ty.NumFields())
	var cursor int64
	var totalPad int64
	for i := range ty.NumFields() {
		f := ty.Field(i)
		ft := ty.FieldType(i)
		if f.Offset > cursor {
			gap := f.Offset - cursor
			totalPad += gap
			fmt.Fprintf(&sb, "  +%04d  <pad %dB>\n", cursor, gap)
		}
		typeLabel := ft.Name()
		if typeLabel == "" {
			typeLabel = ft.Kind().String()
		}
		fmt.Fprintf(&sb, "  +%04d  %-20s %4dB  (%s)\n", f.Offset, f.Name, ft.Size(), typeLabel)
		cursor = f.Offset + ft.Size()
	}
	if ty.Size() > cursor {
		tailPad := ty.Size() - cursor
		totalPad += tailPad
		fmt.Fprintf(&sb, "  +%04d  <tail-pad %dB>\n", cursor, tailPad)
	}
	fmt.Fprintf(&sb, "  total_padding=%dB payload=%dB", totalPad, ty.Size()-totalPad)
	return sb.String()
}

// TestSchedCostStructSizeBudget verifies compiled GoIR and lowered LIR struct
// layouts for core 64-bit runtime scheduler structures on darwin/arm64 and
// linux/amd64, enforcing strict size and offset ceilings so per-goroutine
// footprint and cache-line isolation never regress silently.
func TestSchedCostStructSizeBudget(t *testing.T) {
	targets := []struct {
		goos   string
		goarch string
	}{
		{goos: "darwin", goarch: "arm64"},
		{goos: "linux", goarch: "amd64"},
	}

	for _, tc := range targets {
		tc := tc
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, tc.goos, tc.goarch)
			tpkg, goPkg := buildRuntimeGoIRForLayout(t, spec)
			cgu := lir.NewCGU("runtime", spec.PtrSize())
			mapper := typelayout.NewMapper(goPkg, cgu, spec)
			sizes := tpkg.Sizes()
			scope := tpkg.GoPackage().Scope()

			for _, budget := range schedStructBudgets64 {
				goTy, ok := findGoIRNamedStruct(goPkg, budget.goirName)
				if !ok {
					t.Fatalf("%s/%s: missing GoIR struct %s", tc.goos, tc.goarch, budget.goirName)
				}
				physID, err := mapper.LowerMemType(goTy.ID())
				if err != nil {
					t.Fatalf("%s/%s: LowerMemType(%s): %v", tc.goos, tc.goarch, budget.goirName, err)
				}
				physTy := cgu.Type(physID)
				physFieldIdx := mapper.StructPhysFieldIndices(goTy.ID())

				obj := scope.Lookup(budget.shortName)
				if obj == nil {
					t.Fatalf("%s/%s: missing go/types object runtime.%s", tc.goos, tc.goarch, budget.shortName)
				}
				rawStruct, ok := obj.Type().Underlying().(*gotypes.Struct)
				if !ok {
					t.Fatalf("%s/%s: runtime.%s is not a struct", tc.goos, tc.goarch, budget.shortName)
				}
				frontendSize := sizes.Sizeof(rawStruct)

				if goTy.Size() != frontendSize {
					t.Errorf("%s/%s: %s GoIR size=%d disagrees with frontend size=%d",
						tc.goos, tc.goarch, budget.goirName, goTy.Size(), frontendSize)
				}
				if physTy.Size() != goTy.Size() {
					t.Errorf("%s/%s: %s LIR size=%d disagrees with GoIR size=%d",
						tc.goos, tc.goarch, budget.goirName, physTy.Size(), goTy.Size())
				}
				if goTy.Align() != budget.align || physTy.Align() != budget.align {
					t.Errorf("%s/%s: %s align GoIR=%d LIR=%d, want %d",
						tc.goos, tc.goarch, budget.goirName, goTy.Align(), physTy.Align(), budget.align)
				}
				if goTy.Size() > budget.maxSize {
					t.Errorf("%s/%s: %s size=%dB exceeds budget <= %dB",
						tc.goos, tc.goarch, budget.goirName, goTy.Size(), budget.maxSize)
				}
				if budget.multipleOf > 0 && goTy.Size()%budget.multipleOf != 0 {
					t.Errorf("%s/%s: %s size=%dB is not a multiple of %dB",
						tc.goos, tc.goarch, budget.goirName, goTy.Size(), budget.multipleOf)
				}
				if budget.requireZeroPad {
					if pad := structTotalPadding(goTy); pad != 0 {
						t.Errorf("%s/%s: %s total_padding=%dB, want 0B\n%s",
							tc.goos, tc.goarch, budget.goirName, pad, formatStructBreakdown(goTy))
					}
				}

				// Cross-check every GoIR field offset against both go/types and LIR physical layout.
				rawFields := make([]*gotypes.Var, rawStruct.NumFields())
				for i := range rawFields {
					rawFields[i] = rawStruct.Field(i)
				}
				rawOffsets := sizes.Offsetsof(rawFields)
				fieldOffsets := make(map[string]int64, goTy.NumFields())
				for i := range goTy.NumFields() {
					f := goTy.Field(i)
					fieldOffsets[f.Name] = f.Offset
					if i < len(rawOffsets) && f.Offset != rawOffsets[i] {
						t.Errorf("%s/%s: %s.%s GoIR offset=%d disagrees with frontend offset=%d",
							tc.goos, tc.goarch, budget.goirName, f.Name, f.Offset, rawOffsets[i])
					}
					if i < len(physFieldIdx) && physFieldIdx[i] >= 0 {
						lirOff := physTy.FieldOffset(physFieldIdx[i])
						if lirOff != f.Offset {
							t.Errorf("%s/%s: %s.%s LIR offset=%d disagrees with GoIR offset=%d",
								tc.goos, tc.goarch, budget.goirName, f.Name, lirOff, f.Offset)
						}
					}
				}

				for fname, wantOff := range budget.requiredOffsets {
					gotOff, exists := fieldOffsets[fname]
					if !exists {
						t.Errorf("%s/%s: %s missing required field %q", tc.goos, tc.goarch, budget.goirName, fname)
					} else if gotOff != wantOff {
						t.Errorf("%s/%s: offsetof(%s.%s) = %d, want %d",
							tc.goos, tc.goarch, budget.goirName, fname, gotOff, wantOff)
					}
				}
				for fname, maxOff := range budget.maxFieldOffsets {
					gotOff, exists := fieldOffsets[fname]
					if !exists {
						t.Errorf("%s/%s: %s missing budgeted field %q", tc.goos, tc.goarch, budget.goirName, fname)
					} else if gotOff > maxOff {
						t.Errorf("%s/%s: offsetof(%s.%s) = %d exceeds budget <= %d",
							tc.goos, tc.goarch, budget.goirName, fname, gotOff, maxOff)
					}
				}

				t.Logf("%s/%s: %s size=%dB (budget<=%dB) align=%dB",
					tc.goos, tc.goarch, budget.goirName, goTy.Size(), budget.maxSize, goTy.Align())
				if budget.goirName == "runtime.g" {
					t.Logf("%s/%s: %s\n%s", tc.goos, tc.goarch, budget.goirName, formatStructBreakdown(goTy))
				}
			}
		})
	}
}
