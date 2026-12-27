package llvm

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func extractAsmFunc(asm, symbol string) string {
	lines := strings.Split(asm, "\n")
	start := -1
	for i, line := range lines {
		if strings.HasPrefix(line, symbol+":") {
			start = i
			break
		}
	}
	if start < 0 {
		return ""
	}
	var out strings.Builder
	for i := start; i < len(lines); i++ {
		out.WriteString(lines[i])
		out.WriteByte('\n')
		if i > start && strings.Contains(lines[i], "-- End function") {
			break
		}
	}
	return out.String()
}

// TestDarwinColdTLSNotHoistedOntoFastPathAndBranchHints builds functions with:
//  1. A Mutex.Lock-like fast path (CAS + return) and cold runtime.tlsPtr() slow path;
//  2. A hot loop around a Mutex.Lock-like CAS with a cold runtime.tlsPtr() slow path
//     (where speculatable @llvm.threadlocal.address.p0 gets hoisted by LICM);
//  3. A direct non-entry OpSymAddr("runtime.gTLS") in a cold branch;
//  4. An entry-block OpSymAddr("runtime.gTLS") that keeps inline TLS;
//  5. lir.FlagLikely and lir.FlagUnlikely conditions on BlockIf terminators.
//
// It verifies both textual LLVM IR and real clang -O2 Darwin ARM64/AMD64 ASM.
func TestDarwinColdTLSNotHoistedOntoFastPathAndBranchHints(t *testing.T) {
	cgu := lir.NewCGU("example.com/coldtls", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)

	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym:        "runtime.gTLS",
		TypeID:     cgu.AddArrayType(ptrT, 5),
		Linkage:    lir.LinkExternal,
		TLSModel:   lir.TLSInitialExec,
		ExternDecl: true,
		Align:      8,
	})

	// External cold callees.
	cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/coldtls.lockSlow",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoUnwind | lir.AttrCold,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}},
	})
	cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/coldtls.coroSusp",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoUnwind | lir.AttrCold,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}},
	})

	// Attached alwaysinline available_externally runtime.tlsPtr hook (matching inline_hooks.go).
	tlsHook := cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.tlsPtr",
		Linkage: lir.LinkAvailableExternally,
		Vis:     lir.VisDefault,
		Attr:    lir.AttrAlwaysInline | lir.AttrNoUnwind,
		Sig:     lir.FuncSig{Results: []lir.TypeID{ptrT}},
	})
	hb0 := tlsHook.AddBlock()
	hAddr := tlsHook.AddValue(hb0, lir.OpSymAddr, ptrT, 0, "runtime.gTLS")
	tlsHook.SetBlock(hb0, lir.BlockRet, []ssa.ValueID{hAddr}, nil)

	// 1. MutexLock-shaped function: fast CAS path returns immediately; slow path calls lockSlow + tlsPtr.
	lockFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/coldtls.MutexLock",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoUnwind,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}},
	})
	lb0 := lockFn.AddBlock()
	lbFast := lockFn.AddBlock()
	lbSlow := lockFn.AddBlock()
	lbSusp := lockFn.AddBlock()
	mPtr := lockFn.AddValue(lb0, lir.OpParam, ptrT, 0, "m")
	c0 := lockFn.AddValue(lb0, lir.OpConstInt, i32T, 0, "")
	c1 := lockFn.AddValue(lb0, lir.OpConstInt, i32T, 1, "")
	ok := lockFn.AddValue(lb0, lir.OpAtomicCmpXchg, i1T, PackCmpXchgOrder(OrderAcquire, OrderMonotonic), "", mPtr, c0, c1)
	lockFn.Value(ok).AddFlags(lir.FlagLikely)
	lockFn.SetBlock(lb0, lir.BlockIf, []ssa.ValueID{ok}, []ssa.BlockID{lbFast, lbSlow})

	lockFn.SetBlock(lbFast, lir.BlockRet, nil, nil)

	slowCall := lockFn.AddValue(lbSlow, lir.OpCall, voidT, 0, "example.com/coldtls.lockSlow", mPtr)
	lockFn.Value(slowCall).AddFlags(lir.FlagNoUnwind)
	tls1 := lockFn.AddValue(lbSlow, lir.OpCall, ptrT, 0, "runtime.tlsPtr")
	lockFn.Value(tls1).AddFlags(lir.FlagNoUnwind)
	suspSlot := lockFn.AddValue(lbSlow, lir.OpFieldPtr, ptrT, 8, "", tls1)
	suspVal := lockFn.AddValue(lbSlow, lir.OpLoad, ptrT, 8, "", suspSlot)
	nullP := lockFn.AddValue(lbSlow, lir.OpConstNull, ptrT, 0, "")
	isSusp := lockFn.AddValue(lbSlow, lir.OpICmp, i1T, lir.ICmpNE, "", suspVal, nullP)
	lockFn.Value(isSusp).AddFlags(lir.FlagUnlikely)
	lockFn.SetBlock(lbSlow, lir.BlockIf, []ssa.ValueID{isSusp}, []ssa.BlockID{lbSusp, lbFast})

	suspCall := lockFn.AddValue(lbSusp, lir.OpCall, voidT, 0, "example.com/coldtls.coroSusp", suspVal)
	lockFn.Value(suspCall).AddFlags(lir.FlagNoUnwind)
	lockFn.SetBlock(lbSusp, lir.BlockRet, nil, nil)

	// 2. Hot loop with cold TLS lookup (regression test for LICM hoisting @llvm.threadlocal.address.p0).
	loopFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/coldtls.LoopColdTLS",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoUnwind,
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ptrT}, {TypeID: i64T}},
			Results: []lir.TypeID{i64T},
		},
	})
	pb0 := loopFn.AddBlock()
	pbLoop := loopFn.AddBlock()
	pbSlow := loopFn.AddBlock()
	pbCont := loopFn.AddBlock()
	pbRet := loopFn.AddBlock()

	lm := loopFn.AddValue(pb0, lir.OpParam, ptrT, 0, "m")
	ln := loopFn.AddValue(pb0, lir.OpParam, i64T, 1, "n")
	z64 := loopFn.AddValue(pb0, lir.OpConstInt, i64T, 0, "")
	one64 := loopFn.AddValue(pb0, lir.OpConstInt, i64T, 1, "")
	lc0 := loopFn.AddValue(pb0, lir.OpConstInt, i32T, 0, "")
	lc1 := loopFn.AddValue(pb0, lir.OpConstInt, i32T, 1, "")
	loopFn.SetBlock(pb0, lir.BlockPlain, nil, []ssa.BlockID{pbLoop})

	iPhi := loopFn.AddValue(pbLoop, lir.OpPhi, i64T, 0, "")
	lok := loopFn.AddValue(pbLoop, lir.OpAtomicCmpXchg, i1T, PackCmpXchgOrder(OrderAcquire, OrderMonotonic), "", lm, lc0, lc1)
	loopFn.Value(lok).AddFlags(lir.FlagLikely)
	loopFn.SetBlock(pbLoop, lir.BlockIf, []ssa.ValueID{lok}, []ssa.BlockID{pbCont, pbSlow})

	lSlow := loopFn.AddValue(pbSlow, lir.OpCall, voidT, 0, "example.com/coldtls.lockSlow", lm)
	loopFn.Value(lSlow).AddFlags(lir.FlagNoUnwind)
	ltls := loopFn.AddValue(pbSlow, lir.OpCall, ptrT, 0, "runtime.tlsPtr")
	loopFn.Value(ltls).AddFlags(lir.FlagNoUnwind)
	lslot := loopFn.AddValue(pbSlow, lir.OpFieldPtr, ptrT, 8, "", ltls)
	lval := loopFn.AddValue(pbSlow, lir.OpLoad, ptrT, 8, "", lslot)
	lnull := loopFn.AddValue(pbSlow, lir.OpConstNull, ptrT, 0, "")
	lne := loopFn.AddValue(pbSlow, lir.OpICmp, i1T, lir.ICmpNE, "", lval, lnull)
	loopFn.Value(lne).AddFlags(lir.FlagUnlikely)
	pbSusp := loopFn.AddBlock()
	loopFn.SetBlock(pbSlow, lir.BlockIf, []ssa.ValueID{lne}, []ssa.BlockID{pbSusp, pbCont})
	lsCall := loopFn.AddValue(pbSusp, lir.OpCall, voidT, 0, "example.com/coldtls.coroSusp", lval)
	loopFn.Value(lsCall).AddFlags(lir.FlagNoUnwind)
	loopFn.SetBlock(pbSusp, lir.BlockRet, []ssa.ValueID{z64}, nil)

	inc := loopFn.AddValue(pbCont, lir.OpIAdd, i64T, 0, "", iPhi, one64)
	done := loopFn.AddValue(pbCont, lir.OpICmp, i1T, lir.ICmpEQ, "", inc, ln)
	loopFn.SetBlock(pbCont, lir.BlockIf, []ssa.ValueID{done}, []ssa.BlockID{pbRet, pbLoop})
	loopFn.SetValueArgs(iPhi, z64, inc)
	loopFn.SetBlock(pbRet, lir.BlockRet, []ssa.ValueID{inc}, nil)

	// 3. Direct non-entry OpSymAddr("runtime.gTLS") in a cold branch.
	symFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/coldtls.ColdSymAddr",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoUnwind,
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ptrT}, {TypeID: i1T}},
			Results: []lir.TypeID{ptrT},
		},
	})
	sb0 := symFn.AddBlock()
	sbCold := symFn.AddBlock()
	sbFast := symFn.AddBlock()
	sp0 := symFn.AddValue(sb0, lir.OpParam, ptrT, 0, "p")
	scold := symFn.AddValue(sb0, lir.OpParam, i1T, 1, "cold")
	symFn.Value(scold).AddFlags(lir.FlagUnlikely)
	symFn.SetBlock(sb0, lir.BlockIf, []ssa.ValueID{scold}, []ssa.BlockID{sbCold, sbFast})
	saddr := symFn.AddValue(sbCold, lir.OpSymAddr, ptrT, 8, "runtime.gTLS")
	sval := symFn.AddValue(sbCold, lir.OpLoad, ptrT, 8, "", saddr)
	symFn.SetBlock(sbCold, lir.BlockRet, []ssa.ValueID{sval}, nil)
	symFn.SetBlock(sbFast, lir.BlockRet, []ssa.ValueID{sp0}, nil)

	// 4. Entry-block OpSymAddr("runtime.gTLS") must keep direct inline @llvm.threadlocal.address.p0.
	hotFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/coldtls.HotEntryTLS",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoUnwind,
		Sig:     lir.FuncSig{Results: []lir.TypeID{ptrT}},
	})
	eb0 := hotFn.AddBlock()
	eaddr := hotFn.AddValue(eb0, lir.OpSymAddr, ptrT, 0, "runtime.gTLS")
	eval := hotFn.AddValue(eb0, lir.OpLoad, ptrT, 8, "", eaddr)
	hotFn.SetBlock(eb0, lir.BlockRet, []ssa.ValueID{eval}, nil)

	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	// Verify IR on Darwin ARM64 vs Linux ARM64.
	darwinSpec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	darwinIR, err := EmitIR(cgu, backend.Options{Target: darwinSpec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR(darwin/arm64): %v", err)
	}
	for _, want := range []string{
		`define internal preserve_mostcc ptr @"__llgo.tls.cold.runtime.gTLS"() noinline nounwind memory(none)`,
		`call preserve_mostcc ptr @"__llgo.tls.cold.runtime.gTLS"() nounwind`,
		`call i1 @"llvm.expect.i1"(i1 `,
		`, i1 true)`,
		`, i1 false)`,
		`declare i1 @"llvm.expect.i1"(i1, i1)`,
	} {
		if !strings.Contains(darwinIR, want) {
			t.Fatalf("darwin/arm64 IR missing %q:\n%s", want, darwinIR)
		}
	}
	// HotEntryTLS must keep inline @llvm.threadlocal.address.p0 without calling the cold helper.
	hotIdx := strings.Index(darwinIR, `define ptr @"example.com/coldtls.HotEntryTLS"`)
	if hotIdx < 0 {
		t.Fatalf("missing HotEntryTLS definition in IR")
	}
	hotBody := darwinIR[hotIdx:]
	if end := strings.Index(hotBody, "\n}\n"); end >= 0 {
		hotBody = hotBody[:end]
	}
	if !strings.Contains(hotBody, `call ptr @"llvm.threadlocal.address.p0"(ptr @"runtime.gTLS")`) {
		t.Fatalf("HotEntryTLS lost inline threadlocal.address:\n%s", hotBody)
	}
	if strings.Contains(hotBody, "__llgo.tls.cold.") {
		t.Fatalf("HotEntryTLS unexpectedly called cold TLS helper:\n%s", hotBody)
	}

	// Linux ELF should keep direct threadlocal.address everywhere (cheap register-relative TLS).
	linuxSpec, err := target.Resolve("linux", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	linuxIR, err := EmitIR(cgu, backend.Options{Target: linuxSpec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR(linux/arm64): %v", err)
	}
	if strings.Contains(linuxIR, "__llgo.tls.cold.") {
		t.Fatalf("linux/arm64 IR unexpectedly emitted Mach-O cold TLS helper:\n%s", linuxIR)
	}

	// Verify real clang -O2 Darwin ARM64 & AMD64 assembly when clang >= 16 is available.
	b, err := New(Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer b.Close()
	if b.ClangPath() == "" || (b.ClangMajorVersion() > 0 && b.ClangMajorVersion() < 16) {
		t.Skip("clang >= 16 not available")
	}

	llPath := filepath.Join(t.TempDir(), "coldtls.ll")
	if err := os.WriteFile(llPath, []byte(darwinIR), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(
		b.ClangPath(), "-O2", "-S", "-target", "arm64-apple-macosx15.0.0", "-mcpu=apple-m1",
		"-o", "-", llPath,
	).CombinedOutput()
	if err != nil {
		t.Fatalf("clang -O2 darwin/arm64 failed: %v\n%s", err, string(out))
	}
	asm := string(out)

	// 1. MutexLock entry block must return directly on CAS success with ZERO bl/blr/TLVPPAGE.
	lockAsm := extractAsmFunc(asm, `"_example.com/coldtls.MutexLock"`)
	if lockAsm == "" {
		t.Fatalf("missing MutexLock in darwin/arm64 asm:\n%s", asm)
	}
	lockEntry := lockAsm
	if idx := strings.Index(lockEntry, "\tret\n"); idx >= 0 {
		lockEntry = lockEntry[:idx]
	}
	for _, bad := range []string{"TLVPPAGE", "blr", "bl\t", "stp\t"} {
		if strings.Contains(lockEntry, bad) {
			t.Fatalf("MutexLock fast path contains %q:\n%s", bad, lockAsm)
		}
	}

	// 2. LoopColdTLS entry/preheader must NOT hoist cold TLS or TLVPPAGE before the loop!
	loopAsm := extractAsmFunc(asm, `"_example.com/coldtls.LoopColdTLS"`)
	if loopAsm == "" {
		t.Fatalf("missing LoopColdTLS in darwin/arm64 asm:\n%s", asm)
	}
	loopEntry := loopAsm
	if idx := strings.Index(loopEntry, "LBB"); idx >= 0 {
		loopEntry = loopEntry[:idx]
	}
	for _, bad := range []string{"TLVPPAGE", "blr", "__llgo.tls.cold"} {
		if strings.Contains(loopEntry, bad) {
			t.Fatalf("LoopColdTLS entry/preheader hoisted TLS (%q):\n%s", bad, loopAsm)
		}
	}

	// 3. ColdSymAddr fast path must be leaf (ZERO stp/bl/blr/TLVPPAGE before ret).
	symAsm := extractAsmFunc(asm, `"_example.com/coldtls.ColdSymAddr"`)
	if symAsm == "" {
		t.Fatalf("missing ColdSymAddr in darwin/arm64 asm:\n%s", asm)
	}
	symEntry := symAsm
	if idx := strings.Index(symEntry, "\tret\n"); idx >= 0 {
		symEntry = symEntry[:idx]
	}
	for _, bad := range []string{"TLVPPAGE", "blr", "bl\t", "stp\t"} {
		if strings.Contains(symEntry, bad) {
			t.Fatalf("ColdSymAddr fast path contains %q:\n%s", bad, symAsm)
		}
	}

	// 4. Also confirm darwin/amd64 emits valid -O2 assembly cleanly.
	amdSpec, err := target.Resolve("darwin", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	amdIR, err := EmitIR(cgu, backend.Options{Target: amdSpec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR(darwin/amd64): %v", err)
	}
	amdPath := filepath.Join(t.TempDir(), "coldtls_amd64.ll")
	if err := os.WriteFile(amdPath, []byte(amdIR), 0o600); err != nil {
		t.Fatal(err)
	}
	if amdOut, err := exec.Command(
		b.ClangPath(), "-O2", "-S", "-target", "x86_64-apple-macosx15.0.0",
		"-o", "-", amdPath,
	).CombinedOutput(); err != nil {
		t.Fatalf("clang -O2 darwin/amd64 failed: %v\n%s", err, string(amdOut))
	}
}
