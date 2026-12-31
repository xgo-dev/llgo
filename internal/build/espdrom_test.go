package build

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/crosscompile"
	gllvm "github.com/xgo-dev/llvm"
)

func TestESP32S3DromDataSections(t *testing.T) {
	ctx := &context{crossCompile: crosscompile.Export{
		LLVMTarget: "xtensa",
		BuildTags:  []string{"esp32s3", "esp", "llgo.baremetal.fiber"},
	}}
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

	applyESP32S3DromDataSections(ctx, mod)
	if got := allowed.Section(); got != esp32s3DromDataSection {
		t.Errorf("allowed global section = %q, want %q", got, esp32s3DromDataSection)
	}
	if got := other.Section(); got != "" {
		t.Errorf("unlisted global section = %q, want empty", got)
	}
	if got := declared.Section(); got != "" {
		t.Errorf("declaration section = %q, want empty", got)
	}
}

func TestESP32S3DromDataSectionsOnlyOnS3(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target string
		tags   []string
	}{
		{"riscv", "riscv32-esp-elf", []string{"esp32c3", "esp"}},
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
			applyESP32S3DromDataSections(ctx, mod)
			if got := g.Section(); got != "" {
				t.Errorf("section = %q on a non-S3-flash target, want empty", got)
			}
		})
	}
}
