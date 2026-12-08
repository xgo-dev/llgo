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
 %tail = musttail call <8 x i64> @product(<8 x i64> %p, <8 x i64> %y)
 ret <8 x i64> %tail
no:
 ret <8 x i64> %y
}
`

func TestVPCLMUL512GuardMask(t *testing.T) {
	for _, query := range []string{vpclmul512Query, X86Query("AVX512")} {
		t.Run(query, func(t *testing.T) {
			m := parseModule(t, guardedVPCLMUL512IR)
			if err := Run(m, "v1"); err != nil {
				t.Fatal(err)
			}
			target := cachedGuardTarget(t, m, "root", predicateBits[query])
			hasProduct := strings.Contains(target.String(), "@llvm.x86.pclmulqdq.512(")
			if hasProduct != (query == vpclmul512Query) {
				t.Fatalf("with only %s, resolver selected:\n%s", query, target)
			}
		})
	}
}

func TestVPCLMUL512PreservesTailCall(t *testing.T) {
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
	if !strings.Contains(body, "@llvm.x86.pclmulqdq.512") || !strings.Contains(body, "musttail call <8 x i64> @product(") {
		t.Fatalf("expected the ordinary multiply to lower and the tail call to keep its ABI:\n%s", body)
	}
}

func TestVPCLMULMixedOutlineReusesSelectors(t *testing.T) {
	for _, tc := range []struct{ vector, intrinsic string }{
		{"<2 x i64>", "llvm.x86.pclmulqdq.256"},
		{"<4 x i64>", "llvm.x86.pclmulqdq.256"},
		{"<8 x i64>", "llvm.x86.pclmulqdq.512"},
	} {
		t.Run(tc.vector, func(t *testing.T) {
			testVPCLMULMixedOutline(t, tc.vector, tc.intrinsic)
		})
	}
}

func testVPCLMULMixedOutline(t *testing.T, vector, intrinsic string) {
	const ir = `target triple = "x86_64-pc-windows-msvc"
declare i1 @q()
declare VECTOR @even(VECTOR, VECTOR) "llgo.x86.vpclmul512"="00"
declare VECTOR @odd(VECTOR, VECTOR) "llgo.x86.vpclmul512"="11"
define VECTOR @caller(VECTOR %x, VECTOR %y) {
 %before = call VECTOR @even(VECTOR %x, VECTOR %y)
 %ok = call i1 @q()
 br i1 %ok, label %yes, label %no
yes:
 %a = call VECTOR @even(VECTOR noundef %x, VECTOR %y)
 %b = call VECTOR @even(VECTOR %a, VECTOR zeroinitializer)
 %c = call VECTOR @odd(VECTOR %a, VECTOR %b)
 %d = call VECTOR @even(VECTOR %c, VECTOR %b) [ "deopt"(i32 1) ]
 %e = musttail call VECTOR @even(VECTOR %d, VECTOR %b)
 ret VECTOR %e
no:
 ret VECTOR %before
}`
	m := parseModule(t, strings.ReplaceAll(ir, "VECTOR", vector))
	a := newWideABI(m)
	defer a.data.Dispose()
	a.recordGuardedMethod(m.NamedFunction("even"))
	a.recordGuardedMethod(m.NamedFunction("odd"))
	fn := m.NamedFunction("caller")
	a.outlineBody(fn, "v1", map[llvm.Value]uint64{m.NamedFunction("q"): predicateBits[vpclmul512Query]}, 0, true)
	if err := llvm.VerifyModule(m, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	body := fn.String()
	for _, tc := range []struct {
		method string
		imm    string
		calls  int
	}{{"even", "0", 2}, {"odd", "17", 1}} {
		leaf := m.NamedFunction(symbolPrefix + "op_" + tc.method)
		if leaf.IsNil() || !strings.Contains(leaf.String(), "@"+intrinsic+"(") ||
			!strings.Contains(leaf.String(), ", i8 "+tc.imm+")") || !strings.Contains(stringAttribute(leaf, "target-features"), "+vpclmulqdq") ||
			strings.Count(body, "call x86_vectorcallcc "+vector+" @"+leaf.Name()+"(") != tc.calls {
			t.Fatal(m.String())
		}
	}
	if !strings.Contains(body, vector+" noundef %x") ||
		!strings.Contains(body, "%before = call "+vector+" @even") ||
		!strings.Contains(body, "%d = call "+vector+" @even") ||
		!strings.Contains(body, "musttail call "+vector+" @even") {
		t.Fatal(body)
	}
}
