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
			if got := other.Section(); got != "" {
				t.Errorf("unlisted global section = %q, want empty", got)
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
		{"unicode._P$data", true},
		{"unicode._P$data$value$1", true},
		{"unicode.Categories", false},
		{"unicode.properties", true}, // allow-listed [256]uint8 table
		{"unicode.Version", false},
		{"unicode.init", false},
		{"runtime.zeroVal", false},
		{"internal/strconv.pow10Tab", true},
	} {
		if got := espDromDataSafeName(tc.name); got != tc.want {
			t.Errorf("espDromDataSafeName(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}
