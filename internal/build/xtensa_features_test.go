package build

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/crosscompile"
	gllvm "github.com/xgo-dev/llvm"
)

func targetFeaturesAttr(fn gllvm.Value) (string, bool) {
	for _, attr := range fn.GetFunctionAttributes() {
		if attr.IsString() && attr.GetStringKind() == "target-features" {
			return attr.GetStringValue(), true
		}
	}
	return "", false
}

func TestApplyXtensaTargetFeatures(t *testing.T) {
	ctx := &context{crossCompile: crosscompile.Export{LLVMTarget: "xtensa"}}
	lctx := gllvm.NewContext()
	defer lctx.Dispose()
	mod := lctx.NewModule("xtensa-features")
	defer mod.Dispose()
	fnType := gllvm.FunctionType(lctx.VoidType(), nil, false)
	defined := gllvm.AddFunction(mod, "main.work", fnType)
	lctx.AddBasicBlock(defined, "entry")
	declared := gllvm.AddFunction(mod, "main.extern", fnType)

	applyXtensaTargetFeatures(ctx, mod)

	got, ok := targetFeaturesAttr(defined)
	if !ok || got != "-bool" {
		t.Errorf("defined function target-features = %q (present=%v), want %q", got, ok, "-bool")
	}
	if got, ok := targetFeaturesAttr(declared); ok {
		t.Errorf("declaration got target-features = %q, want none", got)
	}
}

func TestApplyXtensaTargetFeaturesOnlyOnXtensa(t *testing.T) {
	for _, target := range []string{"riscv32-esp-elf", "x86_64-unknown-linux-gnu", ""} {
		t.Run(target, func(t *testing.T) {
			ctx := &context{crossCompile: crosscompile.Export{LLVMTarget: target}}
			lctx := gllvm.NewContext()
			defer lctx.Dispose()
			mod := lctx.NewModule("xtensa-features-off")
			defer mod.Dispose()
			fnType := gllvm.FunctionType(lctx.VoidType(), nil, false)
			fn := gllvm.AddFunction(mod, "main.work", fnType)
			lctx.AddBasicBlock(fn, "entry")
			applyXtensaTargetFeatures(ctx, mod)
			if got, ok := targetFeaturesAttr(fn); ok {
				t.Errorf("target-features = %q on %q, want none", got, target)
			}
		})
	}
}
