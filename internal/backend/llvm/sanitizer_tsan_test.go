package llvm

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestLLVMTSanInstrumentsInternalSyncMutexWithRelaxedSpinReads(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	cgu := lir.NewCGU("sync.mod", 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	for _, sym := range []string{
		"(*internal/sync.Mutex).TryLock",
		"(*internal/sync.Mutex).lockSlow",
		"(*internal/sync.Mutex).lockSlow$resume",
		"(*internal/sync.Mutex).unlockSlow",
		"main.userWork",
	} {
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym: sym,
			Sig: lir.FuncSig{
				CallConv: lir.CCGo,
				Params:   []lir.ParamSpec{{TypeID: ptrT}},
				Results:  []lir.TypeID{i32T},
			},
		})
		b0 := fn.AddBlock()
		p := fn.AddValue(b0, lir.OpParam, ptrT, 0, "")
		ld := fn.AddValue(b0, lir.OpLoad, i32T, 4, "", p)
		fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{ld}, nil)
	}
	ir, err := EmitIR(cgu, backend.Options{Target: spec, EmitIR: true, Race: true})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	if !strings.Contains(ir, "attributes #0 = { uwtable(sync) sanitize_thread }") {
		t.Fatalf("expected all functions to carry sanitize_thread:\n%s", ir)
	}
	for _, sym := range []string{
		"(*internal/sync.Mutex).TryLock",
		"(*internal/sync.Mutex).lockSlow",
		"(*internal/sync.Mutex).lockSlow$resume",
		"(*internal/sync.Mutex).unlockSlow",
	} {
		hdr := `define i32 @"` + sym + `"(ptr %p0) #0 {`
		idx := strings.Index(ir, hdr)
		if idx < 0 {
			t.Fatalf("missing sanitized header %q in IR:\n%s", hdr, ir)
		}
		body := ir[idx : idx+min(len(ir)-idx, 200)]
		if !strings.Contains(body, "load atomic i32, ptr %p0 monotonic, align 4") {
			t.Fatalf("expected relaxed monotonic atomic load in %s:\n%s", sym, body)
		}
	}
	userIdx := strings.Index(ir, `define i32 @"main.userWork"(ptr %p0) #0 {`)
	if userIdx < 0 {
		t.Fatalf("missing main.userWork header in IR:\n%s", ir)
	}
	userBody := ir[userIdx:]
	if strings.Contains(userBody, "load atomic") || !strings.Contains(userBody, "load i32, ptr %p0, align 4") {
		t.Fatalf("main.userWork must keep plain non-atomic load under -race:\n%s", userBody)
	}
}
