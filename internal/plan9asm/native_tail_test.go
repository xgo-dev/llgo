package plan9asm

import (
	"fmt"
	"strings"
	"testing"

	llvm "github.com/xgo-dev/llvm"
	asm "github.com/xgo-dev/plan9asm"
)

func TestNativeTailEmitterContract(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			code, _, err := asm.TranslateNativeSource([]byte("TEXT bridge<>(SB), NOSPLIT|NOFRAME, $0-0\nstart:\n MOVD $7, R0\n B start\n"), asm.NativeOptions{GOOS: goos, GOARCH: "arm64"})
			if err != nil {
				t.Fatal(err)
			}
			body, err := adaptNativeTailAssembly(code)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{".p2align 2", "Lnative_func_0${:uid}:", "Lnative_0_label_0${:uid}:", "b Lnative_0_label_0${:uid}"} {
				if !strings.Contains(body, want) {
					t.Fatalf("missing %q in adapted emitter output:\n%s", want, body)
				}
			}
			if strings.Contains(body, ".text") || strings.Contains(body, ".section") || strings.Contains(body, ".type") || strings.Contains(body, ".size") {
				t.Fatalf("object directives leaked into inline assembly:\n%s", body)
			}
		})
	}
	for _, code := range []string{"ret\n", "Lnative_func_0:\nLnative_func_0:\n", "Lnative_func_1:\n", "Lnative_func_0:\nunknown:\n", "Lnative_func_0:\n:\n", "Lnative_func_0:\n.section .data\n", "Lnative_func_0:\n.globl changed\n"} {
		if _, err := adaptNativeTailAssembly(code); err == nil {
			t.Errorf("accepted unexpected emitter format %q", code)
		}
	}
	if body, err := adaptNativeTailAssembly("Lnative_func_0:\nmov x0, $7\n"); err != nil || !strings.Contains(body, "$$7") {
		t.Fatalf("LLVM dollar escaping: %q, %v", body, err)
	}
}

const nativeTailFixture = `TEXT ·Enter(SB), NOSPLIT|NOFRAME, $0-16
	MOVD target+0(FP), R27
	MOVD context+8(FP), R0
	MOVD R29, 16(R0)
	MOVD RSP, R19
	MOVD R19, 24(R0)
	MOVD R30, 32(R0)
	JMP (R27)
`

func TestNativeTailTransfer(t *testing.T) {
	pkg := mustTestPackage(t, "example.com/tail", "package tail\nfunc Enter(target, context uintptr)\n")
	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			tr, err := TranslateSourceModuleForPkg(pkg, "tail_arm64.s", []byte(nativeTailFixture), goos, "arm64")
			if err != nil {
				t.Fatal(err)
			}
			defer tr.Module.Dispose()
			if err := llvm.VerifyModule(tr.Module, llvm.ReturnStatusAction); err != nil {
				t.Fatal(err)
			}
			ir := tr.Module.String()
			if strings.Contains(ir, "@GC_do_blocking") {
				t.Fatal("collector-free translation acquired a BDWGC dependency")
			}
			if got := strings.Contains(ir, "~{x18}"); got != (goos == "linux") {
				t.Fatalf("x18 clobber = %t on %s", got, goos)
			}
			for _, want := range []string{"native.tail:", "ldr x27, [sp, #8]", "ldr x0, [sp, #16]", "str x29, [x0, #16]", "str x30, [x0, #32]", "br x27", "bl Lnative_func_0${:uid}", "~{x19}", "~{v8}", "~{lr}", "ret void", "noinline"} {
				if !strings.Contains(ir, want) {
					t.Fatalf("missing %q:\n%s", want, ir)
				}
			}
			emitNativeTailObject(t, tr.Module)
		})
	}
}

func TestNativeTailTransferBDWGC(t *testing.T) {
	pkg := mustTestPackage(t, "example.com/tail", "package tail\nfunc Enter(target *byte, context uintptr)\nvar entryAddr uintptr\n")
	source := nativeTailFixture + "DATA ·entryAddr(SB)/8, $·Enter(SB)\nGLOBL ·entryAddr(SB), NOPTR, $8\n"
	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			tr, err := TranslateSourceModuleForPkgWithOptions(pkg, "tail_arm64.s", []byte(source), goos, "arm64", TranslateOptions{NativeBDWGC: true})
			if err != nil {
				t.Fatal(err)
			}
			defer tr.Module.Dispose()
			if err := llvm.VerifyModule(tr.Module, llvm.ReturnStatusAction); err != nil {
				t.Fatal(err)
			}
			entry := tr.Module.NamedFunction("example.com/tail.Enter")
			if ir := entry.String(); !strings.Contains(ir, "@GC_do_blocking") || strings.Contains(ir, "asm sideeffect") {
				t.Fatalf("public entry bypasses collector transition:\n%s", ir)
			}
			global := tr.Module.NamedGlobal("example.com/tail.entryAddr")
			if global.IsNil() || global.Initializer().IsNil() || strings.Contains(global.Initializer().String(), "$native") {
				t.Fatalf("assembly DATA bypasses public collector transition:\n%s", tr.Module.String())
			}
			emitNativeTailObject(t, tr.Module)
		})
	}
}

func TestNativeTailTransferHybridGC(t *testing.T) {
	pkg := mustTestPackage(t, "example.com/tail", "package tail\nfunc Enter(target *byte, context uintptr)\nvar entryAddr uintptr\n")
	source := nativeTailFixture + "DATA ·entryAddr(SB)/8, $·Enter(SB)\nGLOBL ·entryAddr(SB), NOPTR, $8\n"
	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			tr, err := TranslateSourceModuleForPkgWithOptions(pkg, "tail_arm64.s", []byte(source), goos, "arm64", TranslateOptions{NativeHybridGC: true})
			if err != nil {
				t.Fatal(err)
			}
			defer tr.Module.Dispose()
			if err := llvm.VerifyModule(tr.Module, llvm.ReturnStatusAction); err != nil {
				t.Fatal(err)
			}
			entry := tr.Module.NamedFunction("example.com/tail.Enter")
			if ir := entry.String(); !strings.Contains(ir, "@llgo_hgc_do_blocking") || strings.Contains(ir, "asm sideeffect") {
				t.Fatalf("public entry bypasses hybridgc collector transition:\n%s", ir)
			}
			emitNativeTailObject(t, tr.Module)
		})
	}
}

func TestNativeTailTransferPreprocessedFlags(t *testing.T) {
	pkg := mustTestPackage(t, "example.com/tail", "package tail\nfunc Enter(target, context uintptr)\n")
	for _, goos := range []string{"darwin", "linux"} {
		for _, flags := range []string{"4|512", "516", "0x204"} {
			t.Run(goos+"/"+flags, func(t *testing.T) {
				source := strings.Replace(nativeTailFixture, "NOSPLIT|NOFRAME", flags, 1)
				tr, err := TranslateSourceModuleForPkgWithOptions(pkg, "tail_arm64.s", []byte(source), goos, "arm64", TranslateOptions{SourcePreprocessed: true, NativeBDWGC: true})
				if err != nil {
					t.Fatal(err)
				}
				defer tr.Module.Dispose()
				if err := llvm.VerifyModule(tr.Module, llvm.ReturnStatusAction); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(tr.Module.NamedFunction("example.com/tail.Enter").String(), "@GC_do_blocking") {
					t.Fatal("preprocessed native entry bypasses the collector transition")
				}
				emitNativeTailObject(t, tr.Module)
			})
		}
	}
}

func TestNativeTailTransferBDWGCArgumentAttributes(t *testing.T) {
	pkg := mustTestPackage(t, "example.com/tail", "package tail\nfunc Enter(target *byte)\n")
	source := "TEXT ·Enter(SB), NOSPLIT|NOFRAME, $0-8\nMOVD target+0(FP), R27\nJMP (R27)\n"
	tr, err := TranslateSourceModuleForPkg(pkg, "tail_arm64.s", []byte(source), "linux", "arm64")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Module.Dispose()
	native := tr.Module.NamedFunction("example.com/tail.Enter")
	kind := llvm.AttributeKindID("nonnull")
	native.AddAttributeAtIndex(1, tr.Module.Context().CreateEnumAttribute(kind, 0))
	wrapNativeTailBlocking(tr.Module, native, "GC_do_blocking")
	entry := tr.Module.NamedFunction("example.com/tail.Enter")
	if entry.GetEnumAttributeAtIndex(1, kind).IsNil() {
		t.Fatal("public collector wrapper dropped its argument guarantee")
	}
	callback := tr.Module.NamedFunction("example.com/tail.Enter$blocked")
	if ir := callback.String(); !strings.Contains(ir, `(ptr nonnull `) {
		t.Fatalf("native forwarding call dropped its argument guarantee:\n%s", ir)
	}
	if !entry.GetEnumFunctionAttribute(llvm.AttributeKindID("noinline")).IsNil() || native.GetEnumFunctionAttribute(llvm.AttributeKindID("noinline")).IsNil() {
		t.Fatal("physical noinline policy was not kept at the native boundary")
	}
	if err := llvm.VerifyModule(tr.Module, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	emitNativeTailObject(t, tr.Module)
}

func TestNativeTailTransferRejectsUnsupportedABI(t *testing.T) {
	for _, tc := range []struct{ name, decl, source string }{
		{"result", "func Enter(target uintptr) uintptr", "TEXT ·Enter(SB), NOSPLIT|NOFRAME, $0-16\nMOVD target+0(FP), R27\nJMP (R27)\n"},
		{"frame", "func Enter(target, context uintptr)", strings.Replace(nativeTailFixture, "$0-16", "$16-16", 1)},
		{"narrow", "func Enter(target uintptr, context uint32)", nativeTailFixture},
		{"flags", "func Enter(target, context uintptr)", strings.Replace(nativeTailFixture, "NOSPLIT|NOFRAME", "NOSPLIT", 1)},
		{"implicit flags", "func Enter(target, context uintptr)", strings.Replace(nativeTailFixture, "NOSPLIT|NOFRAME, ", "", 1)},
		{"unknown flag", "func Enter(target, context uintptr)", strings.Replace(nativeTailFixture, "NOSPLIT|NOFRAME", "NOSPLIT|NOFRAME|DUPOK", 1)},
		{"pseudo SP", "func Enter(target, context uintptr)", strings.Replace(nativeTailFixture, "RSP", "SP", 1)},
		{"reserved body register", "func Enter(target, context uintptr)", strings.Replace(nativeTailFixture, "\tMOVD R29,", "\tMOVD R18, R5\n\tMOVD R29,", 1)},
		{"late frame load", "func Enter(target, context uintptr)", strings.Replace(nativeTailFixture, "\tMOVD R29,", "\tMOVD RSP, R19\n\tMOVD context+8(FP), R0\n\tMOVD R29,", 1)},
		{"nonterminal transfer", "func Enter(target, context uintptr)", nativeTailFixture + "\tRET\n"},
		{"multiple transfers", "func Enter(target, context uintptr)", strings.Replace(nativeTailFixture, "\tMOVD R29,", "\tJMP (R27)\n\tMOVD R29,", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pkg := mustTestPackage(t, "example.com/tail", "package tail\n"+tc.decl+"\n")
			tr, err := TranslateSourceModuleForPkg(pkg, "tail_arm64.s", []byte(tc.source), "linux", "arm64")
			if err == nil {
				tr.Module.Dispose()
				t.Fatal("unsupported native tail ABI accepted")
			}
		})
	}
}

func TestNativeTailTransferArgumentLimits(t *testing.T) {
	for _, argc := range []int{0, 1, 8, 9} {
		t.Run(fmt.Sprint(argc), func(t *testing.T) {
			var names []string
			for i := 0; i < argc; i++ {
				names = append(names, fmt.Sprintf("arg%d", i))
			}
			params := ""
			load := "MOVD $4096, R27"
			if argc != 0 {
				params = strings.Join(names, ", ") + " uintptr"
				load = "MOVD arg0+0(FP), R27"
			}
			pkg := mustTestPackage(t, "example.com/tail", "package tail\nfunc Enter("+params+")\n")
			source := fmt.Sprintf("TEXT ·Enter(SB), NOSPLIT|NOFRAME, $0-%d\n%s\nJMP (R27)\n", argc*8, load)
			tr, err := TranslateSourceModuleForPkg(pkg, "tail_arm64.s", []byte(source), "linux", "arm64")
			if argc > 8 {
				if err == nil {
					tr.Module.Dispose()
					t.Fatal("stack-passed arguments accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer tr.Module.Dispose()
			if err := llvm.VerifyModule(tr.Module, llvm.ReturnStatusAction); err != nil {
				t.Fatal(err)
			}
			emitNativeTailObject(t, tr.Module)
		})
	}
}

func TestNativeTailTransferHonorsGoBinderFilter(t *testing.T) {
	pkg := mustTestPackage(t, "syscall", "package syscall\nfunc rawVforkSyscall(target, context uintptr)\nfunc Kept()\n")
	source := strings.Replace(nativeTailFixture, "·Enter", "·rawVforkSyscall", 1)
	source += "TEXT ·Kept(SB), NOSPLIT, $0-0\nRET\n"
	tr, err := TranslateSourceModuleForPkg(pkg, "tail_arm64.s", []byte(source), "linux", "arm64")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Module.Dispose()
	if fn := tr.Module.NamedFunction("syscall.rawVforkSyscall"); !fn.IsNil() && !fn.IsDeclaration() {
		t.Fatal("runtime-provided entry acquired a second assembly body")
	}
}

func TestNativeTailTransferControlFlow(t *testing.T) {
	pkg := mustTestPackage(t, "example.com/tail", "package tail\nfunc Enter(target, context uintptr)\n")
	for _, label := range []string{"transfer___tail_uid__", "Lnative_func_0", "Ltail_done"} {
		t.Run(label, func(t *testing.T) {
			source := strings.Replace(nativeTailFixture, "\tMOVD R29,", "\tCBZ R0, "+label+"\n\tMOVD R29,", 1)
			source = strings.Replace(source, "\tJMP (R27)", label+":\n\tJMP (R27)", 1)
			tr, err := TranslateSourceModuleForPkg(pkg, "tail_arm64.s", []byte(source), "linux", "arm64")
			if err != nil {
				t.Fatal(err)
			}
			defer tr.Module.Dispose()
			if err := llvm.VerifyModule(tr.Module, llvm.ReturnStatusAction); err != nil {
				t.Fatal(err)
			}
			if ir := tr.Module.String(); strings.Contains(ir, "___tail_uid__") || !strings.Contains(ir, "Lnative_0_label_0${:uid}") {
				t.Fatalf("source label was not normalized and uniquified:\n%s", ir)
			}
			emitNativeTailObject(t, tr.Module)
		})
	}
}

func emitNativeTailObject(t *testing.T, mod llvm.Module) {
	t.Helper()
	llvm.InitializeAllTargetInfos()
	llvm.InitializeAllTargets()
	llvm.InitializeAllTargetMCs()
	llvm.InitializeAllAsmPrinters()
	llvm.InitializeAllAsmParsers()
	target, err := llvm.GetTargetFromTriple(mod.Target())
	if err != nil {
		t.Fatal(err)
	}
	machine := target.CreateTargetMachine(mod.Target(), "generic", "", llvm.CodeGenLevelDefault, llvm.RelocPIC, llvm.CodeModelDefault)
	defer machine.Dispose()
	object, err := machine.EmitToMemoryBuffer(mod, llvm.ObjectFile)
	if err != nil {
		t.Fatal(err)
	}
	object.Dispose()
}

func TestNativeTailTransferRejectsSpecialTargetRegisters(t *testing.T) {
	pkg := mustTestPackage(t, "example.com/tail", "package tail\nfunc Enter(target, context uintptr)\n")
	for _, reg := range []string{"R18", "R29", "R30"} {
		t.Run(reg, func(t *testing.T) {
			source := strings.Replace(nativeTailFixture, "JMP (R27)", "JMP ("+reg+")", 1)
			tr, err := TranslateSourceModuleForPkg(pkg, "tail_arm64.s", []byte(source), "linux", "arm64")
			if err == nil {
				tr.Module.Dispose()
				t.Fatal("special target register accepted")
			}
			if !strings.Contains(err.Error(), "unsupported tail register") {
				t.Fatal(err)
			}
		})
	}
}

func TestNativeTailInternalGuards(t *testing.T) {
	pkg := mustTestPackage(t, "example.com/tail", "package tail\nvar NotAFunc int\nfunc Enter(target, context uintptr)\n")
	resolve := ResolveSymFunc(pkg.PkgPath)

	// Non-arm64 / unsupported target returns cleanly.
	if sigs, only, err := nativeTailSignatures(pkg, []byte(nativeTailFixture), resolve, "linux", "amd64"); err != nil || only || len(sigs) != 0 {
		t.Fatalf("nativeTailSignatures(amd64) = %v, %v, %v", sigs, only, err)
	}
	// Parse error in nativeTailSignatures.
	if _, _, err := nativeTailSignatures(pkg, []byte("TEXT ·Enter(SB), NOSPLIT, $bad\n"), resolve, "linux", "arm64"); err == nil {
		t.Fatal("expected parse error from nativeTailSignatures")
	}
	// Foreign package prefix and non-func declaration stay non-physical.
	mixed := "TEXT other·Fn(SB), NOSPLIT|NOFRAME, $0-0\nJMP (R0)\nTEXT ·NotAFunc(SB), NOSPLIT|NOFRAME, $0-0\nJMP (R0)\n"
	if sigs, only, err := nativeTailSignatures(pkg, []byte(mixed), resolve, "linux", "arm64"); err != nil || only || len(sigs) != 0 {
		t.Fatalf("nativeTailSignatures(mixed) = %v, %v, %v", sigs, only, err)
	}

	// declareNativeTailEntries: placeholder global replacement, defined-data conflict, and conflicting LLVM function.
	ctx := llvm.NewContext()
	defer ctx.Dispose()
	sig := asm.FuncSig{Name: "example.com/tail.Enter", Args: []asm.LLVMType{asm.Ptr, asm.I64}, Ret: asm.Void}
	sigsMap := map[string]asm.FuncSig{sig.Name: sig}
	{
		mod := ctx.NewModule("placeholder")
		defer mod.Dispose()
		ph := llvm.AddGlobal(mod, ctx.Int8Type(), sig.Name)
		ph.SetLinkage(llvm.ExternalLinkage)
		tr := &asm.GoModuleTranslation{Module: mod, Signatures: map[string]asm.FuncSig{}}
		if err := declareNativeTailEntries(tr, sigsMap, []byte(nativeTailFixture), resolve); err != nil {
			t.Fatalf("declareNativeTailEntries(placeholder): %v", err)
		}
		if mod.NamedFunction(sig.Name).IsNil() {
			t.Fatal("expected callable entry replacing declaration placeholder")
		}
	}
	{
		mod := ctx.NewModule("defined_conflict")
		defer mod.Dispose()
		g := llvm.AddGlobal(mod, ctx.Int8Type(), sig.Name)
		g.SetInitializer(llvm.ConstInt(ctx.Int8Type(), 1, false))
		tr := &asm.GoModuleTranslation{Module: mod, Signatures: map[string]asm.FuncSig{}}
		if err := declareNativeTailEntries(tr, sigsMap, []byte(nativeTailFixture), resolve); err == nil {
			t.Fatal("expected conflict error against defined global")
		}
	}
	{
		mod := ctx.NewModule("fn_conflict")
		defer mod.Dispose()
		llvm.AddFunction(mod, sig.Name, llvm.FunctionType(ctx.Int64Type(), nil, false))
		tr := &asm.GoModuleTranslation{Module: mod, Signatures: map[string]asm.FuncSig{}}
		if err := declareNativeTailEntries(tr, sigsMap, []byte(nativeTailFixture), resolve); err == nil {
			t.Fatal("expected conflict error against mismatched LLVM function")
		}
	}
	{
		mod := ctx.NewModule("parse_err")
		defer mod.Dispose()
		tr := &asm.GoModuleTranslation{Module: mod, Signatures: map[string]asm.FuncSig{}}
		if err := declareNativeTailEntries(tr, sigsMap, []byte("TEXT ·Enter(SB), NOSPLIT, $bad\n"), resolve); err == nil {
			t.Fatal("expected parse error from declareNativeTailEntries")
		}
	}

	// lowerNativeTailTransfers: parse error and missing Go declaration.
	{
		mod := ctx.NewModule("lower_guards")
		defer mod.Dispose()
		if err := lowerNativeTailTransfers(mod, []byte("TEXT ·Enter(SB), NOSPLIT, $bad\n"), nil, resolve, "linux", "arm64", "", nil); err == nil {
			t.Fatal("expected parse error from lowerNativeTailTransfers")
		}
		llvm.AddFunction(mod, sig.Name, llvm.FunctionType(ctx.VoidType(), nil, false))
		if err := lowerNativeTailTransfers(mod, []byte(nativeTailFixture), map[string]asm.FuncSig{}, resolve, "linux", "arm64", "", sigsMap); err == nil {
			t.Fatal("expected missing Go declaration error")
		}
		if err := replaceNativeTailEntry(mod, sig, "linux", "ret\n"); err == nil {
			t.Fatal("expected missing/mismatched typed LLVM entry error")
		}
	}

	// validateNativeTailTransfer with fewer than 2 instructions.
	if _, err := validateNativeTailTransfer(asm.Func{Instrs: []asm.Instr{{Op: asm.OpTEXT}}}, sig); err == nil {
		t.Fatal("expected error for function with < 2 instructions")
	}
}
