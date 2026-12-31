package llvm

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestLLVMTSanInstrumentsAllFuncsWithoutSymbolNameSpoofing(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	cgu := lir.NewCGU("sync.mod", 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)

	// Genuine LIR OpAtomicLoad(AtomicMonotonic) emits monotonic atomic load under -race.
	atomicFn := cgu.AddFunc(lir.FuncSpec{
		Sym: "(*internal/sync.Mutex).TryLock",
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: ptrT}},
			Results:  []lir.TypeID{i32T},
		},
	})
	ab0 := atomicFn.AddBlock()
	ap := atomicFn.AddValue(ab0, lir.OpParam, ptrT, 0, "")
	ald := atomicFn.AddValue(ab0, lir.OpAtomicLoad, i32T, lir.AtomicMonotonic, "", ap)
	atomicFn.SetBlock(ab0, lir.BlockRet, []ssa.ValueID{ald}, nil)

	// Plain LIR OpLoad must NEVER be silently rewritten to atomic by symbol name alone
	// (anti-spoofing: provenance gating happens in goir, not the llvm backend).
	for _, sym := range []string{
		"(*internal/sync.Mutex).lockSlow",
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

	atomicHdr := `define i32 @"(*internal/sync.Mutex).TryLock"(ptr %p0) #0 {`
	aIdx := strings.Index(ir, atomicHdr)
	if aIdx < 0 {
		t.Fatalf("missing TryLock header:\n%s", ir)
	}
	aBody := ir[aIdx : aIdx+strings.Index(ir[aIdx:], "\n}\n")+3]
	if !strings.Contains(aBody, "load atomic i32, ptr %p0 monotonic, align 4") {
		t.Fatalf("expected OpAtomicLoad(Monotonic) to emit load atomic monotonic:\n%s", aBody)
	}

	for _, sym := range []string{"(*internal/sync.Mutex).lockSlow", "main.userWork"} {
		hdr := `define i32 @"` + sym + `"(ptr %p0) #0 {`
		idx := strings.Index(ir, hdr)
		if idx < 0 {
			t.Fatalf("missing header %q:\n%s", hdr, ir)
		}
		body := ir[idx : idx+strings.Index(ir[idx:], "\n}\n")+3]
		if strings.Contains(body, "load atomic") || !strings.Contains(body, "load i32, ptr %p0, align 4") {
			t.Fatalf("%s plain OpLoad must remain non-atomic under -race (no symbol-name rewrite):\n%s", sym, body)
		}
	}
}

func TestLLVMTSanAttrNoRaceOmitsSanitizeThread(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	cgu := lir.NewCGU("norace.mod", 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)

	addLoadFunc := func(sym string, attr lir.FuncAttr) {
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:  sym,
			Attr: attr,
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

	addLoadFunc("example.com/pkg.instrumented", 0)
	addLoadFunc("example.com/pkg.uninstrumented", lir.AttrNoRace)

	ir, err := EmitIR(cgu, backend.Options{Target: spec, EmitIR: true, Race: true})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}

	// Collect attribute groups by ID.
	attrGroups := make(map[string]string)
	for _, line := range strings.Split(ir, "\n") {
		if strings.HasPrefix(line, "attributes #") {
			parts := strings.SplitN(line, "=", 2)
			if len(parts) == 2 {
				id := strings.TrimSpace(strings.TrimPrefix(parts[0], "attributes "))
				attrGroups[id] = strings.TrimSpace(parts[1])
			}
		}
	}

	funcAttrGroup := func(sym string) string {
		marker := `@"` + sym + `"(ptr %p0)`
		for _, line := range strings.Split(ir, "\n") {
			if strings.HasPrefix(line, "define ") && strings.Contains(line, marker) {
				if idx := strings.Index(line, " #"); idx >= 0 {
					rest := line[idx+1:]
					if sp := strings.IndexByte(rest, ' '); sp > 0 {
						return attrGroups[rest[:sp]]
					}
				}
				return ""
			}
		}
		t.Fatalf("missing define for %s in IR:\n%s", sym, ir)
		return ""
	}

	if got := funcAttrGroup("example.com/pkg.instrumented"); !strings.Contains(got, "sanitize_thread") || strings.Contains(got, "disable_sanitizer_instrumentation") {
		t.Fatalf("instrumented func missing sanitize_thread or unexpectedly disabled: attrs=%q\n%s", got, ir)
	}
	if got := funcAttrGroup("example.com/pkg.uninstrumented"); strings.Contains(got, "sanitize_thread") || !strings.Contains(got, "disable_sanitizer_instrumentation") {
		t.Fatalf("AttrNoRace func must omit sanitize_thread and set disable_sanitizer_instrumentation: attrs=%q\n%s", got, ir)
	}
}
