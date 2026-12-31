package build

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/crosscompile"
	gllvm "github.com/xgo-dev/llvm"
)

func TestESPDromDataSections(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target string
		tags   []string
	}{
		{"esp32s3", "xtensa", []string{"esp32s3", "esp", "llgo.baremetal.fiber"}},
		{"esp32c3flash", "riscv32-esp-elf", []string{"esp32c3", "esp", "esp32c3flash"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := &context{crossCompile: crosscompile.Export{LLVMTarget: tc.target, BuildTags: tc.tags}}
			lctx := gllvm.NewContext()
			defer lctx.Dispose()
			mod := lctx.NewModule("dromdata")
			defer mod.Dispose()
			arr := gllvm.ArrayType(lctx.Int8Type(), 16)
			allowed := gllvm.AddGlobal(mod, arr, "internal/strconv.pow10Tab")
			allowed.SetInitializer(gllvm.ConstNull(arr))
			other := gllvm.AddGlobal(mod, arr, "crypto/x509.notATable")
			other.SetInitializer(gllvm.ConstNull(arr))
			// A declaration has no storage and must not get a section.
			declared := gllvm.AddGlobal(mod, arr, "crypto/internal/fips140/nistec.p256PrecomputedEmbed")

			applyESPDromDataSections(ctx, mod)
			if got := allowed.Section(); got != espDromDataSection {
				t.Errorf("allowed global section = %q, want %q", got, espDromDataSection)
			}
			// The moved table must be constant: a writable global would make
			// the merged .rodata output section W and lose the fault a stray
			// write to the flash table must hit.
			if !allowed.IsGlobalConstant() {
				t.Errorf("allow-listed global is not constant: .rodata would become writable")
			}
			if got := other.Section(); got != "" {
				t.Errorf("unlisted global section = %q, want empty", got)
			}
			if other.IsGlobalConstant() {
				t.Errorf("unlisted global was marked constant")
			}
			if got := declared.Section(); got != "" {
				t.Errorf("declaration section = %q, want empty", got)
			}
		})
	}
}

func TestESPDromDataSectionsOnlyOnDromTargets(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target string
		tags   []string
	}{
		{"c3 sram profile", "riscv32-esp-elf", []string{"esp32c3", "esp"}},
		{"riscv32 other", "riscv32-esp-elf", []string{"esp32s3"}},
		{"xtensa without s3 tag", "xtensa", []string{"esp32"}},
		{"host", "x86_64-unknown-linux-gnu", []string{"esp32s3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := &context{crossCompile: crosscompile.Export{LLVMTarget: tc.target, BuildTags: tc.tags}}
			lctx := gllvm.NewContext()
			defer lctx.Dispose()
			mod := lctx.NewModule("dromdata-off")
			defer mod.Dispose()
			arr := gllvm.ArrayType(lctx.Int8Type(), 16)
			g := gllvm.AddGlobal(mod, arr, "internal/strconv.pow10Tab")
			g.SetInitializer(gllvm.ConstNull(arr))
			applyESPDromDataSections(ctx, mod)
			if got := g.Section(); got != "" {
				t.Errorf("section = %q on a non-DROM target, want empty", got)
			}
		})
	}
}

func TestESPDromDataSafeName(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{
		// Only the value arrays of range tables move; the RangeTable structs
		// themselves carry slice headers and the exported []*RangeTable
		// tables carry pointers, so both stay in SRAM.
		{"unicode._P$data", false},
		{"unicode._P$data$value$1", true},
		{"unicode.GraphicRanges$data", false},
		{"unicode.PrintRanges$data", false},
		{"unicode._CaseRanges$data", true},
		{"unicode.Categories", false},
		{"unicode.properties", true}, // allow-listed [256]uint8 table
		{"unicode.Version", false},
		{"unicode.init", false},
		{"runtime.zeroVal", false},
		{"internal/strconv.pow10Tab", true},
		// Pointer-bearing tables removed from the allow-list.
		{"crypto/tls.cipherSuites$data", false},
		{"time.longMonthNames$data", false},
		{"syscall.errors", false},
		{"reflect.kindNames$data", false},
		{"internal/godebugs.All$data", false},
		{"runtime/internal/runtime.boundsErrorFmts", false},
		{"internal/strconv.leftcheats$data", false},
	} {
		if got := espDromDataSafeName(tc.name); got != tc.want {
			t.Errorf("espDromDataSafeName(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestESPDromDataSkipsPointerTables(t *testing.T) {
	ctx := &context{crossCompile: crosscompile.Export{LLVMTarget: "xtensa", BuildTags: []string{"esp32s3"}}}
	lctx := gllvm.NewContext()
	defer lctx.Dispose()
	mod := lctx.NewModule("dromdata-ptr")
	defer mod.Dispose()

	ptrTy := gllvm.PointerType(lctx.Int8Type(), 0)
	strTy := gllvm.StructType([]gllvm.Type{ptrTy, lctx.Int64Type()}, false)
	sliceTy := gllvm.StructType([]gllvm.Type{ptrTy, lctx.Int64Type(), lctx.Int64Type()}, false)
	range16Ty := gllvm.StructType([]gllvm.Type{lctx.Int16Type(), lctx.Int16Type(), lctx.Int16Type()}, false)

	// Allow-listed names whose real type carries pointers: the pass must
	// leave them in SRAM even though the name matches.
	namedGlobal := func(name string, typ gllvm.Type) {
		g := gllvm.AddGlobal(mod, typ, name)
		g.SetInitializer(gllvm.ConstNull(typ))
	}
	namedGlobal("internal/strconv.pow10Tab", gllvm.ArrayType(ptrTy, 2))
	namedGlobal("unicode._C$data$value$0", gllvm.ArrayType(strTy, 3))
	namedGlobal("unicode.asciiFold", gllvm.StructType([]gllvm.Type{sliceTy, range16Ty}, false))
	// Value-only tables still move.
	namedGlobal("strconv.isPrint16$data", gllvm.ArrayType(lctx.Int16Type(), 8))
	namedGlobal("unicode._C$data$value$1", gllvm.ArrayType(range16Ty, 4))
	namedGlobal("math/rand.rngCooked", gllvm.ArrayType(lctx.Int64Type(), 8))
	// A pointer table that is no longer on the allow-list stays put too.
	namedGlobal("crypto/tls.cipherSuites$data", gllvm.ArrayType(ptrTy, 2))

	applyESPDromDataSections(ctx, mod)
	for name, wantMoved := range map[string]bool{
		"internal/strconv.pow10Tab":    false,
		"unicode._C$data$value$0":      false,
		"unicode.asciiFold":            false,
		"strconv.isPrint16$data":       true,
		"unicode._C$data$value$1":      true,
		"math/rand.rngCooked":          true,
		"crypto/tls.cipherSuites$data": false,
	} {
		g := mod.NamedGlobal(name)
		if g.IsNil() {
			t.Fatalf("global %q not found", name)
		}
		got := g.Section() == espDromDataSection
		if got != wantMoved {
			t.Errorf("%s: moved to DROM = %v, want %v", name, got, wantMoved)
		}
		if got && !g.IsGlobalConstant() {
			t.Errorf("%s: moved table is not constant", name)
		}
		if !got && g.IsGlobalConstant() {
			t.Errorf("%s: table left in SRAM was marked constant", name)
		}
	}
}

func TestESPDromDataValueOnly(t *testing.T) {
	lctx := gllvm.NewContext()
	defer lctx.Dispose()
	ptrTy := gllvm.PointerType(lctx.Int8Type(), 0)
	for _, tc := range []struct {
		name string
		typ  gllvm.Type
		want bool
	}{
		{"i8", lctx.Int8Type(), true},
		{"i64", lctx.Int64Type(), true},
		{"f64", lctx.DoubleType(), true},
		{"[4]i32", gllvm.ArrayType(lctx.Int32Type(), 4), true},
		{"[4]float32", gllvm.ArrayType(lctx.FloatType(), 4), true},
		{"struct{i16,i16}", gllvm.StructType([]gllvm.Type{lctx.Int16Type(), lctx.Int16Type()}, false), true},
		{"[4]struct{i16,i16}", gllvm.ArrayType(gllvm.StructType([]gllvm.Type{lctx.Int16Type(), lctx.Int16Type()}, false), 4), true},
		{"ptr", ptrTy, false},
		{"string", gllvm.StructType([]gllvm.Type{ptrTy, lctx.Int64Type()}, false), false},
		{"[4]string", gllvm.ArrayType(gllvm.StructType([]gllvm.Type{ptrTy, lctx.Int64Type()}, false), 4), false},
		{"struct{i8,ptr}", gllvm.StructType([]gllvm.Type{lctx.Int8Type(), ptrTy}, false), false},
	} {
		if got := espDromDataValueOnly(tc.typ); got != tc.want {
			t.Errorf("%s: espDromDataValueOnly = %v, want %v", tc.name, got, tc.want)
		}
	}
}
