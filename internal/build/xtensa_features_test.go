package build

import (
	"io"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/xgo-dev/llgo/internal/crosscompile"
	"github.com/xgo-dev/llgo/internal/optlevel"
	llssa "github.com/xgo-dev/llgo/ssa"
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

func TestApplyXtensaTargetFeaturesMergesExistingFeatures(t *testing.T) {
	ctx := &context{crossCompile: crosscompile.Export{LLVMTarget: "xtensa"}}
	lctx := gllvm.NewContext()
	defer lctx.Dispose()
	mod := lctx.NewModule("xtensa-features-merge")
	defer mod.Dispose()
	fnType := gllvm.FunctionType(lctx.VoidType(), nil, false)
	fn := gllvm.AddFunction(mod, "main.work", fnType)
	lctx.AddBasicBlock(fn, "entry")
	fn.AddFunctionAttr(lctx.CreateStringAttribute("target-features", "+zfh"))

	applyXtensaTargetFeatures(ctx, mod)
	if got, ok := targetFeaturesAttr(fn); !ok || got != "+zfh,-bool" {
		t.Fatalf("target-features = %q (present=%v), want %q", got, ok, "+zfh,-bool")
	}
	// Applying the pass twice must not accumulate duplicate features.
	applyXtensaTargetFeatures(ctx, mod)
	if got, ok := targetFeaturesAttr(fn); !ok || got != "+zfh,-bool" {
		t.Fatalf("after second apply target-features = %q (present=%v), want %q", got, ok, "+zfh,-bool")
	}
}

// captureProcessStderr captures what the process writes to file descriptor 2,
// which is where LLVM's C++ diagnostics (the target-features warnings) land.
func captureProcessStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old, err := syscall.Dup(2)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Dup2(int(w.Fd()), 2); err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			syscall.Dup2(old, 2)
			syscall.Close(old)
			w.Close()
		}()
		fn()
	}()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	return string(out)
}

// TestXtensaTargetFeaturesNotSeenByArmPasses pins the ordering the Xtensa
// -bool workaround needs: the in-process LLVM pass pipeline runs on the
// armv7 backend for the embedded Xtensa profiles (ssa/target.go keeps the
// GOARCH=arm triple there), and the ARM target machine does not know the
// Xtensa "bool" option. The attribute therefore has to be stamped after the
// pipeline: applying it first made every build print
// "'-bool' is not a recognized feature for this target (ignoring feature)".
func TestXtensaTargetFeaturesNotSeenByArmPasses(t *testing.T) {
	prog := llssa.NewProgram(&llssa.Target{
		GOOS: "linux", GOARCH: "arm", GOARM: "7",
		LLVMTarget: "xtensa", Target: "esp32s3-psram",
		OptLevel: optlevel.O2,
	})
	defer prog.Dispose()
	conf := NewDefaultConf(ModeGen)
	conf.Goos, conf.Goarch, conf.OptLevel = "linux", "arm", optlevel.O2
	ctx := &context{
		prog:         prog,
		buildConf:    conf,
		passOpt:      true,
		crossCompile: crosscompile.Export{LLVMTarget: "xtensa"},
	}
	newModule := func(name string) (gllvm.Module, gllvm.Value) {
		lctx := gllvm.NewContext()
		t.Cleanup(lctx.Dispose)
		mod := lctx.NewModule(name)
		t.Cleanup(mod.Dispose)
		fnType := gllvm.FunctionType(lctx.Int32Type(), nil, false)
		fn := gllvm.AddFunction(mod, "main.work", fnType)
		bb := lctx.AddBasicBlock(fn, "entry")
		b := lctx.NewBuilder()
		defer b.Dispose()
		b.SetInsertPointAtEnd(bb)
		b.CreateRet(gllvm.ConstInt(lctx.Int32Type(), 1, false))
		return mod, fn
	}

	// The shipped order: optimize first, stamp -bool afterwards -> no warning,
	// and the attribute is still there for the Xtensa clang invocation.
	mod, fn := newModule("xtensa-order-after")
	out := captureProcessStderr(t, func() {
		if _, err := optimizeLLVMModule(ctx, "xtensa/order", mod); err != nil {
			t.Fatalf("optimizeLLVMModule: %v", err)
		}
		applyXtensaTargetFeatures(ctx, mod)
	})
	if strings.Contains(out, "not a recognized feature") {
		t.Errorf("pass pipeline ran with -bool stamped: %q", out)
	}
	if got, ok := targetFeaturesAttr(fn); !ok || got != "-bool" {
		t.Errorf("target-features after pipeline = %q (present=%v), want %q", got, ok, "-bool")
	}

	// The pre-fix order: stamp first, then optimize -> the ARM target machine
	// warns. Keeps the assertion above from passing for the wrong reason.
	mod, _ = newModule("xtensa-order-before")
	out = captureProcessStderr(t, func() {
		applyXtensaTargetFeatures(ctx, mod)
		if _, err := optimizeLLVMModule(ctx, "xtensa/order", mod); err != nil {
			t.Fatalf("optimizeLLVMModule: %v", err)
		}
	})
	if !strings.Contains(out, "not a recognized feature") {
		t.Errorf("-bool stamped before the pass pipeline produced no warning: %q", out)
	}
}
