package preempt_test

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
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

	clangOK := be.ClangPath() != "" &&
		!strings.Contains(strings.ToLower(be.ClangVersion()), "apple clang") &&
		(be.ClangMajorVersion() == 0 || be.ClangMajorVersion() >= 21)

	for _, tc := range []struct {
		goos, goarch string
		triple       string
		stridePats   []string
	}{
		// LLVM lowers `(iv & 1023) == 0` to `tst reg, #0x3ff` on arm64 and
		// `shlq $54, reg` or `testl $1023, reg` on x86_64.
		{"darwin", "arm64", "arm64-apple-macosx", []string{"#0x3ff", "#1023"}},
		{"linux", "amd64", "x86_64-unknown-linux-gnu", []string{"shlq\t$54", "$1023", "$0x3ff"}},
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
			out, err := be.CompileCGU(cgu, backend.Options{
				Target: spec, OptLevel: backend.OptO2, EmitIR: true,
			})
			if err != nil {
				t.Fatalf("CompileCGU: %v", err)
			}

			chanIR := extractLLVMFuncIR(out.IR, "example.com/preemptinst.UncondChanLoop")
			if chanIR == "" {
				t.Fatal("missing UncondChanLoop LLVM IR")
			}
			if strings.Contains(chanIR, "rtPreemptFlag") || strings.Contains(chanIR, "preemptCheck") || strings.Contains(chanIR, "preemptPoll") {
				t.Fatalf("UncondChanLoop LLVM IR must not reference rtPreemptFlag or preemptCheck/Poll:\n%s", chanIR)
			}

			callIR := extractLLVMFuncIR(out.IR, "example.com/preemptinst.CountedCallLoop")
			if callIR == "" {
				t.Fatal("missing CountedCallLoop LLVM IR")
			}
			maskIdx := strings.Index(callIR, "and i64")
			flagIdx := strings.Index(callIR, "rtPreemptFlag")
			if maskIdx < 0 || !strings.Contains(callIR, ", 1023") {
				t.Fatalf("CountedCallLoop LLVM IR missing strided `& 1023` mask:\n%s", callIR)
			}
			if flagIdx < 0 || maskIdx > flagIdx {
				t.Fatalf("CountedCallLoop LLVM IR must guard rtPreemptFlag load behind `& 1023` check:\n%s", callIR)
			}

			if !clangOK {
				t.Skipf("skipping -O2 asm check for %s (requires LLVM >= 21 clang)", tc.triple)
			}
			cmd := exec.Command(be.ClangPath(), "-x", "ir", "-O2", "-S", "-target", tc.triple, "-Wno-override-module", "-o", "-", "-")
			cmd.Stdin = strings.NewReader(out.IR)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				if strings.Contains(stderr.String(), "unable to create target") || strings.Contains(stderr.String(), "unknown target") {
					t.Skipf("clang lacks cross-target %s", tc.triple)
				}
				t.Fatalf("clang -O2 -S (%s) failed: %v\n%s", tc.triple, err, stderr.String())
			}
			asm := stdout.String()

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
			hdrBlk := extractInnerLoopHeaderBlock(callAsm)
			if hdrBlk == "" {
				t.Fatalf("CountedCallLoop %s asm missing inner loop header:\n%s", tc.triple, callAsm)
			}
			matchedStride := false
			for _, pat := range tc.stridePats {
				if strings.Contains(hdrBlk, pat) {
					matchedStride = true
					break
				}
			}
			if !matchedStride {
				t.Fatalf("CountedCallLoop %s loop header missing strided 1024-iter mask (%v):\n%s", tc.triple, tc.stridePats, hdrBlk)
			}
			if strings.Contains(hdrBlk, "rtPreemptFlag") || strings.Contains(hdrBlk, "preemptCheck") || strings.Contains(hdrBlk, "preemptPoll") {
				t.Fatalf("CountedCallLoop %s loop header must not load rtPreemptFlag or call preemptCheck directly (must be gated behind stride branch):\n%s", tc.triple, hdrBlk)
			}
			if !strings.Contains(callAsm, "rtPreemptFlag") || !strings.Contains(callAsm, "preemptCheck") {
				t.Fatalf("CountedCallLoop %s asm missing cold rtPreemptFlag / preemptCheck block:\n%s", tc.triple, callAsm)
			}
		})
	}
}

func extractLLVMFuncIR(ir, sym string) string {
	quoted, plain := `@"`+sym+`"(`, `@`+sym+`(`
	for pos := 0; ; {
		i := strings.Index(ir[pos:], "define ")
		if i < 0 {
			return ""
		}
		start := pos + i
		lineEnd := strings.IndexByte(ir[start:], '\n')
		if lineEnd < 0 {
			return ""
		}
		hdr := ir[start : start+lineEnd]
		if strings.Contains(hdr, quoted) || strings.Contains(hdr, plain) {
			if end := strings.Index(ir[start:], "\n}\n"); end >= 0 {
				return ir[start : start+end+3]
			}
			return ir[start:]
		}
		pos = start + lineEnd + 1
	}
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

func extractInnerLoopHeaderBlock(fnAsm string) string {
	lines := strings.Split(fnAsm, "\n")
	start := -1
	for i, l := range lines {
		if strings.Contains(l, "=>This Inner Loop Header:") {
			start = i
			break
		}
	}
	if start < 0 {
		return ""
	}
	var b strings.Builder
	for i := start + 1; i < len(lines); i++ {
		tr := strings.TrimSpace(lines[i])
		if strings.HasPrefix(tr, "LBB") || strings.HasPrefix(tr, ".LBB") ||
			strings.HasPrefix(tr, "; %bb.") || strings.HasPrefix(tr, "# %bb.") {
			break
		}
		b.WriteString(lines[i])
		b.WriteByte('\n')
	}
	return b.String()
}
