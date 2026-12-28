package llvm

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

func TestResolveTripleAddrSize2DefaultsToAVR(t *testing.T) {
	triple, err := resolveTriple(nil, 2)
	if err != nil {
		t.Fatalf("resolveTriple(nil, 2): %v", err)
	}
	if !strings.HasPrefix(strings.ToLower(triple), "avr") {
		t.Fatalf("resolveTriple(nil, 2) = %q, want avr*", triple)
	}
	rt, err := resolveTarget(nil, 2)
	if err != nil {
		t.Fatalf("resolveTarget(nil, 2): %v", err)
	}
	if rt.progAddrSpace != 1 || rt.addrIntType != "i16" {
		t.Fatalf("resolveTarget(nil, 2) = %+v, want progAddrSpace=1 addrIntType=i16", rt)
	}
}

func TestAVRExternalFuncValUsesProgAddrSpaceReloc(t *testing.T) {
	spec, err := target.Resolve("", "", "atmega328p")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	cgu := lir.NewCGU("avr_extfval", 2)
	ptrT := cgu.AddType(lir.PhysPtr, 2, 1)
	i16T := cgu.AddType(lir.PhysI16, 2, 1)
	goPtrMemT := cgu.AddStructType(4, 4, false, ptrT, i16T)
	// Imported Go function referenced ONLY via a $fval global (never directly called).
	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym:         "dep.Helper$fval",
		TypeID:      goPtrMemT,
		Linkage:     lir.LinkOnceODR,
		Vis:         lir.VisHidden,
		Const:       true,
		UnnamedAddr: true,
		Align:       4,
		Data:        make([]byte, 4),
		Relocs:      []lir.Reloc{{Offset: 0, Sym: "dep.Helper", Kind: lir.RelocAbsFuncPtr}},
	})
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	ir, err := EmitIR(cgu, backend.Options{Target: spec})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	if !strings.Contains(ir, `addrspacecast (ptr addrspace(1) @"dep.Helper" to ptr)`) {
		t.Fatalf("expected addrspace(1) program-memory reloc for imported funcval:\n%s", ir)
	}
	if !strings.Contains(ir, `declare void @"dep.Helper"(...)`) {
		t.Fatalf("expected external function declaration for dep.Helper:\n%s", ir)
	}
	if strings.Contains(ir, `@"dep.Helper" = external global`) {
		t.Fatalf("must not emit data-space external global for imported function:\n%s", ir)
	}
}
