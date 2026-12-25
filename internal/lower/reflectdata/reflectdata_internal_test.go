package reflectdata

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
)

func TestGoirToABIKindCoversAllDataKindsAndCallConv(t *testing.T) {
	for k := goir.TypeBool; k <= goir.TypeVector; k++ {
		if int(k) >= len(goirToABIKind) || goirToABIKind[k] == 0 {
			t.Fatalf("goirToABIKind[%s] = 0, want non-zero abi.Kind", k)
		}
	}
	if goirToABIKind[goir.TypeVector] != abiKindVector {
		t.Fatalf("goirToABIKind[TypeVector] = %d, want %d", goirToABIKind[goir.TypeVector], abiKindVector)
	}
	if got := lowerCallConv(directive.CallConvGo); got != lir.CCGo {
		t.Fatalf("lowerCallConv(Go) = %v, want CCGo", got)
	}
	if got := lowerCallConv(directive.CallConvCdecl); got != lir.CCC {
		t.Fatalf("lowerCallConv(Cdecl) = %v, want CCC", got)
	}
	if got := lowerCallConv(directive.CallConvStdcall); got != lir.CCStdcall {
		t.Fatalf("lowerCallConv(Stdcall) = %v, want CCStdcall", got)
	}
}
