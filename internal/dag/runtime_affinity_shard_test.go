package dag

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

// TestRuntimeUnitAffinityShardingBalanceAndInlining compiles the real pure-Go
// runtime overlay CGU, partitions it with the production runtime_unit sharding
// options, and verifies:
//  1. Hot co-called subsystems (channels/select/rtMutex, scheduler/runq, GC,
//     netpoll/timers, maps/slices/strings) co-locate in the same shard;
//  2. All 8 code buckets are non-empty and reasonably balanced;
//  3. ShardPlan ContentHash matches MaterializeShard.ComputeHash() deterministically;
//  4. LLVM -O2 inlines intra-shard hot channel helpers (e.g. chansendTryLocked)
//     into runtime.chansend.
func TestRuntimeUnitAffinityShardingBalanceAndInlining(t *testing.T) {
	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{})
	if err != nil {
		t.Fatalf("toolchain.ResolveGo: %v", err)
	}
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:       spec,
		Freestanding: true,
		GCProfile:    "precise",
		Scheduler:    "stackless",
		GoVersion:    goTC.Version,
		GoMinor:      goTC.Minor,
	})
	if err != nil {
		t.Fatalf("overlay.Resolve: %v", err)
	}
	d := &Driver{}
	cgu, err := d.buildRuntimeUnitCGU(t.Context(), ps, spec, goTC, nil, build.Config{OptLevel: build.OptO2}, gc.ProfilePrecise, coro.ModeStackless, backend.Options{Target: spec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("buildRuntimeUnitCGU: %v", err)
	}

	opts := lir.ShardOptions{
		TargetShardWeight: 4096,
		SoloFuncWeight:    16384,
		MinFuncsToShard:   16,
		MaxShards:         8,
		FixedBuckets:      8,
	}
	plan, err := lir.PlanShards(cgu, opts)
	if err != nil {
		t.Fatalf("PlanShards: %v", err)
	}

	symBucket := make(map[string]int)
	var chanShard *lir.CGU
	codeBuckets := 0
	totalCodeWeight := 0
	maxCodeWeight := 0
	for i := range plan.NumShards() {
		entry := plan.Entry(i)
		sc, merr := lir.MaterializeShard(plan, i)
		if merr != nil {
			t.Fatalf("MaterializeShard(%d %s): %v", i, entry.ID, merr)
		}
		if sc.ComputeHash() != entry.ContentHash {
			t.Fatalf("shard %s hash mismatch", entry.ID)
		}
		if entry.Kind == lir.ShardBucket {
			t.Logf("shard %s bucket=%d funcs=%d weight=%d", entry.ID, entry.Bucket, entry.NumFuncs(), entry.Weight)
			codeBuckets++
			totalCodeWeight += entry.Weight
			if entry.Weight > maxCodeWeight {
				maxCodeWeight = entry.Weight
			}
			for _, fn := range sc.Funcs {
				if fn.NumBlocks() > 0 {
					symBucket[fn.Spec.Sym] = entry.Bucket
				}
			}
			if entry.Bucket == 0 {
				chanShard = sc
			}
		}
	}
	if codeBuckets != 8 {
		t.Fatalf("expected 8 non-empty runtime code buckets, got %d", codeBuckets)
	}
	if totalCodeWeight == 0 || maxCodeWeight*100/totalCodeWeight > 45 {
		t.Fatalf("runtime shard weights unbalanced: max=%d total=%d (%d%%)",
			maxCodeWeight, totalCodeWeight, maxCodeWeight*100/max(totalCodeWeight, 1))
	}

	mustCoLocate := [][]string{
		{"runtime.chansend", "runtime.chansendTryLocked", "runtime.chanrecvGo", "runtime.chanrecvTryLocked", "runtime.chanCopyElem", "(*runtime.rtMutex).lock", "(*runtime.rtMutex).unlock", "runtime.selectgo"},
		{"runtime.goready", "runtime.goreadyMode", "runtime.pRunqPut", "runtime.pRunqGet", "runtime.rtStepG"},
		{"runtime.gcAlloc", "runtime.gcAllocNoScan", "runtime.gcShade", "runtime.gcShadeRangeWords"},
		{"runtime.rtTimerNew", "runtime.rtTimerStop", "runtime.netpollPoll"},
		{"runtime.makemap", "runtime.growslice", "runtime.concatstrings", "runtime.memequal"},
	}
	for _, group := range mustCoLocate {
		firstBucket, ok := symBucket[group[0]]
		if !ok {
			t.Fatalf("missing runtime symbol %s in code buckets", group[0])
		}
		for _, sym := range group[1:] {
			b, exists := symBucket[sym]
			if !exists {
				t.Fatalf("missing runtime symbol %s in code buckets", sym)
			}
			if b != firstBucket {
				t.Fatalf("runtime symbol %s in bucket %d, want %d (same as %s)", sym, b, firstBucket, group[0])
			}
		}
	}

	// Verify real LLVM -O2 inlines chansendTryLocked into runtime.chansend inside shard 0.
	if chanShard == nil {
		t.Fatal("missing runtime channel affinity shard 0")
	}
	b, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer b.Close()
	if b.ClangPath() == "" || (b.ClangMajorVersion() > 0 && b.ClangMajorVersion() < 16) {
		return
	}
	ir, err := llvm.EmitIR(chanShard, backend.Options{Target: spec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR(chanShard): %v", err)
	}
	llPath := filepath.Join(t.TempDir(), "rt_chan.ll")
	if err := os.WriteFile(llPath, []byte(ir), 0o600); err != nil {
		t.Fatal(err)
	}
	optOut, err := exec.Command(
		b.ClangPath(), "-O2", "-S", "-emit-llvm", "-o", "-", llPath,
	).CombinedOutput()
	if err != nil {
		t.Fatalf("clang -O2 -emit-llvm failed: %v\n%s", err, string(optOut))
	}
	optIR := string(optOut)
	findFuncBody := func(sym string) string {
		pats := []string{`@"runtime.` + sym + `"(`, `@runtime.` + sym + `(`}
		for pos := 0; pos < len(optIR); {
			rel := strings.Index(optIR[pos:], "\ndefine ")
			if rel < 0 {
				break
			}
			lineStart := pos + rel + 1
			lineEnd := strings.IndexByte(optIR[lineStart:], '\n')
			if lineEnd < 0 {
				break
			}
			hdr := optIR[lineStart : lineStart+lineEnd]
			for _, pat := range pats {
				if strings.Contains(hdr, pat) {
					body := optIR[lineStart:]
					if end := strings.Index(body, "\n}\n"); end >= 0 {
						return body[:end]
					}
					return body
				}
			}
			pos = lineStart + lineEnd
		}
		return ""
	}
	hasCallTo := func(body, callee string) bool {
		for _, line := range strings.Split(body, "\n") {
			if strings.Contains(line, "call ") && strings.Contains(line, callee) {
				return true
			}
		}
		return false
	}
	csBody := findFuncBody("chansend")
	if csBody == "" {
		t.Fatalf("optimized IR missing runtime.chansend definition")
	}
	for _, inlinedCallee := range []string{
		`(*runtime.rtMutex).lock"`,
		"chansendFinish",
		"rtChanCurG",
	} {
		if hasCallTo(csBody, inlinedCallee) {
			t.Fatalf("LLVM -O2 failed to inline %s into runtime.chansend:\n%s", inlinedCallee, csBody)
		}
	}
	if !strings.Contains(csBody, "atomicrmw xchg ptr %p0, i32 0") {
		t.Fatalf("expected runtime.chansend fast path to inline (*runtime.rtMutex).unlock:\n%s", csBody)
	}
	crBody := findFuncBody("chanrecvGo")
	if crBody == "" {
		t.Fatalf("optimized IR missing runtime.chanrecvGo definition")
	}
	for _, inlinedCallee := range []string{
		`(*runtime.rtMutex).lock"`,
		"chanrecvFinish",
		"rtChanCurG",
	} {
		if hasCallTo(crBody, inlinedCallee) {
			t.Fatalf("LLVM -O2 failed to inline %s into runtime.chanrecvGo:\n%s", inlinedCallee, crBody)
		}
	}
	if !strings.Contains(crBody, "atomicrmw xchg ptr %p0, i32 0") {
		t.Fatalf("expected runtime.chanrecvGo fast path to inline (*runtime.rtMutex).unlock:\n%s", crBody)
	}
	csTryBody := findFuncBody("chansendTryLocked")
	if csTryBody == "" {
		t.Fatalf("optimized IR missing runtime.chansendTryLocked definition")
	}
	for _, inlinedCallee := range []string{`(*runtime.waitq).dequeue"`, "claimSudog", "completeSudog"} {
		if hasCallTo(csTryBody, inlinedCallee) {
			t.Fatalf("LLVM -O2 failed to inline %s into runtime.chansendTryLocked:\n%s", inlinedCallee, csTryBody)
		}
	}
}
