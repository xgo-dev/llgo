package targetlower

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestLowerLinuxSyscallValidationErrors(t *testing.T) {
	makeCall := func(nArgs, nRes int) (*goir.Package, goir.Value, *lir.CGU, *lir.Func, ssa.BlockID, lir.TypeID) {
		pkg := goir.NewPackage("runtime", 8, 8)
		uptr := pkg.AddBasicType(goir.TypeUintptr)
		params := make([]goir.TypeID, nArgs)
		for i := range params {
			params[i] = uptr
		}
		res := make([]goir.TypeID, nRes)
		for i := range res {
			res[i] = uptr
		}
		sig := pkg.AddFuncType(params, res, directive.CallConvGo, false)
		sym := pkg.AddSymbol("llgointernal.syscall")
		fb := pkg.NewFuncBuilder("runtime.sys", sig)
		b0 := fb.NewBlock()
		args := make([]ssa.ValueID, nArgs)
		for i := range args {
			args[i] = fb.Param(i)
		}
		resVals, _ := b0.AddMemOp(goir.OpIntrinsic, fb.InitMem(), 0, sym, 0, res, args...)
		retIDs := make([]ssa.ValueID, len(resVals))
		for i, rv := range resVals {
			retIDs[i] = rv.ID()
		}
		b0.Set(goir.Ret(retIDs...))
		fn := pkg.AddFunc(fb)
		pkg.Freeze()

		var intr goir.Value
		for vi := range fn.BlockAt(0).NumValues() {
			if v := fn.BlockAt(0).Value(vi); v.Op() == goir.OpIntrinsic {
				intr = v
				break
			}
		}
		cgu := lir.NewCGU("runtime", 8)
		wordT := cgu.AddType(lir.PhysI64, 8, 8)
		lf := cgu.AddFunc(lir.FuncSpec{Sym: "runtime.sys"})
		lb := lf.AddBlock()
		return pkg, intr, cgu, lf, lb, wordT
	}

	cases := []struct {
		name   string
		goos   string
		goarch string
		nArgs  int
		nRes   int
		want   string
	}{
		{"non_linux", "darwin", "arm64", 1, 1, "unsupported GOOS"},
		{"zero_args", "linux", "amd64", 0, 1, "expected 1..7 arguments"},
		{"too_many_args", "linux", "amd64", 8, 1, "expected 1..7 arguments"},
		{"linux_386_six_data_args", "linux", "386", 7, 1, "at most 5 data args"},
		{"bad_goarch", "linux", "mips64", 1, 1, "unsupported GOARCH"},
		{"too_many_results", "linux", "amd64", 1, 2, "expected 0 or 1 result"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pkg, intr, _, lf, lb, wordT := makeCall(tc.nArgs, tc.nRes)
			e := &Emitter{
				Target: &target.Spec{GOOS: tc.goos, GOARCH: tc.goarch},
				LIRFn:  lf,
				CurBlk: lb,
				WordT:  wordT,
				DataResultType: func(v goir.Value) []goir.Type {
					out := make([]goir.Type, tc.nRes)
					for i := range out {
						out[i] = pkg.Type(pkg.Func("runtime.sys").Sig().Result(i).ID())
					}
					return out
				},
			}
			err := e.LowerLinuxSyscall(intr)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("LowerLinuxSyscall(%s) = %v, want substring %q", tc.name, err, tc.want)
			}
		})
	}
}
