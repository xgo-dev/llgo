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

func TestLLVMEmbeddedAEABIMemNoBuiltins(t *testing.T) {
	spec, err := target.Resolve("", "", "thumbv7m-none-eabi")
	if err != nil {
		t.Fatal(err)
	}
	syms := []string{
		"memcpy", "memmove", "memset", "bcmp", "memcmp",
		"__aeabi_memcpy", "__aeabi_memcpy4", "__aeabi_memcpy8",
		"__aeabi_memmove", "__aeabi_memmove4", "__aeabi_memmove8",
		"__aeabi_memset", "__aeabi_memset4", "__aeabi_memset8",
		"__aeabi_memclr", "__aeabi_memclr4", "__aeabi_memclr8",
	}
	for _, sym := range syms {
		cgu := lir.NewCGU("emb.aeabi."+sym, 4)
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     sym,
			Linkage: lir.LinkWeak,
			Attr:    lir.AttrNoUnwind,
			Sig:     lir.FuncSig{CallConv: lir.CCC},
		})
		fn.NewBlock().Set(lir.BlockRet, nil, nil)
		ir, err := EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
		if err != nil {
			t.Fatalf("EmitIR(%s): %v", sym, err)
		}
		if !strings.Contains(ir, `"no-builtins"`) {
			t.Fatalf("embedded definition %s missing \"no-builtins\" attribute:\n%s", sym, ir)
		}
	}

	// Non-memory embedded function must NOT receive "no-builtins".
	cgu := lir.NewCGU("emb.normal", 4)
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "user_helper",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoUnwind,
		Sig:     lir.FuncSig{CallConv: lir.CCC},
	})
	fn.NewBlock().Set(lir.BlockRet, nil, nil)
	ir, err := EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
	if err != nil {
		t.Fatalf("EmitIR(user_helper): %v", err)
	}
	if strings.Contains(ir, `"no-builtins"`) {
		t.Fatalf("ordinary embedded function unexpectedly received \"no-builtins\":\n%s", ir)
	}
}

func TestEmitNativeDebuggerABIRecordBigEndian(t *testing.T) {
	em := &emitter{
		rt: resolvedTarget{
			addrSize:    8,
			isELF:       true,
			isBigEndian: true,
		},
		dbg:            &debugState{},
		definedGlobals: map[string]bool{},
	}
	if sym := em.emitNativeDebuggerABIRecord(); sym == "" {
		t.Fatal("emitNativeDebuggerABIRecord returned empty symbol")
	}
	got := em.out.String()
	want := `@__llgo_debugger_abi_v1 = linkonce_odr constant [16 x i8] c"LLGODBG\00\01\01\04\01\00\08\02\00"`
	if !strings.Contains(got, want) {
		t.Fatalf("big-endian debugger ABI record = %q, want substring %q", got, want)
	}
}
