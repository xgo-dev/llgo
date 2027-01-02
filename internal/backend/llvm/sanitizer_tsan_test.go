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
	for _, attr := range []string{`"no-builtin-memset"`, `"no-builtin-memcpy"`, `"no-builtin-memmove"`, `"no-builtin-bzero"`} {
		if got := funcAttrGroup("example.com/pkg.uninstrumented"); !strings.Contains(got, attr) {
			t.Fatalf("AttrNoRace func missing %s under -race: attrs=%q\n%s", attr, got, ir)
		}
		if got := funcAttrGroup("example.com/pkg.instrumented"); strings.Contains(got, attr) {
			t.Fatalf("instrumented func unexpectedly carries %s: attrs=%q\n%s", attr, got, ir)
		}
	}
}

func TestLLVMTSanAttrNoRaceAvoidsLibcMemIntrinsics(t *testing.T) {
	spec, err := target.Resolve("linux", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	cgu := lir.NewCGU("noracemem.mod", 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)

	addMemFunc := func(sym string, attr lir.FuncAttr) {
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:  sym,
			Attr: attr,
			Sig: lir.FuncSig{
				CallConv: lir.CCGo,
				Params: []lir.ParamSpec{
					{TypeID: ptrT},
					{TypeID: ptrT},
					{TypeID: i64T},
				},
			},
		})
		b0 := fn.AddBlock()
		dst := fn.AddValue(b0, lir.OpParam, ptrT, 0, "")
		src := fn.AddValue(b0, lir.OpParam, ptrT, 1, "")
		dynN := fn.AddValue(b0, lir.OpParam, i64T, 2, "")
		c256 := fn.AddValue(b0, lir.OpConstInt, i64T, 256, "")
		zero8 := fn.AddValue(b0, lir.OpConstInt, i8T, 0, "")
		// Constant-length memset & memcpy (e.g. signal handler stack array zeroing).
		fn.AddValue(b0, lir.OpMemset, voidT, 8, "", dst, zero8, c256)
		fn.AddValue(b0, lir.OpMemcpy, voidT, 8, "", dst, src, c256)
		// Dynamic-length memset/memcpy and memmove.
		fn.AddValue(b0, lir.OpMemset, voidT, 1, "", dst, zero8, dynN)
		fn.AddValue(b0, lir.OpMemcpy, voidT, 1, "", dst, src, dynN)
		fn.AddValue(b0, lir.OpMemmove, voidT, 1, "", dst, src, dynN)
		fn.SetBlock(b0, lir.BlockRet, nil, nil)
	}

	addMemFunc("example.com/pkg.normalMem", 0)
	addMemFunc("example.com/pkg.noRaceMem", lir.AttrNoRace)

	ir, err := EmitIR(cgu, backend.Options{Target: spec, EmitIR: true, Race: true})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}

	extractBody := func(sym string) string {
		marker := `define void @"` + sym + `"`
		idx := strings.Index(ir, marker)
		if idx < 0 {
			t.Fatalf("missing define for %s in IR:\n%s", sym, ir)
		}
		end := strings.Index(ir[idx:], "\n}\n")
		if end < 0 {
			t.Fatalf("unterminated define for %s", sym)
		}
		return ir[idx : idx+end+3]
	}

	noRaceBody := extractBody("example.com/pkg.noRaceMem")
	for _, want := range []string{
		`call void @"llvm.memset.inline.p0.i64"(ptr align 8 %p0, i8 0, i64 256, i1 true)`,
		`call void @"llvm.memcpy.inline.p0.p0.i64"(ptr align 8 %p0, ptr align 8 %p1, i64 256, i1 true)`,
		`call void @__llgo_norace_memset_i64(ptr %p0, i8 0, i64 %p2)`,
		`call void @__llgo_norace_memcpy_i64(ptr %p0, ptr %p1, i64 %p2)`,
		`call void @__llgo_norace_memmove_i64(ptr %p0, ptr %p1, i64 %p2)`,
	} {
		if !strings.Contains(noRaceBody, want) {
			t.Fatalf("AttrNoRace body missing %q:\n%s", want, noRaceBody)
		}
	}
	for _, forbid := range []string{
		`@"llvm.memset.p0.`,
		`@"llvm.memcpy.p0.`,
		`@"llvm.memmove.p0.`,
	} {
		if strings.Contains(noRaceBody, forbid) {
			t.Fatalf("AttrNoRace body unexpectedly emitted libc-lowerable intrinsic %q:\n%s", forbid, noRaceBody)
		}
	}

	// Verify inline intrinsic declarations mark both length and volatile as immarg,
	// and verify out-of-line __llgo_norace_* helpers are noinline + disable_sanitizer_instrumentation.
	for _, wantDecl := range []string{
		`declare void @"llvm.memset.inline.p0.i64"(ptr, i8, i64 immarg, i1 immarg)`,
		`declare void @"llvm.memcpy.inline.p0.p0.i64"(ptr, ptr, i64 immarg, i1 immarg)`,
		`define internal void @__llgo_norace_memset_i64(ptr %dst, i8 %val, i64 %n)`,
		`define internal void @__llgo_norace_memcpy_i64(ptr %dst, ptr %src, i64 %n)`,
		`define internal void @__llgo_norace_memmove_i64(ptr %dst, ptr %src, i64 %n)`,
		`noinline nounwind uwtable(sync) disable_sanitizer_instrumentation "no-builtin-memset"`,
	} {
		if !strings.Contains(ir, wantDecl) {
			t.Fatalf("IR missing expected declaration/helper %q:\n%s", wantDecl, ir)
		}
	}

	// Normal instrumented functions stay unchanged and keep standard intrinsics.
	normalBody := extractBody("example.com/pkg.normalMem")
	for _, want := range []string{
		`call void @"llvm.memset.p0.i64"(ptr align 8 %p0, i8 0, i64 256, i1 false)`,
		`call void @"llvm.memcpy.p0.p0.i64"(ptr align 8 %p0, ptr align 8 %p1, i64 256, i1 false)`,
		`call void @"llvm.memmove.p0.p0.i64"(ptr align 1 %p0, ptr align 1 %p1, i64 %p2, i1 false)`,
	} {
		if !strings.Contains(normalBody, want) {
			t.Fatalf("instrumented normalMem body missing %q:\n%s", want, normalBody)
		}
	}
}

func TestLLVMTSanAttrNoRaceCABIMemInlineLimit(t *testing.T) {
	spec, err := target.Resolve("linux", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	cgu := lir.NewCGU("noracecabi.mod", 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)

	// 12-byte coerced struct ({i64, i32}) exercises emitCABIMemsetZero (<= limit).
	coercedT := cgu.AddStructType(16, 8, false, i64T, i32T)
	// 64-byte indirect struct exercises emitCABIMemcpy (<= noRaceMemInlineLimit).
	smallByValT := cgu.AddArrayType(i64T, 8)
	// 4160-byte indirect struct exercises emitCABIMemcpy (> noRaceMemInlineLimit).
	largeByValT := cgu.AddArrayType(i64T, 520)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:  "example.com/pkg.noRaceCABI",
		Attr: lir.AttrNoRace,
		Sig: lir.FuncSig{
			CallConv: lir.CCC,
			Params: []lir.ParamSpec{
				{TypeID: ptrT},
				{TypeID: ptrT},
				{TypeID: coercedT},
			},
			Results: []lir.TypeID{coercedT},
		},
	})
	b0 := fn.AddBlock()
	smallPtr := fn.AddValue(b0, lir.OpParam, ptrT, 0, "")
	largePtr := fn.AddValue(b0, lir.OpParam, ptrT, 1, "")
	coercedVal := fn.AddValue(b0, lir.OpParam, coercedT, 2, "")

	smallCall := fn.AddValue(b0, lir.OpCall, voidT, int64(lir.CCC), "c_take_small", smallPtr)
	fn.SetCallSig(smallCall, lir.FuncSig{
		CallConv: lir.CCC,
		Params: []lir.ParamSpec{{
			TypeID:      ptrT,
			LogicalType: smallByValT,
			Attr:        lir.ParamByVal,
			ByValSize:   64,
		}},
	})
	largeCall := fn.AddValue(b0, lir.OpCall, voidT, int64(lir.CCC), "c_take_large", largePtr)
	fn.SetCallSig(largeCall, lir.FuncSig{
		CallConv: lir.CCC,
		Params: []lir.ParamSpec{{
			TypeID:      ptrT,
			LogicalType: largeByValT,
			Attr:        lir.ParamByVal,
			ByValSize:   4160,
		}},
	})
	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{coercedVal}, nil)

	ir, err := EmitIR(cgu, backend.Options{Target: spec, EmitIR: true, Race: true})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	idx := strings.Index(ir, `define [2 x i64] @"example.com/pkg.noRaceCABI"`)
	if idx < 0 {
		t.Fatalf("missing noRaceCABI define in IR:\n%s", ir)
	}
	end := strings.Index(ir[idx:], "\n}\n")
	body := ir[idx : idx+end+3]

	for _, want := range []string{
		`call void @"llvm.memcpy.inline.p0.p0.i64"(ptr align 8 %cabi.call.`,
		`i64 64, i1 true)`,
		`call void @__llgo_norace_memcpy_i64(ptr %cabi.call.`,
		`, i64 4160)`,
		`call void @"llvm.memset.inline.p0.i64"(ptr align 8 %cabi.ret, i8 0, i64 16, i1 true)`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("noRaceCABI body missing %q:\n%s", want, body)
		}
	}
	for _, forbid := range []string{`@"llvm.memcpy.p0.p0.`, `@"llvm.memset.p0.`} {
		if strings.Contains(body, forbid) {
			t.Fatalf("noRaceCABI body unexpectedly emitted libc-lowerable intrinsic %q:\n%s", forbid, body)
		}
	}
	if !strings.Contains(ir, `define internal void @__llgo_norace_memcpy_i64(ptr %dst, ptr %src, i64 %n)`) {
		t.Fatalf("IR missing @__llgo_norace_memcpy_i64 helper:\n%s", ir)
	}

	// Directly verify emitCABIMemsetZero gates > noRaceMemInlineLimit through
	// @__llgo_norace_memset_i64 while keeping <= noRaceMemInlineLimit inline.
	rt, err := resolveTarget(spec, 8)
	if err != nil {
		t.Fatal(err)
	}
	em := &emitter{
		cgu:         cgu,
		opts:        backend.Options{Target: spec, Race: true},
		rt:          rt,
		autoFuncs:   make(map[string]*autoFuncDecl),
		attrGroupID: make(map[string]int),
	}
	fs := &funcState{fn: fn}
	em.emitCABIMemsetZero(fs, "%small_dst", 32, 8)
	em.emitCABIMemsetZero(fs, "%large_dst", noRaceMemInlineLimit+64, 8)
	em.emitNoRaceMemHelpers()
	gotMemset := em.out.String()
	for _, want := range []string{
		`call void @"llvm.memset.inline.p0.i64"(ptr align 8 %small_dst, i8 0, i64 32, i1 true)`,
		`call void @__llgo_norace_memset_i64(ptr %large_dst, i8 0, i64 4160)`,
		`define internal void @__llgo_norace_memset_i64(ptr %dst, i8 %val, i64 %n)`,
	} {
		if !strings.Contains(gotMemset, want) {
			t.Fatalf("emitCABIMemsetZero output missing %q:\n%s", want, gotMemset)
		}
	}
}
