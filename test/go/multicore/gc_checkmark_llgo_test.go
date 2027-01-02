//go:build llgo && !wasm && !baremetal

package multicore

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	_ "unsafe"
	"weak"
)

//go:linkname checkmarkEnabled runtime.rtGCCheckmarkEnabled
func checkmarkEnabled() bool

//go:linkname checkmarkCycles runtime.rtGCCheckmarkCycles
func checkmarkCycles() uint64

//go:linkname readCheckmarkStats runtime.rtGCCheckmarkReadStats
func readCheckmarkStats(cycles, objectsVisited, typedEdges, conservativeEdges, violations *uint64)

//go:linkname readConcGCStatsForCheckmark runtime.rtReadGCConcStats
func readConcGCStatsForCheckmark(cycles, markedBytes, bgBytes, assistBytes, lastSTW1Ns, lastSTW2Ns, lastMarkNs *uint64)

func findOrBuildLLGOBin(t *testing.T) (string, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("inner llgo build subprocess test runs on unix hosts")
	}
	if _, err := exec.LookPath("clang"); err != nil {
		t.Skipf("clang unavailable: %v", err)
	}
	cacheDir := filepath.Join(t.TempDir(), "llgo-cache")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatalf("mkdir cache: %v", err)
	}
	if envBin := strings.TrimSpace(os.Getenv("LLGO_BIN")); envBin != "" {
		if _, err := os.Stat(envBin); err == nil {
			return envBin, cacheDir
		}
	}
	if p, err := exec.LookPath("llgo"); err == nil {
		return p, cacheDir
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoRoot, "cmd", "llgo")); err != nil {
		t.Skipf("llgo binary not on PATH and repo cmd/llgo not found at %s", repoRoot)
	}
	binPath := filepath.Join(t.TempDir(), "llgo")
	cmd := exec.Command("go", "build", "-o", binPath, "./cmd/llgo")
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "GOWORK=off")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build ./cmd/llgo: %v\n%s", err, string(out))
	}
	return binPath, cacheDir
}

func parseCheckmarkMetrics(t *testing.T, out string) map[string]uint64 {
	t.Helper()
	m := make(map[string]uint64)
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "METRIC ") {
			continue
		}
		for _, tok := range strings.Fields(line[len("METRIC "):]) {
			k, v, ok := strings.Cut(tok, "=")
			if !ok {
				continue
			}
			n, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				t.Fatalf("bad metric %q in line %q: %v", tok, line, err)
			}
			m[k] = n
		}
	}
	return m
}

func runCheckmarkProg(t *testing.T, bin string, mode string, extraEnv []string, wantFail bool) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, mode)
	cmd.Env = append(os.Environ(), extraEnv...)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	if wantFail {
		if err == nil {
			t.Fatalf("mode %q unexpectedly succeeded (wanted non-zero exit)\noutput:\n%s", mode, buf.String())
		}
		return buf.String(), err
	}
	if err != nil {
		t.Fatalf("mode %q failed: %v\noutput:\n%s", mode, err, buf.String())
	}
	return buf.String(), nil
}

type cmInProcNode struct {
	id    uint64
	magic uint64
	next  *cmInProcNode
	alt   *cmInProcNode
	fn    func() uint64
}

// TestGCCheckmarkCurrentBuildState validates current-build checkmark status:
//   - Without -tags=llgo_gc_checkmark: enabled == false and cycles == 0.
//   - With -tags=llgo_gc_checkmark: live in-process multi-M stress with weak
//     pointers, finalizers, cleanups, and GOMEMLIMIT runs with both
//     gcConcCycles > 0 and gcCheckmarkCycles > 0 and zero violations.
func TestGCCheckmarkCurrentBuildState(t *testing.T) {
	if !checkmarkEnabled() {
		runtime.GC()
		var cycles, objs, typed, cons, viol uint64
		readCheckmarkStats(&cycles, &objs, &typed, &cons, &viol)
		if checkmarkCycles() != 0 || cycles != 0 || objs != 0 || typed != 0 || cons != 0 || viol != 0 {
			t.Fatalf("default build unexpectedly reported checkmark activity: cycles=%d objs=%d typed=%d cons=%d viol=%d",
				cycles, objs, typed, cons, viol)
		}
		return
	}

	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)
	origGC := debug.SetGCPercent(15)
	defer debug.SetGCPercent(origGC)
	origLimit := debug.SetMemoryLimit(64 << 20)
	defer debug.SetMemoryLimit(origLimit)

	var baseConc, baseMark, baseBg, baseAssist, baseS1, baseS2, baseM uint64
	readConcGCStatsForCheckmark(&baseConc, &baseMark, &baseBg, &baseAssist, &baseS1, &baseS2, &baseM)
	baseCM := checkmarkCycles()

	const graphN = 4096
	const magic uint64 = 0x71A2B3C4D5E6F708
	nodes := make([]*cmInProcNode, graphN)
	for i := range nodes {
		id := uint64(i + 1)
		nodes[i] = &cmInProcNode{id: id, magic: magic ^ id, fn: func() uint64 { return id ^ magic }}
	}
	for i := range nodes {
		nodes[i].next = nodes[(i+1)%graphN]
		nodes[i].alt = nodes[(i+67)%graphN]
	}

	var finCnt, cleanCnt atomic.Int64
	deadWeaks := make([]weak.Pointer[cmInProcNode], 32)
	func() {
		for i := range deadWeaks {
			dn := &cmInProcNode{id: uint64(9000 + i), magic: magic}
			deadWeaks[i] = weak.Make(dn)
			fp := &cmInProcNode{id: uint64(10000 + i), magic: magic}
			runtime.SetFinalizer(fp, func(_ *cmInProcNode) { finCnt.Add(1) })
			cp := &cmInProcNode{id: uint64(11000 + i), magic: magic}
			runtime.AddCleanup(cp, func(_ uint64) { cleanCnt.Add(1) }, uint64(i))
		}
	}()

	var wg sync.WaitGroup
	for w := range 4 {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			ring := make([]*cmInProcNode, 64)
			for i := range 2500 {
				id := uint64(wid*100000 + i + 1)
				n := &cmInProcNode{id: id, magic: magic ^ id, next: nodes[(wid*97+i)%graphN]}
				n.fn = func() uint64 { return id ^ magic }
				ring[i&63] = n
				if (i & 31) == 0 {
					_ = make([]byte, 4096)
				}
			}
			for _, n := range ring {
				if n != nil && (n.magic != (magic^n.id) || n.fn() != (n.id^magic)) {
					panic("corrupted ring node")
				}
			}
		}(w)
	}
	wg.Wait()
	for range 4 {
		runtime.GC()
		runtime.Gosched()
	}

	for i, n := range nodes {
		id := uint64(i + 1)
		if n.magic != (magic^id) || n.fn() != (id^magic) || n.next == nil || n.alt == nil {
			t.Fatalf("corrupted live node[%d]", i)
		}
	}

	var curConc, curMark, curBg, curAssist, curS1, curS2, curM uint64
	readConcGCStatsForCheckmark(&curConc, &curMark, &curBg, &curAssist, &curS1, &curS2, &curM)
	var cmCycles, objs, typed, cons, viol uint64
	readCheckmarkStats(&cmCycles, &objs, &typed, &cons, &viol)

	deltaConc := curConc - baseConc
	deltaCM := cmCycles - baseCM
	if deltaConc == 0 || deltaCM == 0 || viol != 0 || typed == 0 {
		t.Fatalf("in-process checkmark stats invalid: deltaConc=%d deltaCM=%d objs=%d typed=%d cons=%d viol=%d",
			deltaConc, deltaCM, objs, typed, cons, viol)
	}
	t.Logf("in-process llgo_gc_checkmark: gcConcCycles=%d gcCheckmarkCycles=%d objs=%d typed=%d cons=%d fin=%d clean=%d",
		deltaConc, deltaCM, objs, typed, cons, finCnt.Load(), cleanCnt.Load())
}

// TestGCCheckmarkSubprocessSuite explicitly builds a probe binary with
// `llgo build -tags=llgo_gc_checkmark` and verifies all four acceptance suites:
//  1. Real concurrent multi-M stress + weak refs + finalizers + cleanups +
//     GOMEMLIMIT asserting both gcConcCycles > 0 and gcCheckmarkCycles > 0.
//  2. Deliberate missed-mark negative control verifying exact edgeKind==typed,
//     parentPtr, fieldOffset, and objPtr in both capture and fatal abort modes.
//  3. Legitimate over-marking positive control (unmarked unreachable object
//     over-marked before checkmark passes with zero violations).
//  4. Conservative fallback candidate provenance verifying exact
//     edgeKind==conservative, parentPtr, fieldOffset, and objPtr in pass,
//     capture, and fatal abort modes.
func TestGCCheckmarkSubprocessSuite(t *testing.T) {
	llgoBin, cacheDir := findOrBuildLLGOBin(t)

	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "go.mod"), []byte("module cmprobe\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "main.go"), []byte(gcCheckmarkProbeSrc), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	outBin := filepath.Join(workDir, "prog")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	buildCmd := exec.CommandContext(ctx, llgoBin, "build", "-tags=llgo_gc_checkmark", "-o", outBin, ".")
	buildCmd.Dir = workDir
	buildCmd.Env = append(os.Environ(), "LLGO_CACHE="+cacheDir, "GOWORK=off")
	var buildOut bytes.Buffer
	buildCmd.Stdout = &buildOut
	buildCmd.Stderr = &buildOut
	if err := buildCmd.Run(); err != nil {
		t.Fatalf("llgo build -tags=llgo_gc_checkmark failed: %v\n%s", err, buildOut.String())
	}

	t.Run("Test1_ConcurrentMultiMStressWeakFinalizerCleanup", func(t *testing.T) {
		out, _ := runCheckmarkProg(t, outBin, "stress", []string{"GOMAXPROCS=4", "GOMEMLIMIT=48MiB"}, false)
		m := parseCheckmarkMetrics(t, out)
		if m["enabled"] != 1 {
			t.Fatalf("checkmark not enabled in subprocess: %v\n%s", m, out)
		}
		if m["gcConcCycles"] == 0 {
			t.Fatalf("expected gcConcCycles > 0, got 0: %v\n%s", m, out)
		}
		if m["gcCheckmarkCycles"] == 0 {
			t.Fatalf("expected gcCheckmarkCycles > 0, got 0: %v\n%s", m, out)
		}
		if m["violations"] != 0 {
			t.Fatalf("unexpected checkmark violations=%d\n%s", m["violations"], out)
		}
		if m["typedEdges"] == 0 || m["objectsVisited"] == 0 {
			t.Fatalf("expected non-zero checkmark traversal: %v\n%s", m, out)
		}
		if m["deadWeaksCleared"] == 0 || m["finalizers"] == 0 || m["cleanups"] == 0 {
			t.Fatalf("expected weak/finalizer/cleanup progress: %v\n%s", m, out)
		}
		t.Logf("Test1 PASS: gcConcCycles=%d gcCheckmarkCycles=%d objs=%d typed=%d cons=%d weakCleared=%d fin=%d clean=%d",
			m["gcConcCycles"], m["gcCheckmarkCycles"], m["objectsVisited"], m["typedEdges"], m["conservativeEdges"],
			m["deadWeaksCleared"], m["finalizers"], m["cleanups"])
	})

	t.Run("Test2_DeliberateMissedMarkNegativeControl", func(t *testing.T) {
		out, _ := runCheckmarkProg(t, outBin, "neg-capture", []string{"GOMAXPROCS=1"}, false)
		m := parseCheckmarkMetrics(t, out)
		if m["gcCheckmarkCycles"] == 0 || m["violations"] == 0 || m["faultClearApplied"] != 1 {
			t.Fatalf("missed-mark capture failed: %v\n%s", m, out)
		}
		if m["edgeKind"] != 1 {
			t.Fatalf("expected edgeKind=1 (typed), got %d\n%s", m["edgeKind"], out)
		}
		if m["objPtr"] != m["wantObj"] || m["parentPtr"] != m["wantParent"] || m["fieldOffset"] != m["wantOffset"] {
			t.Fatalf("provenance mismatch: got (obj=%#x parent=%#x off=%d) want (obj=%#x parent=%#x off=%d)\n%s",
				m["objPtr"], m["parentPtr"], m["fieldOffset"], m["wantObj"], m["wantParent"], m["wantOffset"], out)
		}
		t.Logf("Test2 capture PASS: edgeKind=typed parent=%#x offset=%d obj=%#x rootKind=%d",
			m["parentPtr"], m["fieldOffset"], m["objPtr"], m["rootKind"])

		abortOut, _ := runCheckmarkProg(t, outBin, "neg-abort", []string{"GOMAXPROCS=1"}, true)
		for _, want := range []string{"LLGO GC CHECKMARK VIOLATION", "edge=typed(1)", "offset=24"} {
			if !strings.Contains(abortOut, want) {
				t.Errorf("neg-abort output missing %q:\n%s", want, abortOut)
			}
		}
	})

	t.Run("Test3_LegitimateOverMarkingPositiveControl", func(t *testing.T) {
		out, _ := runCheckmarkProg(t, outBin, "overmark", []string{"GOMAXPROCS=1"}, false)
		m := parseCheckmarkMetrics(t, out)
		if m["gcCheckmarkCycles"] == 0 || m["faultOvermarkApplied"] != 1 || m["violations"] != 0 {
			t.Fatalf("over-marking positive control failed: %v\n%s", m, out)
		}
		t.Logf("Test3 PASS: overmarkApplied=%d gcCheckmarkCycles=%d violations=%d",
			m["faultOvermarkApplied"], m["gcCheckmarkCycles"], m["violations"])
	})

	t.Run("Test4_ConservativeFallbackCandidateProvenance", func(t *testing.T) {
		out, _ := runCheckmarkProg(t, outBin, "conservative-capture", []string{"GOMAXPROCS=1"}, false)
		m := parseCheckmarkMetrics(t, out)
		if m["gcCheckmarkCycles"] == 0 || m["conservativeEdges"] == 0 || m["faultClearApplied"] != 1 || m["violations"] == 0 {
			t.Fatalf("conservative capture failed: %v\n%s", m, out)
		}
		if m["edgeKind"] != 2 {
			t.Fatalf("expected edgeKind=2 (conservative), got %d\n%s", m["edgeKind"], out)
		}
		if m["objPtr"] != m["wantObj"] || m["parentPtr"] != m["wantParent"] || m["fieldOffset"] != m["wantOffset"] {
			t.Fatalf("conservative provenance mismatch: got (obj=%#x parent=%#x off=%d) want (obj=%#x parent=%#x off=%d)\n%s",
				m["objPtr"], m["parentPtr"], m["fieldOffset"], m["wantObj"], m["wantParent"], m["wantOffset"], out)
		}
		t.Logf("Test4 capture PASS: edgeKind=conservative parent=%#x offset=%d obj=%#x consEdges=%d",
			m["parentPtr"], m["fieldOffset"], m["objPtr"], m["conservativeEdges"])

		abortOut, _ := runCheckmarkProg(t, outBin, "conservative-abort", []string{"GOMAXPROCS=1"}, true)
		for _, want := range []string{"LLGO GC CHECKMARK VIOLATION", "edge=conservative(2)", "offset=128"} {
			if !strings.Contains(abortOut, want) {
				t.Errorf("conservative-abort output missing %q:\n%s", want, abortOut)
			}
		}
	})
}

const gcCheckmarkProbeSrc = `package main

import (
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
	"weak"
)

//go:linkname cmEnabled runtime.rtGCCheckmarkEnabled
func cmEnabled() bool

//go:linkname cmReadStats runtime.rtGCCheckmarkReadStats
func cmReadStats(cycles, objectsVisited, typedEdges, conservativeEdges, violations *uint64)

//go:linkname cmTestReset runtime.rtGCCheckmarkTestReset
func cmTestReset()

//go:linkname cmTestArmClearMark runtime.rtGCCheckmarkTestArmClearMark
func cmTestArmClearMark(target uintptr, captureOnly bool)

//go:linkname cmTestArmOvermark runtime.rtGCCheckmarkTestArmOvermark
func cmTestArmOvermark(target uintptr)

//go:linkname cmTestReadViolation runtime.rtGCCheckmarkTestReadViolation
func cmTestReadViolation(out *[8]uint64)

//go:linkname concReadStats runtime.rtReadGCConcStats
func concReadStats(cycles, markedBytes, bgBytes, assistBytes, lastSTW1Ns, lastSTW2Ns, lastMarkNs *uint64)

//go:linkname rawAllocZeroed runtime.rtAllocZeroed
func rawAllocZeroed(size uintptr) unsafe.Pointer

type probeNode struct {
	id    uint64
	magic uint64
	left  *probeNode
	right *probeNode
	iface any
	fn    func() uint64
	data  [4]uint64
}

type typedChild struct {
	magic uint64
	tag   uint64
	pad   [4]uint64
}

type typedParent struct {
	guard uint64
	pad   [2]uint64
	child *typedChild
	tail  uint64
}

type resHolder struct {
	child *probeNode
}

const probeMagic uint64 = 0x5A17C0FFEE123456

var (
	escapeSink   atomic.Pointer[typedChild]
	consParent   unsafe.Pointer
	typedRoot    *typedParent
	resMu        sync.Mutex
	resurrected  []*probeNode
	finCount     atomic.Int64
	cleanupCount atomic.Int64
)

func makeProbeNode(id uint64) *probeNode {
	n := &probeNode{id: id, magic: probeMagic ^ id}
	for i := range n.data {
		n.data[i] = id*31 + uint64(i)*17
	}
	v := id
	n.iface = &v
	n.fn = func() uint64 { return v ^ probeMagic }
	return n
}

func verifyProbeNode(n *probeNode) {
	if n == nil {
		return
	}
	if n.magic != (probeMagic ^ n.id) {
		panic(fmt.Sprintf("corrupted magic on id=%d", n.id))
	}
	if n.fn == nil || n.fn() != (n.id^probeMagic) {
		panic(fmt.Sprintf("corrupted closure on id=%d", n.id))
	}
	if p, ok := n.iface.(*uint64); !ok || p == nil || *p != n.id {
		panic(fmt.Sprintf("corrupted iface on id=%d", n.id))
	}
}

func runStress() {
	runtime.GOMAXPROCS(4)
	debug.SetGCPercent(15)

	pinned := makeProbeNode(999001)
	var pinner runtime.Pinner
	pinner.Pin(pinned)
	defer pinner.Unpin()
	liveWeak := weak.Make(pinned)

	const nTracked = 64
	deadWeaks := make([]weak.Pointer[probeNode], nTracked)
	func() {
		for i := range nTracked {
			dn := makeProbeNode(uint64(800000 + i))
			deadWeaks[i] = weak.Make(dn)

			rh := &resHolder{child: makeProbeNode(uint64(700000 + i))}
			runtime.SetFinalizer(rh, func(obj *resHolder) {
				finCount.Add(1)
				resMu.Lock()
				resurrected = append(resurrected, obj.child)
				resMu.Unlock()
			})

			co := makeProbeNode(uint64(600000 + i))
			runtime.AddCleanup(co, func(_ uint64) {
				cleanupCount.Add(1)
			}, uint64(i))
		}
	}()

	const graphN = 6000
	graph := make([]*probeNode, graphN)
	for i := range graph {
		graph[i] = makeProbeNode(uint64(i + 1))
	}
	for i := range graph {
		graph[i].left = graph[(i+1)%graphN]
		graph[i].right = graph[(i+97)%graphN]
	}

	var sharedPtr atomic.Pointer[probeNode]
	sharedPtr.Store(graph[0])

	var wg sync.WaitGroup
	for w := range 4 {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			ring := make([]*probeNode, 128)
			m := make(map[int]*probeNode, 64)
			for i := range 3500 {
				n := makeProbeNode(uint64(wid*100000 + i + 1))
				n.left = graph[(wid*131+i)%graphN]
				n.right = sharedPtr.Swap(n)
				ring[i&127] = n
				m[i&63] = n
				if (i & 31) == 0 {
					tmp := make([]*probeNode, 64)
					tmp[0] = n
					tmp[63] = graph[(wid+i)%graphN]
					_ = make([]byte, 8192)
				}
			}
			for _, n := range ring {
				verifyProbeNode(n)
			}
			for _, n := range m {
				verifyProbeNode(n)
			}
		}(w)
	}
	wg.Wait()

	for range 6 {
		runtime.GC()
		time.Sleep(5 * time.Millisecond)
	}

	for _, n := range graph {
		verifyProbeNode(n)
	}
	if liveWeak.Value() != pinned {
		panic("live pinned weak pointer unexpectedly cleared")
	}
	var deadCleared uint64
	for _, wp := range deadWeaks {
		if wp.Value() == nil {
			deadCleared++
		}
	}
	resMu.Lock()
	for _, rn := range resurrected {
		verifyProbeNode(rn)
	}
	resMu.Unlock()

	var concCycles, mBytes, bgBytes, assistBytes, s1, s2, mNs uint64
	concReadStats(&concCycles, &mBytes, &bgBytes, &assistBytes, &s1, &s2, &mNs)
	var cmCycles, objs, typed, cons, viol uint64
	cmReadStats(&cmCycles, &objs, &typed, &cons, &viol)
	en := uint64(0)
	if cmEnabled() {
		en = 1
	}
	fmt.Printf("METRIC enabled=%d gcConcCycles=%d gcCheckmarkCycles=%d objectsVisited=%d typedEdges=%d conservativeEdges=%d violations=%d deadWeaksCleared=%d finalizers=%d cleanups=%d\n",
		en, concCycles, cmCycles, objs, typed, cons, viol, deadCleared, finCount.Load(), cleanupCount.Load())
}

//go:noinline
func scrubStack(depth int) uint64 {
	var buf [32]uint64
	for i := range buf {
		buf[i] = uint64(depth + i)
	}
	if depth > 0 {
		return buf[0] + scrubStack(depth-1)
	}
	return buf[31]
}

//go:noinline
func attachAndArmTypedChild(p *typedParent, captureOnly bool) uintptr {
	c := &typedChild{magic: 0xC0FFEE1234567890, tag: 42}
	escapeSink.Store(c)
	escapeSink.Store(nil)
	p.child = c
	addr := uintptr(unsafe.Pointer(c))
	cmTestArmClearMark(addr, captureOnly)
	return addr
}

func runNegTyped(captureOnly bool) {
	runtime.GOMAXPROCS(1)
	cmTestReset()
	typedRoot = &typedParent{guard: 0x1122334455667788, tail: 0x99aabbccddeeff00}
	childAddr := attachAndArmTypedChild(typedRoot, captureOnly)
	_ = scrubStack(4)
	runtime.GC()

	var v [8]uint64
	cmTestReadViolation(&v)
	var cmCycles, objs, typed, cons, viol uint64
	cmReadStats(&cmCycles, &objs, &typed, &cons, &viol)
	wantParent := uint64(uintptr(unsafe.Pointer(typedRoot)))
	wantOff := uint64(unsafe.Offsetof(typedRoot.child))
	if typedRoot.child == nil || typedRoot.child.magic != 0xC0FFEE1234567890 {
		panic("typed child lost after capture restore")
	}
	fmt.Printf("METRIC gcCheckmarkCycles=%d violations=%d objPtr=%d rawPtr=%d parentPtr=%d fieldOffset=%d rootKind=%d edgeKind=%d faultClearApplied=%d wantObj=%d wantParent=%d wantOffset=%d\n",
		cmCycles, v[0], v[1], v[2], v[3], v[4], v[5], v[6], v[7]&1, uint64(childAddr), wantParent, wantOff)
}

//go:noinline
func allocAndArmUnreachableOvermark() uintptr {
	dead := &typedChild{magic: 0xDEAD000012345678, tag: 99}
	escapeSink.Store(dead)
	escapeSink.Store(nil)
	addr := uintptr(unsafe.Pointer(dead))
	cmTestArmOvermark(addr)
	return addr
}

func runOvermark() {
	runtime.GOMAXPROCS(1)
	cmTestReset()
	_ = allocAndArmUnreachableOvermark()
	_ = scrubStack(4)
	runtime.GC()

	var v [8]uint64
	cmTestReadViolation(&v)
	var cmCycles, objs, typed, cons, viol uint64
	cmReadStats(&cmCycles, &objs, &typed, &cons, &viol)
	fmt.Printf("METRIC gcCheckmarkCycles=%d violations=%d faultOvermarkApplied=%d\n",
		cmCycles, viol, (v[7]>>1)&1)
}

//go:noinline
func attachConservativeChild(rawParent unsafe.Pointer, off uintptr) uintptr {
	c := &typedChild{magic: 0xBEEF1234567890AB, tag: 77}
	escapeSink.Store(c)
	escapeSink.Store(nil)
	addr := uintptr(unsafe.Pointer(c))
	*(*uintptr)(unsafe.Add(rawParent, off)) = addr
	return addr
}

func runConservative(captureOnly bool) {
	runtime.GOMAXPROCS(1)
	cmTestReset()
	const targetOff uintptr = 128
	consParent = rawAllocZeroed(65536)
	childAddr := attachConservativeChild(consParent, targetOff)
	_ = scrubStack(4)

	// First run a clean GC pass to prove conservative reachability passes cleanly.
	runtime.GC()
	var cm1, objs1, typed1, cons1, viol1 uint64
	cmReadStats(&cm1, &objs1, &typed1, &cons1, &viol1)
	if viol1 != 0 || cons1 == 0 {
		panic(fmt.Sprintf("clean conservative pass failed: viol=%d cons=%d", viol1, cons1))
	}

	// Now arm clear-mark on the child and verify checkmark catches it with
	// edgeKind==conservative and exact (parentPtr, fieldOffset, objPtr).
	cmTestArmClearMark(childAddr, captureOnly)
	_ = scrubStack(4)
	runtime.GC()

	var v [8]uint64
	cmTestReadViolation(&v)
	var cm2, objs2, typed2, cons2, viol2 uint64
	cmReadStats(&cm2, &objs2, &typed2, &cons2, &viol2)
	fmt.Printf("METRIC gcCheckmarkCycles=%d conservativeEdges=%d violations=%d objPtr=%d rawPtr=%d parentPtr=%d fieldOffset=%d rootKind=%d edgeKind=%d faultClearApplied=%d wantObj=%d wantParent=%d wantOffset=%d\n",
		cm2, cons2, v[0], v[1], v[2], v[3], v[4], v[5], v[6], v[7]&1, uint64(childAddr), uint64(uintptr(consParent)), uint64(targetOff))
}

func main() {
	if len(os.Args) < 2 {
		panic("usage: prog <stress|neg-capture|neg-abort|overmark|conservative-capture|conservative-abort>")
	}
	switch os.Args[1] {
	case "stress":
		runStress()
	case "neg-capture":
		runNegTyped(true)
	case "neg-abort":
		runNegTyped(false)
	case "overmark":
		runOvermark()
	case "conservative-capture":
		runConservative(true)
	case "conservative-abort":
		runConservative(false)
	default:
		panic("unknown mode: " + os.Args[1])
	}
}
`
