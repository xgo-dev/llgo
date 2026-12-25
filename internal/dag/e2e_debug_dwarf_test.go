package dag_test

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/dag"
)

func findLLVMDwarfDump() string {
	for _, cand := range []string{
		"/opt/homebrew/bin/llvm-dwarfdump",
		"/usr/local/bin/llvm-dwarfdump",
		"llvm-dwarfdump",
	} {
		if p, err := exec.LookPath(cand); err == nil {
			return p
		}
	}
	return ""
}

func findLLDB() string {
	for _, cand := range []string{"/usr/bin/lldb", "lldb"} {
		if p, err := exec.LookPath(cand); err == nil {
			return p
		}
	}
	return ""
}

func resolveDWARFTarget(t *testing.T, binPath string) string {
	t.Helper()
	if runtime.GOOS != "darwin" {
		return binPath
	}
	dsymutil, err := exec.LookPath("dsymutil")
	if err != nil {
		t.Fatalf("dsymutil not found on darwin: %v", err)
	}
	out, err := exec.Command(dsymutil, binPath).CombinedOutput()
	if err != nil {
		t.Fatalf("dsymutil %s failed: %v\n%s", binPath, err, string(out))
	}
	return binPath + ".dSYM"
}

func runDwarfDump(t *testing.T, dwarfdump string, args ...string) string {
	t.Helper()
	cmd := exec.Command(dwarfdump, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("llvm-dwarfdump %v failed: %v\nstderr:\n%s", args, err, stderr.String())
	}
	return stdout.String()
}

// runInteractiveLLDB drives interactive lldb via a Python PTY (never `lldb --batch`)
// using explicit synchronization markers and strict per-command deadlines.
func runInteractiveLLDB(t *testing.T, lldbPath, binPath string, commands []string) string {
	t.Helper()
	python3, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found; skipping interactive PTY lldb verification")
	}

	const pyScript = `
import os, pty, select, subprocess, sys, termios, time

lldb_path = sys.argv[1]
bin_path = sys.argv[2]
cmds = sys.argv[3:]

master, slave = pty.openpty()
attrs = termios.tcgetattr(slave)
attrs[3] = attrs[3] & ~termios.ECHO
termios.tcsetattr(slave, termios.TCSANOW, attrs)

env = os.environ.copy()
env["TERM"] = "dumb"
proc = subprocess.Popen(
    [lldb_path, "--no-lldbinit", bin_path],
    stdin=slave, stdout=slave, stderr=slave,
    close_fds=True, env=env,
)
os.close(slave)

PROMPT = "LLDB_READY_PROMPT> "

def read_until(needles, timeout=25.0):
    buf = bytearray()
    deadline = time.monotonic() + timeout
    needle_bs = [n.encode("utf-8") for n in needles]
    while time.monotonic() < deadline:
        rem = max(0.05, deadline - time.monotonic())
        r, _, _ = select.select([master], [], [], min(0.25, rem))
        if r:
            try:
                chunk = os.read(master, 8192)
            except OSError:
                break
            if not chunk:
                break
            buf.extend(chunk)
            for nb in needle_bs:
                if nb in buf:
                    return buf.decode("utf-8", errors="replace")
        elif proc.poll() is not None:
            break
    raise TimeoutError(f"timeout waiting for {needles!r}; got:\n{buf.decode('utf-8', errors='replace')}")

def send_sync(cmd, timeout=25.0):
    os.write(master, (cmd + "\n").encode("utf-8"))
    out = read_until([PROMPT], timeout=timeout)
    if cmd.strip() in ("run", "c", "continue"):
        # Wait until process stops at a breakpoint or exits cleanly.
        if "stopped." not in out and "exited with status" not in out:
            out += read_until(["stopped.", "exited with status"], timeout=timeout)
            # Drain until prompt returns after stop/exit message.
            if not out.rstrip().endswith(PROMPT.rstrip()):
                try:
                    out += read_until([PROMPT], timeout=5.0)
                except TimeoutError:
                    pass
    return out

transcript = []
try:
    transcript.append(read_until(["(lldb)"], timeout=20.0))
    os.write(master, (f'settings set prompt "{PROMPT}"\n').encode("utf-8"))
    transcript.append(read_until([PROMPT], timeout=10.0))
    transcript.append(send_sync("settings set auto-confirm true"))
    transcript.append(send_sync("settings set target.disable-aslr true"))
    for i, c in enumerate(cmds, start=1):
        out = send_sync(c, timeout=25.0)
        transcript.append(f"=== CMD[{i}]: {c} ===\n{out}")
    os.write(master, b"quit\n")
    try:
        proc.wait(timeout=5.0)
    except subprocess.TimeoutExpired:
        proc.kill()
        proc.wait(timeout=5.0)
finally:
    try:
        os.close(master)
    except OSError:
        pass
    if proc.poll() is None:
        proc.kill()
        proc.wait(timeout=5.0)

sys.stdout.write("\n".join(transcript))
`

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	args := append([]string{"-c", pyScript, lldbPath, binPath}, commands...)
	cmd := exec.CommandContext(ctx, python3, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("interactive PTY lldb failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	return stdout.String()
}

func extractDWSubprogramBlock(dump, name string) string {
	marker := fmt.Sprintf("DW_AT_linkage_name\t(%q)", name)
	idx := strings.Index(dump, marker)
	if idx < 0 {
		marker = fmt.Sprintf("DW_AT_name\t(%q)", name)
		idx = strings.Index(dump, marker)
	}
	if idx < 0 {
		return ""
	}
	start := strings.LastIndex(dump[:idx], "DW_TAG_subprogram")
	if start < 0 {
		return ""
	}
	rest := dump[start:]
	// End at the next top-level sibling DW_TAG_subprogram or compile unit NULL.
	next := strings.Index(rest[len("DW_TAG_subprogram"):], "DW_TAG_subprogram")
	if next >= 0 {
		return rest[:len("DW_TAG_subprogram")+next]
	}
	return rest
}

func extractFormalParamNames(spBlock string) []string {
	var names []string
	re := regexp.MustCompile(`DW_TAG_formal_parameter[\s\S]*?DW_AT_name\s+\("([^"]+)"\)`)
	for _, m := range re.FindAllStringSubmatch(spBlock, -1) {
		names = append(names, m[1])
	}
	return names
}

func extractFormalParamBlock(spBlock, paramName string) string {
	parts := strings.Split(spBlock, "DW_TAG_formal_parameter")
	needle := fmt.Sprintf("DW_AT_name\t(%q)", paramName)
	for _, part := range parts[1:] {
		if strings.Contains(part, needle) {
			return "DW_TAG_formal_parameter" + part
		}
	}
	return ""
}

func findLineNumber(src, needle string) int {
	for i, line := range strings.Split(src, "\n") {
		if strings.Contains(line, needle) {
			return i + 1
		}
	}
	return 0
}

// TestE2E_DWARFDebugInfoColdAndWarmL2Cache exercises all four required Stage 7
// LLVM DWARF + C ABI + cache-serializable debug invariants in real compiled
// binaries across BOTH a cold build (fresh cache-dir) AND a warm rebuild in a
// brand-new Driver reusing the L2 disk cache (zero token.FileSet for `dep`):
//  1. Hidden sret return + 1st user param split into 2 pieces (Pair{A,B}) + 2nd scalar param (k):
//     verifies user parameter order is 1:p, 2:k (hidden sret excluded) in DWARF and live lldb.
//  2. -O0 -g debugger write-through: break in callee, inspect p.A/p.B/k, mutate p.A in interactive
//     lldb via `expr p.A = 100`, continue, and assert binary outputs the mutated result.
//  3. -O2 -g fragment & availability check: verifies DW_OP_piece/DW_OP_bit_piece on split param p
//     where live and verifies p is NOT reported with stale values after death.
//  4. Callback panic/unwind line fidelity: C-to-Go callback panics and unwinds; verifies lldb `bt`
//     points to exact real Go source lines (panic + caller) and callback glue carries no fake lines.
func TestE2E_DWARFDebugInfoColdAndWarmL2Cache(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	dwarfdump := findLLVMDwarfDump()
	if dwarfdump == "" {
		t.Skip("llvm-dwarfdump not found; skipping DWARF verification")
	}
	lldbPath := findLLDB()
	if lldbPath == "" {
		t.Skip("lldb not found; skipping interactive debugger verification")
	}

	modDir := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "llgo-cache")

	writeTestFile(t, modDir, "go.mod", "module example.com/dbgsmoke\n\ngo 1.24\n")

	depSrc := `package dep

type Pair struct {
	A int64
	B int64
}

type Triple struct {
	X int64
	Y int64
	Z int64
}

//go:noinline
func Combine(p Pair, k int64) Triple {
	sum := p.A + p.B
	return Triple{X: p.A + k, Y: p.B + k, Z: sum + k}
}

func AddBias(x int64) int64 {
	return x + 7
}
`
	writeTestFile(t, modDir, "dep/dep.go", depSrc)
	depCombineLine := findLineNumber(depSrc, "func Combine(")

	bridgeC := `#include <stdint.h>

typedef struct { int64_t A; int64_t B; } Pair;
typedef struct { int64_t X; int64_t Y; int64_t Z; } Triple;

extern Triple go_cabi_dbg(Pair p, int64_t k);
extern int64_t go_cabi_o2_frag(Pair p, int64_t k);
extern int64_t go_sink(int64_t v);

int64_t c_sink_clobber(int64_t v) {
	return go_sink(v);
}

Triple c_call_dbg(int64_t a, int64_t b, int64_t k) {
	Pair p = { a, b };
	return go_cabi_dbg(p, k);
}

int64_t c_call_o2_frag(int64_t a, int64_t b, int64_t k) {
	Pair p = { a, b };
	return go_cabi_o2_frag(p, k);
}

typedef int64_t (*panic_cb_t)(int64_t);
int64_t c_invoke_panic_cb(panic_cb_t cb, int64_t x) {
	return cb(x) + 1;
}
`
	writeTestFile(t, modDir, "bridge.c", bridgeC)

	makeMainSrc := func(tag string) string {
		return fmt.Sprintf(`package main

import "example.com/dbgsmoke/dep"

//llgo:cdecl
type PanicCb func(int64) int64

//go:linkname cCallDbg C.c_call_dbg
func cCallDbg(a, b, k int64) dep.Triple

//go:linkname cCallO2Frag C.c_call_o2_frag
func cCallO2Frag(a, b, k int64) int64

//go:linkname cSinkClobber C.c_sink_clobber
func cSinkClobber(v int64) int64

//go:linkname cInvokePanicCb C.c_invoke_panic_cb
func cInvokePanicCb(cb PanicCb, x int64) int64

var sinkAccum int64

//export go_sink
func GoSink(v int64) int64 {
	sinkAccum += v
	return v + 1
}

//export go_cabi_dbg
func GoCabiDbg(p dep.Pair, k int64) dep.Triple {
	res := dep.Combine(p, k)
	res.Z = dep.AddBias(res.Z)
	return res
}

//export go_cabi_o2_frag
func GoCabiO2Frag(p dep.Pair, k int64) int64 {
	first := cSinkClobber(p.A + k)
	second := cSinkClobber(p.B + first)
	afterDead := cSinkClobber(second * 3)
	return afterDead + 1
}

//go:noinline
func goPanicCb(x int64) int64 {
	if x != 0 {
		panic("cb-debug-boom")
	}
	return x + 1
}

//go:noinline
func runRecover() (msg string) {
	defer func() {
		if r := recover(); r != nil {
			if s, ok := r.(string); ok {
				msg = s
			}
		}
	}()
	_ = cInvokePanicCb(PanicCb(goPanicCb), 1)
	return "no-panic"
}

func main() {
	t := cCallDbg(10, 20, 5)
	frag := cCallO2Frag(10, 20, 5)
	rec := runRecover()
	println("TAG", %q, "DBG_RES", t.X, t.Y, t.Z, "FRAG", frag, "REC", rec)
}
`, tag)
	}

	verifyBuildAndDebug := func(t *testing.T, phase string, drv *dag.Driver, mainSrc string, expectWarmL2Hit bool) {
		t.Helper()
		writeTestFile(t, modDir, "main.go", mainSrc)

		panicLine := findLineNumber(mainSrc, `panic("cb-debug-boom")`)
		callPanicLine := findLineNumber(mainSrc, `cInvokePanicCb(PanicCb(goPanicCb), 1)`)
		cabiDbgLine := findLineNumber(mainSrc, `func GoCabiDbg(`)

		// --- Build -O0 -g ---
		binO0 := filepath.Join(t.TempDir(), "dbg_"+phase+"_O0")
		resO0, mO0, err := drv.BuildWithMetrics(context.Background(), build.Config{
			Dir:        modDir,
			OutputPath: binO0,
			Target:     spec,
			Mode:       build.ModeExe,
			OptLevel:   build.OptO0,
			DebugInfo:  true,
			GCProfile:  "precise",
			CoroMode:   "stackless",
		}, ".")
		if err != nil {
			t.Fatalf("[%s O0] Build failed: %v", phase, err)
		}
		if expectWarmL2Hit && mO0.PackagesCompiledStage2 != 1 {
			t.Fatalf("[%s O0] expected warm L2 cache hit (PackagesCompiledStage2=1 for main only), got %d", phase, mO0.PackagesCompiledStage2)
		}

		// Sanity run unmutated -O0 binary.
		if cmd := exec.Command(resO0.OutputPath); true {
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if rerr := cmd.Run(); rerr != nil {
				bt := runInteractiveLLDB(t, lldbPath, resO0.OutputPath, []string{"run", "bt 15", "disassemble --pc"})
				t.Fatalf("[%s O0] baseline binary failed: %v\nstdout=%q stderr=%q\nlldb crash:\n%s", phase, rerr, stdout.String(), stderr.String(), bt)
			}
			outO0 := strings.TrimSpace(stderr.String())
			if !strings.Contains(outO0, "DBG_RES 15 25 42") || !strings.Contains(outO0, "REC cb-debug-boom") {
				t.Fatalf("[%s O0] unexpected baseline output: %q", phase, outO0)
			}
		}

		// Inspect -O0 DWARF via llvm-dwarfdump.
		dwarfO0Target := resolveDWARFTarget(t, resO0.OutputPath)
		infoO0 := runDwarfDump(t, dwarfdump, "--debug-info", dwarfO0Target)

		// 1a. Verify hidden sret does NOT occupy arg 1; user params are strictly [p, k].
		spCABI := extractDWSubprogramBlock(infoO0, "go_cabi_dbg")
		if spCABI == "" {
			t.Fatalf("[%s O0] missing DW_TAG_subprogram for go_cabi_dbg", phase)
		}
		paramsCABI := extractFormalParamNames(spCABI)
		if len(paramsCABI) != 2 || paramsCABI[0] != "p" || paramsCABI[1] != "k" {
			t.Fatalf("[%s O0] go_cabi_dbg formal params = %v, want [p k] (hidden sret must not occupy arg 1)", phase, paramsCABI)
		}
		if !strings.Contains(spCABI, fmt.Sprintf("DW_AT_decl_line\t(%d)", cabiDbgLine)) {
			t.Fatalf("[%s O0] go_cabi_dbg decl_line mismatch (want %d):\n%s", phase, cabiDbgLine, spCABI)
		}

		// 1b. Verify dep.Combine from L2-cached package `dep` has real file/line (zero token.FileSet!).
		spCombine := extractDWSubprogramBlock(infoO0, "example.com/dbgsmoke/dep.Combine")
		if spCombine == "" {
			t.Fatalf("[%s O0] missing DW_TAG_subprogram for dep.Combine", phase)
		}
		if !strings.Contains(spCombine, "dep.go") || !strings.Contains(spCombine, fmt.Sprintf("DW_AT_decl_line\t(%d)", depCombineLine)) {
			t.Fatalf("[%s O0] dep.Combine missing dep.go:%d (L2 cache location lost!):\n%s", phase, depCombineLine, spCombine)
		}
		if pNames := extractFormalParamNames(spCombine); len(pNames) != 2 || pNames[0] != "p" || pNames[1] != "k" {
			t.Fatalf("[%s O0] dep.Combine formal params = %v, want [p k]", phase, pNames)
		}

		// 4a. Verify callback trampoline glue does NOT emit fake main.go user lines.
		if spTramp := extractDWSubprogramBlock(infoO0, "main.goPanicCb$ctram.c"); spTramp != "" {
			t.Fatalf("[%s O0] callback trampoline glue should be skipped/artificial, got:\n%s", phase, spTramp)
		}

		// 1c + 2 + 4b. Interactive PTY LLDB session on -O0 -g binary:
		//  - Break in go_cabi_dbg: verify param order & values (p={A:10, B:20}, k=5)
		//  - Debugger write-through: mutate `expr p.A = 100`, continue
		//  - Break in runtime.gopanic during C-to-Go callback panic: verify `bt` shows
		//    exact main.go:<panicLine> and main.go:<callPanicLine>
		//  - Continue to completion and assert mutated stdout `DBG_RES 105 25 132`!
		lldbO0 := runInteractiveLLDB(t, lldbPath, resO0.OutputPath, []string{
			"b go_cabi_dbg",
			"b runtime.gopanic",
			"run",
			"frame variable",
			"expr p.A = 100",
			"frame variable p",
			"continue",
			"bt 10",
			"breakpoint disable",
			"continue",
		})
		t.Logf("[%s O0] interactive lldb transcript:\n%s", phase, lldbO0)

		// Verify Scenario 1: parameter order (p before k) and exact values in live lldb.
		fvIdxP := strings.Index(lldbO0, ") p = (A = 10, B = 20)")
		fvIdxK := strings.Index(lldbO0, ") k = 5")
		if fvIdxP < 0 || fvIdxK < 0 || fvIdxP >= fvIdxK {
			t.Fatalf("[%s O0] lldb frame variable did not show p=(A=10, B=20) before k=5:\n%s", phase, lldbO0)
		}
		// Verify Scenario 2: debugger write-through mutated runtime output from 15 25 42 -> 105 25 132!
		if !strings.Contains(lldbO0, "DBG_RES 105 25 132") {
			t.Fatalf("[%s O0] debugger write-through failed: expected mutated output 'DBG_RES 105 25 132' in lldb output:\n%s", phase, lldbO0)
		}
		// Verify Scenario 4: callback panic backtrace shows real Go panic line and caller line!
		wantPanicFrame := "main.go:" + strconv.Itoa(panicLine)
		wantCallFrame := "main.go:" + strconv.Itoa(callPanicLine)
		if !strings.Contains(lldbO0, wantPanicFrame) || !strings.Contains(lldbO0, wantCallFrame) {
			t.Fatalf("[%s O0] callback panic bt missing exact Go source lines (%s, %s):\n%s",
				phase, wantPanicFrame, wantCallFrame, lldbO0)
		}
		if !strings.Contains(lldbO0, "REC cb-debug-boom") {
			t.Fatalf("[%s O0] expected recovered panic output after continue:\n%s", phase, lldbO0)
		}

		// --- Build -O2 -g ---
		binO2 := filepath.Join(t.TempDir(), "dbg_"+phase+"_O2")
		resO2, mO2, err := drv.BuildWithMetrics(context.Background(), build.Config{
			Dir:        modDir,
			OutputPath: binO2,
			Target:     spec,
			Mode:       build.ModeExe,
			OptLevel:   build.OptO2,
			DebugInfo:  true,
			GCProfile:  "precise",
			CoroMode:   "stackless",
		}, ".")
		if err != nil {
			t.Fatalf("[%s O2] Build failed: %v", phase, err)
		}
		if expectWarmL2Hit && mO2.PackagesCompiledStage2 != 0 {
			t.Fatalf("[%s O2] expected full L2 cache hit after warm O0 (PackagesCompiledStage2=0), got %d", phase, mO2.PackagesCompiledStage2)
		}
		outO2 := runNativeBinary(t, resO2.OutputPath)
		if !strings.Contains(outO2, "DBG_RES 15 25 42") || !strings.Contains(outO2, "REC cb-debug-boom") {
			t.Fatalf("[%s O2] unexpected baseline output: %q", phase, outO2)
		}

		// 3. Verify -O2 -g fragment location list (DW_OP_piece / DW_OP_bit_piece) and
		//    bounded liveness (dead tail not reporting stale value), plus cross-package
		//    inlined `dep.AddBias` (dep.go) surviving L2 disk cache!
		dwarfO2Target := resolveDWARFTarget(t, resO2.OutputPath)
		infoO2 := runDwarfDump(t, dwarfdump, "--debug-info", dwarfO2Target)

		spFrag := extractDWSubprogramBlock(infoO2, "go_cabi_o2_frag")
		if spFrag == "" {
			t.Fatalf("[%s O2] missing DW_TAG_subprogram for go_cabi_o2_frag", phase)
		}
		pParamBlock := extractFormalParamBlock(spFrag, "p")
		if pParamBlock == "" {
			t.Fatalf("[%s O2] missing formal parameter 'p' in go_cabi_o2_frag:\n%s", phase, spFrag)
		}
		if !strings.Contains(pParamBlock, "DW_OP_piece") && !strings.Contains(pParamBlock, "DW_OP_bit_piece") {
			t.Fatalf("[%s O2] expected DW_OP_piece/DW_OP_bit_piece fragment expression on split param p:\n%s", phase, pParamBlock)
		}
		// Verify location list has multiple PC ranges (not a single unbounded stale location).
		locRanges := regexp.MustCompile(`\[0x[0-9a-f]+,\s*0x[0-9a-f]+\):`).FindAllString(pParamBlock, -1)
		if len(locRanges) < 2 {
			t.Fatalf("[%s O2] expected multi-range bounded location list for split param p (live -> partial/dead), got %d ranges:\n%s",
				phase, len(locRanges), pParamBlock)
		}
		t.Logf("[%s O2] go_cabi_o2_frag param p DWARF location:\n%s", phase, pParamBlock)

		// Verify live interactive lldb at -O2 -g:
		//  - At go_cabi_o2_frag entry: p has live fragments (A = 10, B = 20)
		//  - On 3rd go_sink call (after p.B is dead/clobbered): frame up to
		//    go_cabi_o2_frag must NOT report stale (A = 10, B = 20)!
		lldbO2 := runInteractiveLLDB(t, lldbPath, resO2.OutputPath, []string{
			"b go_cabi_o2_frag",
			"b go_sink",
			"run",
			"frame variable p k",
			"continue", // 1st go_sink
			"continue", // 2nd go_sink
			"continue", // 3rd go_sink (p.B dead/clobbered)
			"bt 6",
			"up 3",
			"frame variable p",
			"breakpoint disable",
			"continue",
		})
		t.Logf("[%s O2] interactive lldb transcript:\n%s", phase, lldbO2)
		if !strings.Contains(lldbO2, "A = 10") || !strings.Contains(lldbO2, "B = 20") {
			t.Fatalf("[%s O2] expected live p=(A=10, B=20) at go_cabi_o2_frag entry:\n%s", phase, lldbO2)
		}
		if idx := strings.Index(lldbO2, "=== CMD[10]: frame variable p ==="); idx >= 0 {
			tail := lldbO2[idx:]
			if end := strings.Index(tail, "=== CMD[11]"); end >= 0 {
				tail = tail[:end]
			}
			if strings.Contains(tail, "(A = 10, B = 20)") {
				t.Fatalf("[%s O2] dead/partial param p reported stale value '(A = 10, B = 20)' after death:\n%s", phase, tail)
			}
		} else {
			t.Fatalf("[%s O2] missing CMD[10] frame variable p check in transcript", phase)
		}

		// Verify cross-package inlined dep.AddBias preserves dep.go in O2 DWARF (even on warm L2 cache hit!).
		spCABIO2 := extractDWSubprogramBlock(infoO2, "go_cabi_dbg")
		if spCABIO2 == "" || !strings.Contains(spCABIO2, "DW_TAG_inlined_subroutine") || !strings.Contains(spCABIO2, "AddBias") {
			t.Fatalf("[%s O2] expected inlined DW_TAG_inlined_subroutine for dep.AddBias inside go_cabi_dbg:\n%s", phase, spCABIO2)
		}
	}

	// Phase 1: Cold build with fresh cacheDir.
	t.Run("ColdBuild", func(t *testing.T) {
		coldDrv := newTestDriver(t, be, cacheDir)
		verifyBuildAndDebug(t, "cold", coldDrv, makeMainSrc("cold-v1"), false)
	})

	// Phase 2: Warm L2-cache-hit rebuild in a brand-new Driver reusing cacheDir
	// (only main.go changes; dep/dep.go is loaded strictly from L2 disk cache
	// with zero token.FileSet!).
	t.Run("WarmL2CacheRebuild", func(t *testing.T) {
		warmDrv := newTestDriver(t, be, cacheDir)
		verifyBuildAndDebug(t, "warm", warmDrv, makeMainSrc("warm-v2"), true)
	})
}
