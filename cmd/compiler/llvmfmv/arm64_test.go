package llvmfmv

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xgo-dev/llvm"
)

func TestARM64PMULLDispatchBoundaries(t *testing.T) {
	const declarations = `
target triple = "aarch64-unknown-linux-gnu"
declare i1 @query() "llgo.cpu.query"="arm64.pmull"
declare <16 x i8> @llvm.aarch64.neon.pmull64(i64, i64)
define <2 x i64> @high(<2 x i64> %x, <2 x i64> %y) "llgo.arm64.pmull"="11" "target-features"="+aes,+neon" {
 %a = extractelement <2 x i64> %x, i32 1
 %b = extractelement <2 x i64> %y, i32 1
 %p = call <16 x i8> @llvm.aarch64.neon.pmull64(i64 %a, i64 %b)
 %r = bitcast <16 x i8> %p to <2 x i64>
 ret <2 x i64> %r
}
declare void @use(<2 x i64>)
declare i32 @personality(...)
`
	const operands = "<2 x i64> @high(<2 x i64> %x, <2 x i64> %x)"
	for _, tc := range []struct {
		name, extraParam, result, resultValue, attrs string
		invoke, wantVersion                          bool
	}{
		{name: "scalar", result: "i32", resultValue: "0", wantVersion: true},
		{name: "AES only", result: "i32", resultValue: "0", attrs: `"target-features"="+aes,+neon"`, wantVersion: true},
		{name: "byval", extraParam: ", ptr byval(i64) %slot", result: "i32", resultValue: "0"},
		{name: "aggregate result", result: "{ [12 x i64] }", resultValue: "zeroinitializer"},
		{name: "unwind edge", result: "i32", resultValue: "0", invoke: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := "call " + operands + "\n br label %consume"
			if tc.invoke {
				call = "invoke " + operands + " to label %consume unwind label %eh"
			}
			source := fmt.Sprintf(`
define %s @root(<2 x i64> %%x%s) %s personality ptr @personality {
 %%ok = call i1 @query()
 br i1 %%ok, label %%hot, label %%done
hot:
 %%r = %s
consume:
 call void @use(<2 x i64> %%r)
 br label %%done
eh:
 %%lp = landingpad { ptr, i32 } cleanup
 resume { ptr, i32 } %%lp
done:
 ret %s %s
}
`, tc.result, tc.extraParam, tc.attrs, call, tc.result, tc.resultValue)
			mod := parseModule(t, declarations+source)
			if err := Run(mod, "v8.0"); err != nil {
				t.Fatal(err)
			}
			if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
				t.Fatal(err)
			}
			resolver := mod.NamedFunction("root" + resolverSuffix)
			if got := !resolver.IsNil(); got != tc.wantVersion {
				t.Fatalf("got dispatcher = %v, want %v:\n%s", got, tc.wantVersion, mod.String())
			}
			if tc.wantVersion && !strings.Contains(resolver.String(), fmt.Sprint(featurePMULL)) {
				t.Fatal("resolver did not check the effective PMULL bit")
			}
			before := mod.String()
			if err := Run(mod, "v8.0"); err != nil || before != mod.String() {
				t.Fatal("second run changed the module", err)
			}
			if tc.attrs != "" {
				// LLVM considers the raw hardware symbol compatible with an
				// AES-only caller. Inlining it there loses the PMULL boundary.
				optimizePolicyModule(t, mod, "default<O2>")
				base := mod.NamedFunction("root" + symbolPrefix + "guard_base").String()
				if !strings.Contains(base, "@high(") || strings.Contains(base, "@llvm.aarch64.neon.pmull64") {
					t.Fatalf("AES-only baseline lost its PMULL call boundary:\n%s", base)
				}
			}
		})
	}
}
