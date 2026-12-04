package llvmfmv

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llvm"
)

func TestVPCLMUL512PreservesTailCall(t *testing.T) {
	const ir = `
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
	m := parseModule(t, ir)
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
