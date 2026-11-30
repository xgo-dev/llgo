package cl_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/cmd/compiler/cl/cltest"
	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen/ssatest"
)

func TestAppendTemporaryExplicitRoots(t *testing.T) {
	for _, elem := range []string{"int", "*int"} {
		ir := cltest.CompileIREx(t, "package appendroots\nfunc appendOne(s []"+elem+", x "+elem+") []"+elem+" { return append(s, x) }", "appendroots.go", false, func(prog llvmgen.Program) {
			prog.EnableGCRoots(true)
			prog.Target().GOARCH = "wasm"
		})
		if got := strings.Contains(ir, "runtime.AllocZ"); got {
			t.Fatalf("%s: temporary heap allocation = %v:\n%s", elem, got, ir)
		}
		if elem == "*int" && !ssatest.HasStackFieldRootMap(ir) {
			t.Fatal("pointer append temporary lost field roots")
		}
	}
}
