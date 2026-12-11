package llvmfmv

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llvm"
)

const guardedVPCLMUL512IR = `
target triple = "x86_64-unknown-linux-gnu"
declare i1 @feature() "llgo.cpu.query"="x86.avx512vpclmulqdq"
declare <8 x i64> @product(<8 x i64>, <8 x i64>) "llgo.x86.vpclmul512"="10"
define <8 x i64> @root(<8 x i64> %x, <8 x i64> %y) {
 %ok = call i1 @feature()
 br i1 %ok, label %yes, label %no
yes:
 %p = call <8 x i64> @product(<8 x i64> %x, <8 x i64> %y)
 %bundled = call <8 x i64> @product(<8 x i64> %p, <8 x i64> %y) [ "deopt"(i32 1) ]
 %tail = musttail call <8 x i64> @product(<8 x i64> %bundled, <8 x i64> %y)
 ret <8 x i64> %tail
no:
 ret <8 x i64> %y
}
`

func TestVPCLMUL512GuardMask(t *testing.T) {
	vpclmul := predicateBits[vpclmul512Query]
	for _, tc := range []struct {
		name string
		bits uint64
		fast bool
	}{
		{"neither", 0, false},
		{"VPCLMUL only", vpclmul, false},
		{"PCLMUL only", featurePCLMULQDQ, false},
		{"AVX512 width", predicateBits[X86Query("AVX512")], false},
		{"both", vpclmul | featurePCLMULQDQ, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := parseModule(t, guardedVPCLMUL512IR)
			if err := Run(m, "v1"); err != nil {
				t.Fatal(err)
			}
			target := cachedGuardTarget(t, m, "root", tc.bits)
			body := target.String()
			if strings.Contains(body, "@llvm.x86.pclmulqdq.512(") != tc.fast ||
				strings.Contains(stringAttribute(target, "target-features"), "+vpclmulqdq") != tc.fast {
				t.Fatalf("with features %#x, resolver selected:\n%s", tc.bits, body)
			}
			if !tc.fast && !strings.Contains(body, "call i1 @feature()") {
				t.Fatalf("fallback lost the public Go feature check:\n%s", body)
			}
		})
	}
}

func TestVPCLMUL512PreservesSpecialCalls(t *testing.T) {
	m := parseModule(t, guardedVPCLMUL512IR)
	if err := Run(m, "v4"); err != nil {
		t.Fatal(err)
	}
	if err := llvm.VerifyModule(m, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	specialized := m.NamedFunction("root" + guardSuffix(predicateBits[vpclmul512Query]))
	if specialized.IsNil() {
		t.Fatal("expected an AVX512VPCLMULQDQ version")
	}
	body := specialized.String()
	if !strings.Contains(body, "@llvm.x86.pclmulqdq.512") ||
		!strings.Contains(body, `[ "deopt"(i32 1) ]`) || !strings.Contains(body, "musttail call <8 x i64> @product(") {
		t.Fatalf("expected the ordinary multiply to lower and both special calls to retain their operands:\n%s", body)
	}
}

// A mixed function retains its original Go guards in the portable versions.
// The polynomial fast path must be safe even when the AVX2 query is disabled.
func TestVPCLMULMixedDispatch(t *testing.T) {
	const ir = `target triple = "x86_64-pc-windows-msvc"
declare i1 @vp() "llgo.cpu.query"="x86.avx512vpclmulqdq"
declare i1 @avx2() "llgo.cpu.query"="x86.avx2"
declare <2 x i64> @product(<2 x i64>, <2 x i64>) "llgo.x86.vpclmul512"="10"
declare i128 @llvm.clmul.i128(i128, i128)
define void @caller(ptr %p, ptr %raw, <2 x i64> %x, <2 x i64> %y) {
 %a = call i1 @avx2()
 br i1 %a, label %sum, label %check
sum:
 %v = load <8 x i32>, ptr %p
 %w = add <8 x i32> %v, %v
 store <8 x i32> %w, ptr %p
 br label %check
check:
 %ok = call i1 @vp()
 br i1 %ok, label %yes, label %end
yes:
 %prod = call <2 x i64> @product(<2 x i64> %x, <2 x i64> %y)
 store <2 x i64> %prod, ptr %p
 %a128 = bitcast <2 x i64> %x to i128
 %b128 = bitcast <2 x i64> %y to i128
 %rawprod = call i128 @llvm.clmul.i128(i128 %a128, i128 %b128)
 store i128 %rawprod, ptr %raw
 br label %end
end:
 ret void
}`
	vp := predicateBits[vpclmul512Query]
	for _, tc := range []struct {
		name     string
		bits     uint64
		wantFast bool
	}{
		{"AVX2 and public predicate", featureAVX2 | vp, false},
		{"AVX2 and PCLMUL", featureAVX2 | featurePCLMULQDQ, false},
		{"both multiply features", vp | featurePCLMULQDQ, true},
		{"all three features", featureAVX2 | vp | featurePCLMULQDQ, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := parseModule(t, ir)
			if err := Run(m, "v1"); err != nil {
				t.Fatal(err)
			}
			if err := llvm.VerifyModule(m, llvm.ReturnStatusAction); err != nil {
				t.Fatal(err)
			}
			body := cachedGuardTarget(t, m, "caller", tc.bits).String()
			wantAVX2Check := tc.bits&featureAVX2 == 0
			if strings.Contains(body, "call i1 @avx2()") != wantAVX2Check {
				t.Fatalf("AVX2 check does not match mask %#x:\n%s", tc.bits, body)
			}
			if tc.wantFast {
				if !strings.Contains(body, "@llvm.x86.pclmulqdq(") {
					t.Fatalf("missing 128-bit product:\n%s", body)
				}
			} else if !strings.Contains(body, "call i1 @vp()") || !strings.Contains(body, "@product(") ||
				!strings.Contains(body, "@llvm.clmul.i128(") {
				t.Fatalf("fallback lost the public guard or portable call:\n%s", body)
			}
		})
	}
}
