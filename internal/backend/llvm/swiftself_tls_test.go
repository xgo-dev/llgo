package llvm

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// TestSwiftSelfTLSCodegenAndLegacyRetirement verifies that:
//  1. ParamSwiftSelf | ParamNonNull + DerefBytes=64 emits
//     `ptr swiftself nonnull dereferenceable(64)` on definitions, declarations,
//     direct calls, and indirect calls.
//  2. On ARM64 (Darwin/Linux) and AMD64 (Linux/Windows) at -O2, hot functions
//     receiving swiftself access TLS directly via x20 / r13 with ZERO
//     _tlv_get_addr, ZERO __llgo.tls.cold.*, ZERO mrs TPIDRRO_EL0, and ZERO
//     %fs:/%gs: instructions.
//  3. Legacy Darwin cold-TLS workaround (`__llgo.tls.cold.*`) is fully retired:
//     all targets emit uniform @llvm.threadlocal.address.p0 for OpSymAddr on
//     TLS globals (including non-entry blocks on Darwin).
func TestSwiftSelfTLSCodegenAndLegacyRetirement(t *testing.T) {
	cgu := lir.NewCGU("demo.swiftself_tls", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)

	tlsSpec := lir.ParamSpec{
		TypeID:     ptrT,
		Attr:       lir.ParamSwiftSelf | lir.ParamNonNull,
		DerefBytes: 64,
	}

	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym:        "runtime.gTLS",
		TypeID:     i8T,
		Linkage:    lir.LinkExternal,
		TLSModel:   lir.TLSInitialExec,
		ExternDecl: true,
	})

	// External declaration carrying swiftself nonnull dereferenceable(64).
	cgu.AddFunc(lir.FuncSpec{
		Sym:     "demo.Callee",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoUnwind,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: i64T}, tlsSpec},
			Results:  []lir.TypeID{i64T},
		},
	})

	// Hot Go function reading tls.m (@16), calling demo.Callee with swiftself,
	// and reading tls.curG (@24) after the call.
	hotFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "demo.HotBody",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoUnwind,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: i64T}, tlsSpec},
			Results:  []lir.TypeID{i64T},
		},
	})
	hb0 := hotFn.AddBlock()
	px := hotFn.AddValue(hb0, lir.OpParam, i64T, 0, "x")
	ptls := hotFn.AddValue(hb0, lir.OpParam, ptrT, 1, "tls")
	mPtr := hotFn.AddValue(hb0, lir.OpFieldPtr, ptrT, 16, "tls.m", ptls)
	mVal := hotFn.AddValue(hb0, lir.OpLoad, i64T, 8, "", mPtr)
	callID := hotFn.AddValue(hb0, lir.OpCall, i64T, int64(lir.CCGo), "demo.Callee", px, ptls)
	hotFn.Value(callID).AddFlags(lir.FlagNoUnwind)
	hotFn.SetCallSig(callID, lir.FuncSig{
		CallConv: lir.CCGo,
		Params:   []lir.ParamSpec{{TypeID: i64T}, tlsSpec},
		Results:  []lir.TypeID{i64T},
	})
	gPtr := hotFn.AddValue(hb0, lir.OpFieldPtr, ptrT, 24, "tls.curG", ptls)
	gVal := hotFn.AddValue(hb0, lir.OpLoad, i64T, 8, "", gPtr)
	sum1 := hotFn.AddValue(hb0, lir.OpIAdd, i64T, 0, "", mVal, callID)
	sum2 := hotFn.AddValue(hb0, lir.OpIAdd, i64T, 0, "", sum1, gVal)
	hotFn.SetBlock(hb0, lir.BlockRet, []ssa.ValueID{sum2}, nil)

	// Non-entry TLS reload (C-to-Go boundary): must emit uniform
	// @llvm.threadlocal.address.p0 with ZERO __llgo.tls.cold.* helper.
	entryFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "demo.CEntry",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoUnwind,
		Sig: lir.FuncSig{
			CallConv: lir.CCC,
			Params:   []lir.ParamSpec{{TypeID: i1T}},
			Results:  []lir.TypeID{ptrT},
		},
	})
	eb0 := entryFn.AddBlock()
	ebCold := entryFn.AddBlock()
	ebRet := entryFn.AddBlock()
	cond := entryFn.AddValue(eb0, lir.OpParam, i1T, 0, "cond")
	nilP := entryFn.AddValue(eb0, lir.OpConstNull, ptrT, 0, "")
	entryFn.SetBlock(eb0, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{ebCold, ebRet})
	tlsAddr := entryFn.AddValue(ebCold, lir.OpSymAddr, ptrT, 0, "runtime.gTLS")
	entryFn.SetBlock(ebCold, lir.BlockPlain, nil, []ssa.BlockID{ebRet})
	phi := entryFn.AddValue(ebRet, lir.OpPhi, ptrT, 0, "", nilP, tlsAddr)
	entryFn.SetBlock(ebRet, lir.BlockRet, []ssa.ValueID{phi}, nil)

	// Indirect Go call carrying swiftself.
	indFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "demo.IndirectCall",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoUnwind,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: ptrT}, tlsSpec},
		},
	})
	ib0 := indFn.AddBlock()
	ifp := indFn.AddValue(ib0, lir.OpParam, ptrT, 0, "fn")
	itls := indFn.AddValue(ib0, lir.OpParam, ptrT, 1, "tls")
	icall := indFn.AddValue(ib0, lir.OpCallIndirect, voidT, int64(lir.CCGo), "", ifp, itls)
	indFn.Value(icall).AddFlags(lir.FlagNoUnwind)
	indFn.SetCallSig(icall, lir.FuncSig{
		CallConv: lir.CCGo,
		Params:   []lir.ParamSpec{tlsSpec},
	})
	indFn.SetBlock(ib0, lir.BlockRet, nil, nil)

	if err := cgu.Verify(); err != nil {
		t.Fatalf("CGU.Verify: %v", err)
	}

	darwinSpec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve(darwin/arm64): %v", err)
	}
	ir, err := EmitIR(cgu, backend.Options{Target: darwinSpec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	for _, want := range []string{
		`declare i64 @"demo.Callee"(i64, ptr swiftself nonnull dereferenceable(64))`,
		`define i64 @"demo.HotBody"(i64 %p0, ptr swiftself nonnull dereferenceable(64) %p1)`,
		`call i64 @"demo.Callee"(i64 %p0, ptr swiftself nonnull dereferenceable(64) %p1)`,
		`call void (ptr) %p0(ptr swiftself nonnull dereferenceable(64) %p1)`,
		`call ptr @"llvm.threadlocal.address.p0"(ptr @"runtime.gTLS")`,
	} {
		if !strings.Contains(ir, want) {
			t.Fatalf("Darwin IR missing %q:\n%s", want, ir)
		}
	}
	if strings.Contains(ir, "__llgo.tls.cold.") {
		t.Fatalf("retired __llgo.tls.cold.* helper still emitted:\n%s", ir)
	}

	b, err := New(Config{})
	if err != nil || b.ClangPath() == "" {
		t.Skip("clang unavailable for -O2 asm verification")
	}

	for _, tc := range []struct {
		goos, goarch string
		triple       string
		wantReg      string
		forbid       []string
	}{
		{"darwin", "arm64", "arm64-apple-macosx", "x20", []string{"tlv_get_addr", "TLVPPAGE", "tpidrro_el0", "__llgo.tls.cold"}},
		{"linux", "amd64", "x86_64-unknown-linux-gnu", "%r13", []string{"__tls_get_addr", "%fs:", "%gs:", "__llgo.tls.cold"}},
		{"windows", "amd64", "x86_64-pc-windows-msvc", "%r13", []string{"%gs:", "__llgo.tls.cold"}},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve(%s/%s): %v", tc.goos, tc.goarch, err)
			}
			tIR, err := EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2})
			if err != nil {
				t.Fatalf("EmitIR(%s): %v", tc.triple, err)
			}
			cmd := exec.Command(b.ClangPath(), "-x", "ir", "-S", "-O2", "-target", tc.triple, "-", "-o", "-")
			cmd.Stdin = strings.NewReader(tIR)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("clang -S -O2 (%s) failed: %v\n%s", tc.triple, err, out)
			}
			asm := string(out)
			idx := strings.Index(asm, "demo.HotBody:")
			if idx < 0 {
				t.Fatalf("%s asm missing demo.HotBody:\n%s", tc.triple, asm)
			}
			body := asm[idx:]
			if end := strings.Index(body, "-- End function"); end > 0 {
				body = body[:end]
			}
			if !strings.Contains(body, tc.wantReg) {
				t.Fatalf("%s demo.HotBody missing swiftself register %s:\n%s", tc.triple, tc.wantReg, body)
			}
			for _, bad := range tc.forbid {
				if strings.Contains(body, bad) {
					t.Fatalf("%s demo.HotBody contains forbidden TLS sequence %q:\n%s", tc.triple, bad, body)
				}
			}
		})
	}
}

// TestSwiftSelfZeroSizedParamO0AArch64 guards against an upstream LLVM 23
// AArch64 GlobalISel (-O0) bug where a trailing swiftself parameter following a
// 0-byte struct ({}) is lowered to a GPR (x0..x7) instead of x20. Omitting
// 0-byte Go parameters from swiftself-bearing CCGo signatures keeps -O0 and -O2
// 100% ABI-identical on ARM64 and AMD64.
func TestSwiftSelfZeroSizedParamO0AArch64(t *testing.T) {
	cgu := lir.NewCGU("test_swiftself_zst", 8)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	zstT := cgu.AddStructType(0, 1, false)
	tlsSpec := lir.ParamSpec{
		TypeID:     ptrT,
		Attr:       lir.ParamSwiftSelf | lir.ParamNonNull,
		DerefBytes: 64,
	}

	cgu.AddFunc(lir.FuncSpec{
		Sym:     "demo.Sink",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoUnwind,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: ptrT}, tlsSpec},
			Results:  []lir.TypeID{i64T},
		},
	})

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "demo.EmptyRecvMethod",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoUnwind,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: zstT}, {TypeID: i64T}, tlsSpec},
			Results:  []lir.TypeID{i64T},
		},
	})
	b0 := fn.AddBlock()
	_ = fn.AddValue(b0, lir.OpParam, zstT, 0, "recv")
	_ = fn.AddValue(b0, lir.OpParam, i64T, 1, "x")
	ptls := fn.AddValue(b0, lir.OpParam, ptrT, 2, "tls")
	cid := fn.AddValue(b0, lir.OpCall, i64T, int64(lir.CCGo), "demo.Sink", ptls, ptls)
	fn.Value(cid).AddFlags(lir.FlagNoUnwind)
	fn.SetCallSig(cid, lir.FuncSig{
		CallConv: lir.CCGo,
		Params:   []lir.ParamSpec{{TypeID: ptrT}, tlsSpec},
		Results:  []lir.TypeID{i64T},
	})
	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{cid}, nil)

	if err := cgu.Verify(); err != nil {
		t.Fatalf("CGU.Verify: %v", err)
	}
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	ir, err := EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO0})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	wantDef := `define i64 @"demo.EmptyRecvMethod"(i64 %p1, ptr swiftself nonnull dereferenceable(64) %p2)`
	if !strings.Contains(ir, wantDef) {
		t.Fatalf("expected 0-byte param omitted from swiftself CCGo definition (%q):\n%s", wantDef, ir)
	}
	b, err := New(Config{})
	if err != nil || b.ClangPath() == "" {
		t.Skip("clang unavailable")
	}
	for _, opt := range []string{"-O0", "-O2"} {
		cmd := exec.Command(b.ClangPath(), "-x", "ir", "-S", opt, "-target", "arm64-apple-macosx", "-", "-o", "-")
		cmd.Stdin = strings.NewReader(ir)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("clang %s failed: %v\n%s", opt, err, out)
		}
		asm := string(out)
		idx := strings.Index(asm, "demo.EmptyRecvMethod:")
		if idx < 0 {
			t.Fatalf("%s missing demo.EmptyRecvMethod:\n%s", opt, asm)
		}
		body := asm[idx:]
		if end := strings.Index(body, "-- End function"); end > 0 {
			body = body[:end]
		}
		if !strings.Contains(body, "x20") || strings.Contains(body, "mov\tx20, x") {
			t.Fatalf("%s demo.EmptyRecvMethod clobbered or missed x20:\n%s", opt, body)
		}
	}
}

// TestSwiftSelfCallSigOverridesExternDeclArityMismatch guards against stamping
// swiftself onto the wrong argument when a package has a bodyless extern decl
// with fewer parameters (e.g. //go:linkname cmpstring(string, string) int -> 3
// params with swiftself) while an unpacked call site passes flattened args with
// a 5-param CallSig (ptr, i64, ptr, i64, ptr swiftself).
func TestSwiftSelfCallSigOverridesExternDeclArityMismatch(t *testing.T) {
	cgu := lir.NewCGU("test_swiftself_callsig_arity", 8)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	strT := cgu.AddStructType(16, 8, false, ptrT, i64T)
	tlsSpec := lir.ParamSpec{
		TypeID:     ptrT,
		Attr:       lir.ParamSwiftSelf | lir.ParamNonNull,
		DerefBytes: 64,
	}

	cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.cmpstring",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoUnwind,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: strT}, {TypeID: strT}, tlsSpec},
			Results:  []lir.TypeID{i64T},
		},
	})

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "demo.CompareString",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoUnwind,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: strT}, {TypeID: strT}, tlsSpec},
			Results:  []lir.TypeID{i64T},
		},
	})
	b0 := fn.AddBlock()
	p0 := fn.AddValue(b0, lir.OpParam, strT, 0, "a")
	p1 := fn.AddValue(b0, lir.OpParam, strT, 1, "b")
	p2 := fn.AddValue(b0, lir.OpParam, ptrT, 2, "tls")
	ap := fn.AddValue(b0, lir.OpSelectN, ptrT, 0, "", p0)
	al := fn.AddValue(b0, lir.OpSelectN, i64T, 1, "", p0)
	bp := fn.AddValue(b0, lir.OpSelectN, ptrT, 0, "", p1)
	bl := fn.AddValue(b0, lir.OpSelectN, i64T, 1, "", p1)
	cid := fn.AddValue(b0, lir.OpCall, i64T, int64(lir.CCGo), "runtime.cmpstring", ap, al, bp, bl, p2)
	fn.Value(cid).AddFlags(lir.FlagNoUnwind)
	fn.SetCallSig(cid, lir.FuncSig{
		CallConv: lir.CCGo,
		Params: []lir.ParamSpec{
			{TypeID: ptrT},
			{TypeID: i64T},
			{TypeID: ptrT},
			{TypeID: i64T},
			tlsSpec,
		},
		Results: []lir.TypeID{i64T},
	})
	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{cid}, nil)

	if err := cgu.Verify(); err != nil {
		t.Fatalf("CGU.Verify: %v", err)
	}
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	ir, err := EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO0})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	wantCall := `call i64 @"runtime.cmpstring"(ptr %v4, i64 %v5, ptr %v6, i64 %v7, ptr swiftself nonnull dereferenceable(64) %p2) nounwind`
	if !strings.Contains(ir, wantCall) {
		t.Fatalf("expected swiftself strictly on 5th arg %%p2 (%q):\n%s", wantCall, ir)
	}
}
