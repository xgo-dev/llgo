package preempt_test

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// TestPreemptLoopIRAndAsmGates verifies at GoIR, LIR, LLVM IR, and -O2 arm64 &
// x86_64 assembly levels that:
//  1. An unconditionally-suspending channel receive loop (`<-ch`) elides loop
//     preemption completely (0 rtPreemptFlag loads, 0 preemptCheck/preemptPoll).
//  2. A unit-stride counted loop with an external call emits a strided poll
//     (`& 1023`), so the hot loop header tests the 10-bit stride mask and skips
//     rtPreemptFlag loads on 1023 of 1024 iterations (never an un-strided
//     per-iteration flag load).
func TestPreemptLoopIRAndAsmGates(t *testing.T) {
	p := goir.NewPackage("example.com/preemptinst", 8, 8)
	i64T := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	chanT := p.AddChanType(i64T, 3)

	sinkSym := p.InternSymbol("example.com/preemptinst.slowSink")

	// 1. Unconditionally-suspending channel recv loop: 0 rtPreemptFlag loads.
	chanSig := p.AddFuncType([]goir.TypeID{chanT, i64T}, []goir.TypeID{i64T}, 0, false)
	fbCh := p.NewFuncBuilder("example.com/preemptinst.UncondChanLoop", chanSig)
	b0, bHdr, bBody, bExit := fbCh.AddBlock(), fbCh.AddBlock(), fbCh.AddBlock(), fbCh.AddBlock()
	m0 := fbCh.InitMem()
	chP, nP := fbCh.Param(0), fbCh.Param(1)
	c0 := fbCh.AddConstInt(b0, i64T, 0)
	c1 := fbCh.AddConstInt(b0, i64T, 1)
	fbCh.SetBlock(b0, goir.Plain(bHdr))
	mPhi := fbCh.AddPhi(bHdr, p.MemType(), m0)
	iPhi := fbCh.AddPhi(bHdr, i64T, c0)
	sPhi := fbCh.AddPhi(bHdr, i64T, c0)
	cond := fbCh.Block(bHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi, nP)
	fbCh.SetBlock(bHdr, goir.If(cond.ID(), bBody, bExit))
	rv, mRecv := fbCh.Block(bBody).AddMemOp(goir.OpChanRecv, mPhi, 0, 0, 0, []goir.TypeID{i64T}, chP)
	sNext := fbCh.Block(bBody).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, sPhi, rv[0].ID())
	iNext := fbCh.Block(bBody).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, iPhi, c1)
	fbCh.SetBlock(bBody, goir.Plain(bHdr,
		goir.PhiIncoming{Phi: mPhi, Value: mRecv.ID()},
		goir.PhiIncoming{Phi: iPhi, Value: iNext.ID()},
		goir.PhiIncoming{Phi: sPhi, Value: sNext.ID()},
	))
	fbCh.SetBlock(bExit, goir.Ret(sPhi))
	p.AddFunc(fbCh)

	// 2. Unit-stride counted loop calling an external helper: strided `& 1023` poll.
	callSig := p.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, 0, false)
	fbCall := p.NewFuncBuilder("example.com/preemptinst.CountedCallLoop", callSig)
	cb0, cbHdr, cbBody, cbExit := fbCall.AddBlock(), fbCall.AddBlock(), fbCall.AddBlock(), fbCall.AddBlock()
	cm0 := fbCall.InitMem()
	cn := fbCall.Param(0)
	cc0 := fbCall.AddConstInt(cb0, i64T, 0)
	cc1 := fbCall.AddConstInt(cb0, i64T, 1)
	fbCall.SetBlock(cb0, goir.Plain(cbHdr))
	cmPhi := fbCall.AddPhi(cbHdr, p.MemType(), cm0)
	ciPhi := fbCall.AddPhi(cbHdr, i64T, cc0)
	csPhi := fbCall.AddPhi(cbHdr, i64T, cc0)
	ccond := fbCall.Block(cbHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, ciPhi, cn)
	fbCall.SetBlock(cbHdr, goir.If(ccond.ID(), cbBody, cbExit))
	cres, cmCall := fbCall.AddCall(cbBody, cmPhi, sinkSym, []goir.TypeID{i64T}, ciPhi)
	csNext := fbCall.Block(cbBody).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, csPhi, cres[0])
	ciNext := fbCall.Block(cbBody).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, ciPhi, cc1)
	fbCall.SetBlock(cbBody, goir.Plain(cbHdr,
		goir.PhiIncoming{Phi: cmPhi, Value: cmCall},
		goir.PhiIncoming{Phi: ciPhi, Value: ciNext.ID()},
		goir.PhiIncoming{Phi: csPhi, Value: csNext.ID()},
	))
	fbCall.SetBlock(cbExit, goir.Ret(csPhi))
	p.AddFunc(fbCall)

	p.SetSummary(goir.ComputeSummary(p))
	p.Freeze()

	facts := buildActiveLoopPreemptFacts(p)
	work := p.Derive()
	if err := opt.RunOn(work, facts, opt.Options{CheckIR: true}); err != nil {
		t.Fatalf("opt.RunOn: %v", err)
	}
	if got := countPreemptChecks(work.Func("example.com/preemptinst.UncondChanLoop")); got != 0 {
		t.Fatalf("UncondChanLoop: got %d OpPreemptCheck, want 0", got)
	}
	if got := countPreemptChecks(work.Func("example.com/preemptinst.CountedCallLoop")); got != 1 {
		t.Fatalf("CountedCallLoop: got %d OpPreemptCheck, want 1", got)
	}

	if err := coro.LowerInto(work, facts, coro.Options{Mode: coro.ModeStackless}); err != nil {
		t.Fatalf("coro.LowerInto: %v", err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}

	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()

	reARM64Stride := regexp.MustCompile(`(?i)\b(tst|ands?|lsl|ubfx)\b.*(#0x3ff|#1023|#54|#0,\s*#10)`)
	reAMD64Stride := regexp.MustCompile(`(?i)\b(shlq?\s+\$54|(?:test|and)[lqwb]?\s+\$(1023|0x3ff))\b`)

	for _, tc := range []struct {
		goos, goarch string
		triple       string
		strideRE     *regexp.Regexp
	}{
		{"darwin", "arm64", "arm64-apple-macosx", reARM64Stride},
		{"linux", "amd64", "x86_64-unknown-linux-gnu", reAMD64Stride},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve(%s/%s): %v", tc.goos, tc.goarch, err)
			}
			cgu, err := lower.Run(work, facts, lower.Options{
				Target: spec,
				GCCaps: gc.ProfilePrecise.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			verifyPreemptLIR(t, cgu)

			out, err := be.CompileCGU(cgu, backend.Options{
				Target: spec, OptLevel: backend.OptO2, EmitIR: true,
			})
			if err != nil {
				t.Fatalf("CompileCGU: %v", err)
			}

			chanIR := llvm.ExtractFuncIR(out.IR, "example.com/preemptinst.UncondChanLoop")
			if chanIR == "" {
				t.Fatal("missing UncondChanLoop LLVM IR")
			}
			if strings.Contains(chanIR, "rtPreemptFlag") || strings.Contains(chanIR, "preemptCheck") || strings.Contains(chanIR, "preemptPoll") {
				t.Fatalf("UncondChanLoop LLVM IR must not reference rtPreemptFlag or preemptCheck/Poll:\n%s", chanIR)
			}

			callIR := llvm.ExtractFuncIR(out.IR, "example.com/preemptinst.CountedCallLoop")
			if callIR == "" {
				t.Fatal("missing CountedCallLoop LLVM IR")
			}
			verifyStridedPreemptIR(t, callIR)

			if !be.SupportsIR21Clang() {
				t.Skipf("skipping -O2 asm check for %s (clang=%q ver=%q major=%d; requires non-Apple LLVM >= 21)",
					tc.triple, be.ClangPath(), be.ClangVersion(), be.ClangMajorVersion())
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			asm, stderr, err := be.CompileIRToAsm(ctx, out.IR, backend.Options{Target: spec, OptLevel: backend.OptO2})
			if err != nil {
				if strings.Contains(stderr, "unable to create target") || strings.Contains(stderr, "unknown target") {
					t.Skipf("clang lacks cross-target %s", tc.triple)
				}
				t.Fatalf("clang -O2 -S (%s) failed: %v\n%s", tc.triple, err, stderr)
			}

			chanAsm := extractAsmSection(asm, "example.com/preemptinst.UncondChanLoop", tc.goos == "darwin")
			if chanAsm == "" {
				t.Fatalf("missing UncondChanLoop %s asm", tc.triple)
			}
			if strings.Contains(chanAsm, "rtPreemptFlag") || strings.Contains(chanAsm, "preemptCheck") || strings.Contains(chanAsm, "preemptPoll") {
				t.Fatalf("UncondChanLoop %s asm must emit 0 rtPreemptFlag loads:\n%s", tc.triple, chanAsm)
			}

			callAsm := extractAsmSection(asm, "example.com/preemptinst.CountedCallLoop", tc.goos == "darwin")
			if callAsm == "" {
				t.Fatalf("missing CountedCallLoop %s asm", tc.triple)
			}
			hdrBlk, loopBlks := extractInnerLoopBlocks(callAsm)
			if hdrBlk == "" {
				t.Fatalf("CountedCallLoop %s asm missing inner loop header:\n%s", tc.triple, callAsm)
			}
			if strings.Contains(hdrBlk, "rtPreemptFlag") || strings.Contains(hdrBlk, "preemptCheck") || strings.Contains(hdrBlk, "preemptPoll") {
				t.Fatalf("CountedCallLoop %s loop header must not load rtPreemptFlag or call preemptCheck directly:\n%s", tc.triple, hdrBlk)
			}
			strideBlk := ""
			for _, blk := range loopBlks {
				if tc.strideRE.MatchString(blk) {
					strideBlk = blk
					break
				}
			}
			if strideBlk == "" {
				t.Fatalf("CountedCallLoop %s inner loop missing strided 1024-iter test:\n%s", tc.triple, strings.Join(loopBlks, "\n---\n"))
			}
			if strings.Contains(strideBlk, "rtPreemptFlag") || strings.Contains(strideBlk, "preemptCheck") || strings.Contains(strideBlk, "preemptPoll") {
				t.Fatalf("CountedCallLoop %s strided loop block must not load rtPreemptFlag or call preemptCheck directly:\n%s", tc.triple, strideBlk)
			}
			if !strings.Contains(callAsm, "rtPreemptFlag") || !strings.Contains(callAsm, "preemptCheck") {
				t.Fatalf("CountedCallLoop %s asm missing cold rtPreemptFlag / preemptCheck block:\n%s", tc.triple, callAsm)
			}
		})
	}
}

func verifyPreemptLIR(t *testing.T, cgu *lir.CGU) {
	t.Helper()
	chanFn := cgu.Func("example.com/preemptinst.UncondChanLoop")
	if chanFn == nil {
		t.Fatal("missing UncondChanLoop in LIR")
	}
	for bi := range chanFn.NumBlocks() {
		blk := chanFn.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.AuxSym == "runtime.rtPreemptFlag" || v.AuxSym == "runtime.preemptCheck" || v.AuxSym == "runtime.preemptPoll" {
				t.Fatalf("UncondChanLoop LIR must not reference %s", v.AuxSym)
			}
		}
	}

	callFn := cgu.Func("example.com/preemptinst.CountedCallLoop")
	if callFn == nil {
		t.Fatal("missing CountedCallLoop in LIR")
	}
	var sawAnd1023, sawFlagLoad, sawCheckCall bool
	for bi := range callFn.NumBlocks() {
		blk := callFn.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpAnd && v.NumArgs() == 2 {
				if v.Arg(1).Op == lir.OpConstInt && v.Arg(1).AuxInt == 1023 {
					sawAnd1023 = true
				}
			}
			if v.Op == lir.OpAtomicLoad && lir.AtomicOrdering(v.AuxInt) == lir.OrderMonotonic &&
				v.NumArgs() > 0 && v.Arg(0).Op == lir.OpSymAddr && v.Arg(0).AuxSym == "runtime.rtPreemptFlag" {
				sawFlagLoad = true
			}
			if v.Op == lir.OpCall && v.AuxSym == "runtime.preemptCheck" {
				sawCheckCall = true
			}
		}
	}
	if !sawAnd1023 || !sawFlagLoad || !sawCheckCall {
		t.Fatalf("CountedCallLoop LIR missing strided poll ops (and1023=%v flagLoad=%v checkCall=%v)", sawAnd1023, sawFlagLoad, sawCheckCall)
	}
}

var (
	reIRAnd1023     = regexp.MustCompile(`(%[A-Za-z0-9_.]+)\s*=\s*and i64\s+%[A-Za-z0-9_.]+,\s*1023\b`)
	reIRCmpZero     = regexp.MustCompile(`(%[A-Za-z0-9_.]+)\s*=\s*icmp (eq|ne) i64\s+(%[A-Za-z0-9_.]+),\s*0\b`)
	reIRExpect      = regexp.MustCompile(`(%[A-Za-z0-9_.]+)\s*=\s*call i1 @"?llvm\.expect\.i1"?\(i1\s+(%[A-Za-z0-9_.]+),`)
	reIRCondBr      = regexp.MustCompile(`br i1\s+(%[A-Za-z0-9_.]+),\s*label\s+%([A-Za-z0-9_.]+),\s*label\s+%([A-Za-z0-9_.]+)`)
	reIRUncondBr    = regexp.MustCompile(`br label\s+%([A-Za-z0-9_.]+)`)
	reIRLabelTarget = regexp.MustCompile(`\blabel\s+%([A-Za-z0-9_.]+)`)
	reIRFlagLoad    = regexp.MustCompile(`(%[A-Za-z0-9_.]+)\s*=\s*load atomic i32,.*rtPreemptFlag`)
	reIRFlagCmp     = regexp.MustCompile(`(%[A-Za-z0-9_.]+)\s*=\s*icmp (ne|eq) i32\s+(%[A-Za-z0-9_.]+),\s*0\b`)
)

// verifyStridedPreemptIR structurally verifies the loop-header SSA+CFG chain
// in LLVM IR: inside a CFG loop header, `%mask = and i64 %iv, 1023` ->
// `icmp eq/ne i64 %mask, 0` -> optional `llvm.expect.i1` -> `br i1` into a
// cold flag block executing `load atomic i32 ... rtPreemptFlag`, whose
// non-zero branch successor calls `runtime.preemptCheck`.
func verifyStridedPreemptIR(t *testing.T, fnIR string) {
	t.Helper()
	blocks := make(map[string][]string)
	var order []string
	cur := "entry"
	order = append(order, cur)
	for _, line := range strings.Split(fnIR, "\n") {
		tr := strings.TrimSpace(line)
		if strings.HasPrefix(tr, "define ") || tr == "}" || tr == "" || strings.HasPrefix(tr, ";") {
			continue
		}
		if idx := strings.IndexByte(tr, ':'); idx > 0 && !strings.ContainsAny(tr[:idx], " \t=") {
			cur = tr[:idx]
			order = append(order, cur)
			continue
		}
		blocks[cur] = append(blocks[cur], tr)
	}

	// Build block CFG successors (including br and single/multi-line switch
	// terminators) and locate loop headers (blocks reachable from entry that
	// can reach themselves via a non-trivial CFG cycle).
	succs := make(map[string][]string, len(order))
	for _, b := range order {
		inSwitch := false
		for _, l := range blocks[b] {
			code := l
			if idx := strings.IndexByte(code, ';'); idx >= 0 {
				code = code[:idx]
			}
			if inSwitch || strings.HasPrefix(code, "switch ") {
				for _, m := range reIRLabelTarget.FindAllStringSubmatch(code, -1) {
					succs[b] = append(succs[b], m[1])
				}
				inSwitch = !strings.Contains(code, "]")
				continue
			}
			if m := reIRCondBr.FindStringSubmatch(code); m != nil {
				succs[b] = append(succs[b], m[2], m[3])
			} else if m := reIRUncondBr.FindStringSubmatch(code); m != nil {
				succs[b] = append(succs[b], m[1])
			}
		}
	}
	canReach := func(src, dst string) bool {
		seen := map[string]bool{}
		queue := append([]string(nil), succs[src]...)
		for head := 0; head < len(queue); head++ {
			u := queue[head]
			if u == dst {
				return true
			}
			if seen[u] {
				continue
			}
			seen[u] = true
			queue = append(queue, succs[u]...)
		}
		return false
	}

	// Only accept the strided poll chain inside an actual CFG loop header.
	for _, bname := range order {
		if bname == "entry" || !canReach("entry", bname) || !canReach(bname, bname) {
			continue
		}
		lines := blocks[bname]
		maskVar := ""
		cmpPred, brVar := "", ""
		trueBlk, falseBlk := "", ""
		for _, l := range lines {
			if strings.Contains(l, "rtPreemptFlag") {
				t.Fatalf("loop header %s references rtPreemptFlag directly instead of behind stride check:\n%s", bname, strings.Join(lines, "\n"))
			}
			if m := reIRAnd1023.FindStringSubmatch(l); m != nil {
				maskVar = m[1]
				continue
			}
			if maskVar != "" {
				if m := reIRCmpZero.FindStringSubmatch(l); m != nil && m[3] == maskVar {
					cmpPred, brVar = m[2], m[1]
					continue
				}
			}
			if brVar != "" {
				if m := reIRExpect.FindStringSubmatch(l); m != nil && m[2] == brVar {
					brVar = m[1]
					continue
				}
				if m := reIRCondBr.FindStringSubmatch(l); m != nil && m[1] == brVar {
					trueBlk, falseBlk = m[2], m[3]
				}
			}
		}
		if trueBlk == "" {
			continue
		}
		flagBlk := trueBlk
		if cmpPred == "ne" {
			flagBlk = falseBlk
		}
		if flagBlk == bname {
			t.Fatalf("loop header %s branches back to itself instead of cold flag block", bname)
		}
		// Verify flagBlk loads rtPreemptFlag and branches to a block calling runtime.preemptCheck.
		flagLines := blocks[flagBlk]
		flagVal, flagPred, flagBr := "", "", ""
		fTrue, fFalse := "", ""
		for _, l := range flagLines {
			if m := reIRFlagLoad.FindStringSubmatch(l); m != nil {
				flagVal = m[1]
				continue
			}
			if flagVal != "" {
				if m := reIRFlagCmp.FindStringSubmatch(l); m != nil && m[3] == flagVal {
					flagPred, flagBr = m[2], m[1]
					continue
				}
			}
			if flagBr != "" {
				if m := reIRExpect.FindStringSubmatch(l); m != nil && m[2] == flagBr {
					flagBr = m[1]
					continue
				}
				if m := reIRCondBr.FindStringSubmatch(l); m != nil && m[1] == flagBr {
					fTrue, fFalse = m[2], m[3]
				}
			}
		}
		if flagVal == "" || fTrue == "" {
			t.Fatalf("stride target block %s missing atomic rtPreemptFlag load -> branch:\n%s", flagBlk, strings.Join(flagLines, "\n"))
		}
		preemptBlk := fTrue
		if flagPred == "eq" {
			preemptBlk = fFalse
		}
		preemptBody := strings.Join(blocks[preemptBlk], "\n")
		if !strings.Contains(preemptBody, "runtime.preemptCheck") {
			t.Fatalf("cold preempt block %s missing runtime.preemptCheck call:\n%s", preemptBlk, preemptBody)
		}
		return
	}
	t.Fatalf("CountedCallLoop LLVM IR missing loop-header `and i64 ..., 1023 -> icmp eq/ne 0 -> br -> load atomic rtPreemptFlag -> runtime.preemptCheck` chain:\n%s", fnIR)
}

func extractAsmSection(asm, sym string, darwin bool) string {
	want, alt := `"`+sym+`":`, sym+":"
	endMark := "# -- End function"
	if darwin {
		want, alt = `"_`+sym+`":`, "_"+sym+":"
		endMark = "; -- End function"
	}
	lines := strings.Split(asm, "\n")
	start := -1
	for i, l := range lines {
		tr := strings.TrimSpace(l)
		if strings.HasPrefix(tr, want) || strings.HasPrefix(tr, alt) {
			start = i
			break
		}
	}
	if start < 0 {
		return ""
	}
	var b strings.Builder
	for i := start; i < len(lines); i++ {
		b.WriteString(lines[i])
		b.WriteByte('\n')
		if i > start && strings.HasPrefix(strings.TrimSpace(lines[i]), endMark) {
			break
		}
	}
	return b.String()
}

func extractInnerLoopBlocks(fnAsm string) (string, []string) {
	lines := strings.Split(fnAsm, "\n")
	isBlockStart := func(tr string) bool {
		return strings.HasPrefix(tr, "LBB") || strings.HasPrefix(tr, ".LBB") ||
			strings.HasPrefix(tr, "; %bb.") || strings.HasPrefix(tr, "# %bb.")
	}
	collectBlock := func(start int) (string, int) {
		var b strings.Builder
		i := start + 1
		for ; i < len(lines); i++ {
			tr := strings.TrimSpace(lines[i])
			if isBlockStart(tr) {
				break
			}
			b.WriteString(lines[i])
			b.WriteByte('\n')
		}
		return b.String(), i
	}
	hdrIdx := -1
	for i, l := range lines {
		if strings.Contains(l, "=>This Inner Loop Header:") {
			hdrIdx = i
			break
		}
	}
	if hdrIdx < 0 {
		return "", nil
	}
	hdrBlk, next := collectBlock(hdrIdx)
	blocks := []string{hdrBlk}
	for i := next; i < len(lines); i++ {
		if strings.Contains(lines[i], "in Loop: Header=") && strings.Contains(lines[i], "Depth=1") {
			blk, end := collectBlock(i)
			blocks = append(blocks, blk)
			i = end - 1
		}
	}
	return hdrBlk, blocks
}

func TestVerifyStridedPreemptIRSwitchInLoop(t *testing.T) {
	ir := strings.Join([]string{
		`define i64 @switchLoop(i64 %n) {`,
		`entry:`,
		`  br label %hdr`,
		`hdr:`,
		`  %iv = phi i64 [ 0, %entry ], [ %next, %body ]`,
		`  %mask = and i64 %iv, 1023`,
		`  %z = icmp eq i64 %mask, 0`,
		`  br i1 %z, label %flag, label %body`,
		`flag:`,
		`  %f = load atomic i32, ptr @runtime.rtPreemptFlag monotonic, align 4`,
		`  %nz = icmp ne i32 %f, 0`,
		`  br i1 %nz, label %preempt, label %body`,
		`preempt:`,
		`  call void @runtime.preemptCheck()`,
		`  br label %body`,
		`body:`,
		`  %next = add i64 %iv, 1`,
		`  switch i64 %next, label %hdr [`,
		`    i64 0, label %exit`,
		`  ]`,
		`exit:`,
		`  ret i64 %next`,
		`}`,
	}, "\n")
	verifyStridedPreemptIR(t, ir)
}
