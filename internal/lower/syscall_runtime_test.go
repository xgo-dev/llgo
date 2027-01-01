package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestLowerLinuxSyscallAndRuntimeNoSplitNoRecursion(t *testing.T) {
	// 1. Verify llgointernal.syscall lowers directly to lir.OpInlineAsm across all 4 Linux archs.
	cases := []struct {
		goarch   string
		wordSize int64
		nArgs    int
		wantTmpl string
		wantReg  string
	}{
		{"amd64", 8, 7, "syscall", "={rax},{rax},{rdi},{rsi},{rdx},{r10},{r8},{r9}"},
		{"arm64", 8, 7, "svc #0", "={x0},{x8},{x0},{x1},{x2},{x3},{x4},{x5}"},
		{"386", 4, 6, "int $$0x80", "={eax},{eax},{ebx},{ecx},{edx},{esi},{edi}"},
		{"arm", 4, 7, "svc #0", "={r0},{r7},{r0},{r1},{r2},{r3},{r4},{r5}"},
	}

	for _, tc := range cases {
		t.Run("linux_"+tc.goarch, func(t *testing.T) {
			pkg := goir.NewPackage("runtime", tc.wordSize, tc.wordSize)
			uptrT := pkg.AddBasicType(goir.TypeUintptr)
			params := make([]goir.TypeID, tc.nArgs)
			for i := range params {
				params[i] = uptrT
			}
			sig := pkg.AddFuncType(params, []goir.TypeID{uptrT}, directive.CallConvGo, false)
			sym := pkg.AddSymbol("llgointernal.syscall")
			fb := pkg.NewFuncBuilder("runtime.rawSys", sig)
			fb.SetPolicy(goir.PolicyNoSplit)
			b0 := fb.NewBlock()
			mem := fb.InitMem()
			args := make([]ssa.ValueID, tc.nArgs)
			for i := range args {
				args[i] = fb.Param(i)
			}
			res, _ := b0.AddMemOp(goir.OpIntrinsic, mem, 0, sym, 0, []goir.TypeID{uptrT}, args...)
			b0.Set(goir.Ret(res[0].ID()))
			pkg.AddFunc(fb)
			if err := pkg.Verify(); err != nil {
				t.Fatalf("goir verify: %v", err)
			}
			pkg.Freeze()

			cgu, err := lower.Run(pkg, nil, lower.Options{
				Target: &target.Spec{GOOS: "linux", GOARCH: tc.goarch},
				GCCaps: gc.ProfilePrecise.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run(%s): %v", tc.goarch, err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify(%s): %v", tc.goarch, err)
			}
			fn := cgu.Func("runtime.rawSys")
			if fn == nil {
				t.Fatal("missing runtime.rawSys in LIR")
			}
			found := false
			for bi := range fn.NumBlocks() {
				blk := fn.BlockAt(bi)
				for vi := range blk.NumValues() {
					v := blk.Value(vi)
					if v.Op == lir.OpInlineAsm {
						found = true
						if !strings.HasPrefix(v.AuxSym, tc.wantTmpl+"\x00") || !strings.Contains(v.AuxSym, tc.wantReg) {
							t.Fatalf("%s inline asm = %q, want tmpl %q + regs %q", tc.goarch, v.AuxSym, tc.wantTmpl, tc.wantReg)
						}
					}
				}
			}
			if !found {
				t.Fatalf("%s: expected OpInlineAsm for llgointernal.syscall", tc.goarch)
			}
		})
	}

	// 2. Verify linux/386 rejects 6-data-arg inline syscall (must use SYS_old_mmap instead of clobbering %ebp).
	t.Run("linux_386_reject_6_data_args", func(t *testing.T) {
		pkg := goir.NewPackage("runtime", 4, 4)
		uptrT := pkg.AddBasicType(goir.TypeUintptr)
		params := []goir.TypeID{uptrT, uptrT, uptrT, uptrT, uptrT, uptrT, uptrT}
		sig := pkg.AddFuncType(params, []goir.TypeID{uptrT}, directive.CallConvGo, false)
		sym := pkg.AddSymbol("llgointernal.syscall")
		fb := pkg.NewFuncBuilder("runtime.rawSys6", sig)
		b0 := fb.NewBlock()
		args := make([]ssa.ValueID, 7)
		for i := range args {
			args[i] = fb.Param(i)
		}
		res, _ := b0.AddMemOp(goir.OpIntrinsic, fb.InitMem(), 0, sym, 0, []goir.TypeID{uptrT}, args...)
		b0.Set(goir.Ret(res[0].ID()))
		pkg.AddFunc(fb)
		pkg.Freeze()
		_, err := lower.Run(pkg, nil, lower.Options{
			Target: &target.Spec{GOOS: "linux", GOARCH: "386"},
			GCCaps: gc.ProfilePrecise.Caps(),
		})
		if err == nil || !strings.Contains(err.Error(), "linux/386") {
			t.Fatalf("expected linux/386 6-arg syscall error, got %v", err)
		}
	})

	// 2b. Verify llgointernal.syscall rejects non-Linux GOOS (e.g. darwin/arm64).
	t.Run("reject_non_linux_goos", func(t *testing.T) {
		pkg := goir.NewPackage("runtime", 8, 8)
		uptrT := pkg.AddBasicType(goir.TypeUintptr)
		sig := pkg.AddFuncType([]goir.TypeID{uptrT}, []goir.TypeID{uptrT}, directive.CallConvGo, false)
		sym := pkg.AddSymbol("llgointernal.syscall")
		fb := pkg.NewFuncBuilder("runtime.badSys", sig)
		b0 := fb.NewBlock()
		res, _ := b0.AddMemOp(goir.OpIntrinsic, fb.InitMem(), 0, sym, 0, []goir.TypeID{uptrT}, fb.Param(0))
		b0.Set(goir.Ret(res[0].ID()))
		pkg.AddFunc(fb)
		pkg.Freeze()
		_, err := lower.Run(pkg, nil, lower.Options{
			Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
			GCCaps: gc.ProfilePrecise.Caps(),
		})
		if err == nil || !strings.Contains(err.Error(), "GOOS") {
			t.Fatalf("expected non-Linux GOOS error, got %v", err)
		}
	})

	// 2c. Verify 0-result llgointernal.syscall still captures return register output so LLVM knows it is clobbered.
	t.Run("linux_amd64_void_syscall_captures_ret_reg", func(t *testing.T) {
		pkg := goir.NewPackage("runtime", 8, 8)
		uptrT := pkg.AddBasicType(goir.TypeUintptr)
		sig := pkg.AddFuncType([]goir.TypeID{uptrT, uptrT}, nil, directive.CallConvGo, false)
		sym := pkg.AddSymbol("llgointernal.syscall")
		fb := pkg.NewFuncBuilder("runtime.exitSys", sig)
		b0 := fb.NewBlock()
		_, _ = b0.AddMemOp(goir.OpIntrinsic, fb.InitMem(), 0, sym, 0, nil, fb.Param(0), fb.Param(1))
		b0.Set(goir.Ret())
		pkg.AddFunc(fb)
		pkg.Freeze()
		cgu, err := lower.Run(pkg, nil, lower.Options{
			Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"},
			GCCaps: gc.ProfilePrecise.Caps(),
		})
		if err != nil {
			t.Fatalf("lower.Run(void syscall): %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify(void syscall): %v", err)
		}
		fn := cgu.Func("runtime.exitSys")
		found := false
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op == lir.OpInlineAsm {
					found = true
					if !strings.Contains(v.AuxSym, "={rax},{rax},{rdi}") {
						t.Fatalf("void syscall inline asm = %q, want ={rax},{rax},{rdi}", v.AuxSym)
					}
				}
			}
		}
		if !found {
			t.Fatal("expected OpInlineAsm for void llgointernal.syscall")
		}
	})

	// 3. Verify //go:nosplit in package runtime suppresses recursive stack/check
	// hooks (tlsPtr, checkNil, gcPush*) while STILL emitting gcWriteBarrier so
	// concurrent GC marking observes runtime heap mutations (sudog, select,
	// timers), whereas //go:nowritebarrier* suppresses gcWriteBarrier too.
	t.Run("runtime_nosplit_and_nowritebarrier_hook_separation", func(t *testing.T) {
		pkg := goir.NewPackage("runtime", 8, 8)
		i64T := pkg.AddBasicType(goir.TypeInt64)
		ptrI64 := pkg.AddPointerType(i64T)
		ptrToPtr := pkg.AddPointerType(ptrI64)
		sig := pkg.AddFuncType([]goir.TypeID{ptrToPtr, ptrI64}, nil, directive.CallConvGo, false)

		buildStore := func(name string, pol goir.FuncPolicy) {
			fb := pkg.NewFuncBuilder(name, sig)
			if pol != 0 {
				fb.SetPolicy(pol)
			}
			b0 := fb.NewBlock()
			mem := fb.InitMem()
			dst := fb.Param(0)
			val := fb.Param(1)
			_, mNil := b0.AddMemOp(goir.OpNilCheck, mem, 0, 0, 0, nil, dst)
			_, _ = b0.AddMemOp(goir.OpStore, mNil.ID(), 0, 0, 0, nil, dst, val)
			b0.Set(goir.Ret())
			pkg.AddFunc(fb)
		}
		buildStore("runtime.nosplitStore", goir.PolicyNoSplit)
		buildStore("runtime.noWBStore", goir.PolicyNoSplit|goir.PolicyNoWriteBarrier)
		buildStore("runtime.normalStore", 0)

		if err := pkg.Verify(); err != nil {
			t.Fatalf("goir verify: %v", err)
		}
		pkg.Freeze()

		cgu, err := lower.Run(pkg, nil, lower.Options{
			Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
			GCCaps: gc.ProfilePrecise.Caps(),
		})
		if err != nil {
			t.Fatalf("lower.Run: %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}

		noSplitFn := cgu.Func("runtime.nosplitStore")
		if noSplitFn == nil {
			t.Fatal("missing runtime.nosplitStore in LIR")
		}
		for _, sym := range []string{"runtime.tlsPtr", "runtime.checkNil"} {
			if n := countCallSym(noSplitFn, sym); n != 0 {
				t.Fatalf("runtime //go:nosplit function emitted %d recursive %q calls, want 0", n, sym)
			}
		}
		if n := countCallPrefix(noSplitFn, "runtime.gcPush"); n != 0 {
			t.Fatalf("runtime //go:nosplit function emitted %d runtime.gcPush* calls, want 0", n)
		}
		if n := countCallSym(noSplitFn, "runtime.gcWriteBarrier"); n != 1 {
			t.Fatalf("runtime //go:nosplit function without //go:nowritebarrier emitted %d runtime.gcWriteBarrier calls, want 1", n)
		}

		noWBFn := cgu.Func("runtime.noWBStore")
		if noWBFn == nil {
			t.Fatal("missing runtime.noWBStore in LIR")
		}
		for _, sym := range []string{"runtime.gcWriteBarrier", "runtime.tlsPtr", "runtime.checkNil"} {
			if n := countCallSym(noWBFn, sym); n != 0 {
				t.Fatalf("runtime //go:nowritebarrier function emitted %d recursive %q calls, want 0", n, sym)
			}
		}
		if n := countCallPrefix(noWBFn, "runtime.gcPush"); n != 0 {
			t.Fatalf("runtime //go:nowritebarrier function emitted %d runtime.gcPush* calls, want 0", n)
		}

		normalFn := cgu.Func("runtime.normalStore")
		if normalFn == nil {
			t.Fatal("missing runtime.normalStore in LIR")
		}
		if n := countCallSym(normalFn, "runtime.gcWriteBarrier"); n != 1 {
			t.Fatalf("non-nosplit runtime function emitted %d runtime.gcWriteBarrier calls, want 1", n)
		}
		if n := countCallSym(normalFn, "runtime.panicNil"); n != 1 {
			t.Fatalf("non-nosplit runtime function emitted %d runtime.panicNil calls, want 1", n)
		}
	})
}
