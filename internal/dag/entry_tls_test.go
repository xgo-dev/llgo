package dag

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
)

func TestEntryMainTLSZeroInitAndRuntimeTLSFlag(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("minimal_dummy_tls_zero_initialized", func(t *testing.T) {
		cgu, err := buildEntryMainCGUWithOpts(spec, nil, "main.main", entryMainOpts{noUnwind: true})
		if err != nil {
			t.Fatal(err)
		}
		ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(ir, "runtime.gTLS") {
			t.Fatalf("minimal entry must not reference runtime.gTLS:\n%s", ir)
		}
		idxAlloca := strings.Index(ir, "alloca [64 x i8], align 8")
		idxMemset := strings.Index(ir, `call void @"llvm.memset.p0.i64"(ptr align 8 %v`)
		idxCall := strings.Index(ir, `call void @"main.main"(ptr swiftself nonnull dereferenceable(64) %v`)
		if idxAlloca < 0 || idxMemset < 0 || idxCall < 0 || idxMemset >= idxCall {
			t.Fatalf("dummy_tls must be zero-initialized via llvm.memset before main.main:\n%s", ir)
		}
	})

	t.Run("use_runtime_tls_even_with_empty_inits", func(t *testing.T) {
		cgu, err := buildEntryMainCGUWithOpts(spec, nil, "main.main", entryMainOpts{useRuntimeTLS: true})
		if err != nil {
			t.Fatal(err)
		}
		ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(ir, `@"runtime.gTLS" = external thread_local(initialexec) global i8`) {
			t.Fatalf("entry with useRuntimeTLS=true missing runtime.gTLS extern decl:\n%s", ir)
		}
		if strings.Contains(ir, "alloca [64 x i8]") {
			t.Fatalf("entry with useRuntimeTLS=true must not allocate dummy_tls:\n%s", ir)
		}
	})

	t.Run("non_minimal_plan_sets_useRuntimeTLS", func(t *testing.T) {
		sum := &goir.RawSummary{
			PkgPath: "main",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: "main.main", ReachUses: goir.ReachUses{RuntimeInit: goir.UsesAlloc}}},
		}
		facts := ipa.Analyze([]*goir.RawSummary{sum}, ipa.PlanOptions{EntryID: "main"})
		prep := &preparedBuild{
			spec:           spec,
			entryPkgPath:   "main",
			reachableOrder: []string{"main"},
			l2ByPkg:        map[string]*l2Entry{"main": {pkgPath: "main", rawSummary: sum}},
			facts:          facts,
		}
		_, opts := planExeEntryMain(prep, nil, build.Config{}, gc.ProfilePrecise, false, false)
		if !opts.useRuntimeTLS {
			t.Fatalf("non-minimal planExeEntryMain must set useRuntimeTLS=true, got %+v", opts)
		}
	})
}

func TestCodegenConfigDigestDistinguishesSaturatingFloatToInt(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	dOff := computeCodegenConfigDigest(spec, build.Config{OptLevel: build.OptO2}, "precise", coro.ModeStackless)
	dOn := computeCodegenConfigDigest(spec, build.Config{OptLevel: build.OptO2, SaturatingFloatToInt: true}, "precise", coro.ModeStackless)
	if dOff == dOn {
		t.Fatal("computeCodegenConfigDigest must distinguish SaturatingFloatToInt")
	}
}
