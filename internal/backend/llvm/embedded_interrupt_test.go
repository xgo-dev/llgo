package llvm

import (
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

func TestLLVMEmbeddedEmitGlobalsNoBuiltinsAndClangArgs(t *testing.T) {
	spec, err := target.Resolve("", "", "riscv32-none")
	if err != nil {
		t.Fatal(err)
	}

	cgu := lir.NewCGU("emb.mod", 4)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 4, 4)
	cgu.Globals = append(cgu.Globals,
		lir.Global{
			Sym:        "__heap_start",
			TypeID:     i8T,
			Linkage:    lir.LinkExternWeak,
			ExternDecl: true,
			Section:    ".bss",
			Align:      4,
		},
		lir.Global{
			Sym:        "__ro_sym",
			TypeID:     i8T,
			Linkage:    lir.LinkExternWeak,
			ExternDecl: true,
			Const:      true,
			TLSModel:   lir.TLSInitialExec,
		},
	)

	// External weak func decl.
	cgu.AddFunc(lir.FuncSpec{
		Sym:     "opt_hook",
		Linkage: lir.LinkExternWeak,
		Sig:     lir.FuncSig{CallConv: lir.CCC},
	})

	// Bare-metal memcpy definition -> must get "no-builtins".
	mc := cgu.AddFunc(lir.FuncSpec{
		Sym:     "memcpy",
		Linkage: lir.LinkWeak,
		Attr:    lir.AttrNoUnwind,
		Sig: lir.FuncSig{
			CallConv: lir.CCC,
			Params:   []lir.ParamSpec{{TypeID: ptrT}},
			Results:  []lir.TypeID{ptrT},
		},
	})
	b0 := mc.NewBlock()
	p0 := b0.AddValue(lir.OpParam, ptrT, 0, "dst")
	b0.Set(lir.BlockRet, []lir.ValueID{p0.ID}, nil)

	ir, err := EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	for _, want := range []string{
		`@__heap_start = extern_weak global i8, section ".bss", align 4`,
		`@__ro_sym = extern_weak thread_local(initialexec) constant i8, align 1`,
		`declare extern_weak void @opt_hook()`,
		`"no-builtins"`,
	} {
		if !strings.Contains(ir, want) {
			t.Errorf("IR missing %q:\n%s", want, ir)
		}
	}

	// Verify bare-metal Clang base args include section splitting and -mabi=ilp32.
	rt, err := resolveTarget(spec, cgu.AddrSize)
	if err != nil {
		t.Fatalf("resolveTarget: %v", err)
	}
	b := &Backend{}
	args, err := b.buildClangBaseArgs(rt, backend.Options{Target: spec, OptLevel: backend.OptOs})
	if err != nil {
		t.Fatalf("buildClangBaseArgs: %v", err)
	}
	for _, want := range []string{"-ffunction-sections", "-fdata-sections", "-mabi=ilp32"} {
		if !slices.Contains(args, want) {
			t.Errorf("buildClangBaseArgs missing %q: %v", want, args)
		}
	}
}
