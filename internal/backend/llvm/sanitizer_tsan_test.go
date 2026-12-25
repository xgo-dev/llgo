package llvm

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

func TestLLVMTSanSkipsInternalSyncMutexSlowPaths(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	cgu := lir.NewCGU("sync.mod", 8)
	for _, sym := range []string{
		"(*internal/sync.Mutex).TryLock",
		"(*internal/sync.Mutex).lockSlow",
		"(*internal/sync.Mutex).unlockSlow",
		"main.userWork",
	} {
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym: sym,
			Sig: lir.FuncSig{CallConv: lir.CCGo},
		})
		fn.NewBlock().Set(lir.BlockRet, nil, nil)
	}
	ir, err := EmitIR(cgu, backend.Options{Target: spec, EmitIR: true, Race: true})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	if !strings.Contains(ir, "attributes #0 = { uwtable(sync) }") {
		t.Fatalf("expected attributes #0 without sanitize_thread:\n%s", ir)
	}
	if !strings.Contains(ir, "attributes #1 = { uwtable(sync) sanitize_thread }") {
		t.Fatalf("expected attributes #1 with sanitize_thread:\n%s", ir)
	}
	for _, sym := range []string{
		`define void @"(*internal/sync.Mutex).TryLock"() #0 {`,
		`define void @"(*internal/sync.Mutex).lockSlow"() #0 {`,
		`define void @"(*internal/sync.Mutex).unlockSlow"() #0 {`,
	} {
		if !strings.Contains(ir, sym) {
			t.Fatalf("expected uninstrumented header %q in IR:\n%s", sym, ir)
		}
	}
	if !strings.Contains(ir, `define void @"main.userWork"() #1 {`) {
		t.Fatalf("expected main.userWork to carry #1 (sanitize_thread):\n%s", ir)
	}
}
