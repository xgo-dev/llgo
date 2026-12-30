package dag

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/target"
)

func TestTraceRecorderMetadataLanesAndFlows(t *testing.T) {
	t.Parallel()

	tr := newTraceRecorderWithLanes(true, 3)

	// Verify metadata events emitted at creation.
	events := tr.snapshotEvents()
	var (
		hasProc  bool
		hasCoord bool
		workers  = make(map[int]string)
	)
	for _, ev := range events {
		if ev.Ph != "M" {
			continue
		}
		if ev.Name == "process_name" && ev.Args["name"] == "llgo" {
			hasProc = true
		}
		if ev.Name == "thread_name" {
			name, _ := ev.Args["name"].(string)
			if ev.TID == 0 && name == "coordinator" {
				hasCoord = true
			}
			if ev.TID > 0 {
				workers[ev.TID] = name
			}
		}
	}
	if !hasProc || !hasCoord {
		t.Fatalf("missing process/coordinator metadata: proc=%v coord=%v", hasProc, hasCoord)
	}
	for lane := 1; lane <= 3; lane++ {
		want := "worker " + string(rune('0'+lane))
		if workers[lane] != want {
			t.Fatalf("worker lane %d metadata = %q, want %q", lane, workers[lane], want)
		}
	}

	// Acquire/release within capacity strictly stays in 1..3 and emits valid flow pairs.
	t0 := time.Now()
	l1 := tr.acquireLane()
	l2 := tr.acquireLane()
	if l1 < 1 || l1 > 3 || l2 < 1 || l2 > 3 || l1 == l2 {
		t.Fatalf("unexpected lanes l1=%d l2=%d", l1, l2)
	}
	frontRef := tr.recordSpan("stage2:pkg/a", "stage2", l1, t0, t0.Add(20*time.Millisecond), map[string]any{"pkg": "pkg/a"})
	tr.releaseLane(l1)

	ipaRef := tr.recordSpan("ipa", "stage3", 0, t0.Add(20*time.Millisecond), t0.Add(30*time.Millisecond), nil)
	tr.recordFlow(frontRef, ipaRef)

	cgRef := tr.recordSpan("llvm:pkg/a", "stage7", l2, t0.Add(30*time.Millisecond), t0.Add(80*time.Millisecond), map[string]any{"pkg": "pkg/a"})
	tr.recordFlow(ipaRef, cgRef)
	tr.releaseLane(l2)

	linkLane := tr.acquireLane()
	linkRef := tr.recordSpan("link", "stage7", linkLane, t0.Add(80*time.Millisecond), t0.Add(100*time.Millisecond), nil)
	tr.recordFlow(cgRef, linkRef)
	tr.releaseLane(linkLane)

	tracePath := filepath.Join(t.TempDir(), "trace.json")
	if err := tr.writeFile(tracePath); err != nil {
		t.Fatalf("writeFile: %v", err)
	}
	raw, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatalf("read trace: %v", err)
	}
	var doc TraceDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal trace: %v", err)
	}

	starts := make(map[uint64]TraceEvent)
	ends := make(map[uint64]TraceEvent)
	for _, ev := range doc.TraceEvents {
		switch ev.Ph {
		case "s":
			if ev.ID == 0 {
				t.Fatalf("flow start missing id: %+v", ev)
			}
			if _, dup := starts[ev.ID]; dup {
				t.Fatalf("duplicate flow start id %d", ev.ID)
			}
			starts[ev.ID] = ev
		case "f":
			if ev.ID == 0 || ev.BP != "e" {
				t.Fatalf("invalid flow end event: %+v", ev)
			}
			if _, dup := ends[ev.ID]; dup {
				t.Fatalf("duplicate flow end id %d", ev.ID)
			}
			ends[ev.ID] = ev
		}
	}
	if len(starts) != 3 || len(ends) != 3 {
		t.Fatalf("expected 3 paired flow arrows, got starts=%d ends=%d", len(starts), len(ends))
	}
	for id, sEv := range starts {
		fEv, ok := ends[id]
		if !ok {
			t.Fatalf("flow start id=%d missing matching end", id)
		}
		if sEv.Name != fEv.Name {
			t.Fatalf("flow id=%d name mismatch: %q vs %q", id, sEv.Name, fEv.Name)
		}
		if fEv.TS < sEv.TS {
			t.Fatalf("flow id=%d goes backward in time: start=%d end=%d", id, sEv.TS, fEv.TS)
		}
	}
}

func TestTraceRecorderConcurrentRaceAndOverflow(t *testing.T) {
	t.Parallel()

	tr := newTraceRecorderWithLanes(true, 4)
	var wg sync.WaitGroup
	// Launch more concurrent callers than fixed lanes to verify overflow lanes
	// never deadlock and remain race-free under -race.
	for i := range 24 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			lane := tr.acquireLane()
			start := time.Now()
			time.Sleep(time.Millisecond)
			end := time.Now()
			ref1 := tr.recordSpan("work", "codegen", lane, start, end, map[string]any{"idx": idx})
			tr.releaseLane(lane)

			lane2 := tr.acquireLane()
			ref2 := tr.recordSpan("next", "link", lane2, end, end.Add(time.Millisecond), nil)
			tr.recordFlow(ref1, ref2)
			tr.releaseLane(lane2)
		}(i)
	}
	wg.Wait()

	// All fixed lanes 1..4 must be returned to the channel.
	seen := make(map[int]bool)
	for range 4 {
		lane := tr.acquireLane()
		if lane < 1 || lane > 4 || seen[lane] {
			t.Fatalf("expected fixed lane 1..4 after release, got %d (seen=%v)", lane, seen)
		}
		seen[lane] = true
	}
	for lane := range seen {
		tr.releaseLane(lane)
	}

	summary := AnalyzeTrace(tr.snapshotEvents())
	if summary.WorkerLanes != 4 {
		t.Fatalf("WorkerLanes = %d, want 4 (aux overflow must not inflate nominal lanes)", summary.WorkerLanes)
	}
	if summary.PeakConcurrency < 2 {
		t.Fatalf("PeakConcurrency = %d, want >= 2", summary.PeakConcurrency)
	}
}

func TestAnalyzeTraceMetricsAndFileFormats(t *testing.T) {
	t.Parallel()

	// 4 worker lanes over a 1000ms wall window [0, 1000ms]:
	// - [0, 100ms): coordinator load (0 workers active -> zero gap 100ms, idle gap starts)
	// - [100ms, 500ms): 4 workers active (100% saturated for 400ms -> 1600ms worker-time)
	// - [500ms, 800ms): 1 worker active (active=1 < 4/2=2 -> idle gap 300ms, 300ms worker-time)
	// - [800ms, 1000ms): 0 workers active (coordinator tail -> zero gap 200ms, idle gap continues -> total 500ms!)
	ms := func(v int64) int64 { return v * 1000 }
	events := []TraceEvent{
		{Name: "process_name", Ph: "M", PID: 1, TID: 0, Args: map[string]any{"name": "llgo", "workers": 4}},
		{Name: "thread_name", Ph: "M", PID: 1, TID: 0, Args: map[string]any{"name": "coordinator"}},
		{Name: "thread_name", Ph: "M", PID: 1, TID: 1, Args: map[string]any{"name": "worker 1"}},
		{Name: "thread_name", Ph: "M", PID: 1, TID: 2, Args: map[string]any{"name": "worker 2"}},
		{Name: "thread_name", Ph: "M", PID: 1, TID: 3, Args: map[string]any{"name": "worker 3"}},
		{Name: "thread_name", Ph: "M", PID: 1, TID: 4, Args: map[string]any{"name": "worker 4"}},
		{Name: "build", Cat: "pipeline", Ph: "X", PID: 1, TID: 0, TS: ms(0), Dur: ms(1000)},
		{Name: "load", Cat: "stage0", Ph: "X", PID: 1, TID: 0, TS: ms(0), Dur: ms(100)},
		{Name: "llvm:w1", Cat: "stage7", Ph: "X", PID: 1, TID: 1, TS: ms(100), Dur: ms(700)},
		{Name: "llvm:w2", Cat: "stage7", Ph: "X", PID: 1, TID: 2, TS: ms(100), Dur: ms(400)},
		{Name: "llvm:w3", Cat: "stage7", Ph: "X", PID: 1, TID: 3, TS: ms(100), Dur: ms(400)},
		{Name: "llvm:w4", Cat: "stage7", Ph: "X", PID: 1, TID: 4, TS: ms(100), Dur: ms(400)},
		{Name: "finalize", Cat: "stage7", Ph: "X", PID: 1, TID: 0, TS: ms(800), Dur: ms(200)},
	}

	got := AnalyzeTrace(events)
	if got.WallTime != 1000*time.Millisecond {
		t.Fatalf("WallTime = %v, want 1s", got.WallTime)
	}
	if got.WorkerLanes != 4 {
		t.Fatalf("WorkerLanes = %d, want 4", got.WorkerLanes)
	}
	// Total active = 700 + 400 + 400 + 400 = 1900ms.
	if got.TotalWorkerActiveTime != 1900*time.Millisecond {
		t.Fatalf("TotalWorkerActiveTime = %v, want 1.9s", got.TotalWorkerActiveTime)
	}
	wantPct := 1900.0 / (1000.0 * 4.0) * 100.0 // 47.5%
	if math.Abs(got.CPUUtilizationPct-wantPct) > 0.001 {
		t.Fatalf("CPUUtilizationPct = %.4f, want %.4f", got.CPUUtilizationPct, wantPct)
	}
	if got.PeakConcurrency != 4 {
		t.Fatalf("PeakConcurrency = %d, want 4", got.PeakConcurrency)
	}
	if got.LongestIdleGap != 500*time.Millisecond {
		t.Fatalf("LongestIdleGap = %v, want 500ms", got.LongestIdleGap)
	}
	if got.LongestZeroWorkerGap != 200*time.Millisecond {
		t.Fatalf("LongestZeroWorkerGap = %v, want 200ms", got.LongestZeroWorkerGap)
	}
	if len(got.TopCriticalSpans) != 5 {
		t.Fatalf("TopCriticalSpans len = %d, want 5", len(got.TopCriticalSpans))
	}
	if got.TopCriticalSpans[0].Name != "llvm:w1" || got.TopCriticalSpans[0].Duration != 700*time.Millisecond {
		t.Fatalf("TopCriticalSpans[0] = %+v, want llvm:w1 700ms", got.TopCriticalSpans[0])
	}
	for _, sp := range got.TopCriticalSpans {
		if sp.Name == "build" {
			t.Fatalf("wrapper pipeline span %q should not appear in TopCriticalSpans", sp.Name)
		}
	}

	// Verify AnalyzeTraceFile reads both object format and array format.
	dir := t.TempDir()
	objPath := filepath.Join(dir, "obj.json")
	objRaw, err := json.Marshal(TraceDocument{TraceEvents: events})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(objPath, objRaw, 0o644); err != nil {
		t.Fatal(err)
	}
	fromObj, err := AnalyzeTraceFile(objPath)
	if err != nil {
		t.Fatalf("AnalyzeTraceFile(obj): %v", err)
	}
	if fromObj.WallTime != got.WallTime || fromObj.TotalWorkerActiveTime != got.TotalWorkerActiveTime {
		t.Fatalf("object file summary mismatch: got %+v, want %+v", fromObj, got)
	}

	arrPath := filepath.Join(dir, "arr.json")
	arrRaw, err := json.Marshal(events)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(arrPath, arrRaw, 0o644); err != nil {
		t.Fatal(err)
	}
	fromArr, err := AnalyzeTraceFile(arrPath)
	if err != nil {
		t.Fatalf("AnalyzeTraceFile(arr): %v", err)
	}
	if fromArr.WallTime != got.WallTime || fromArr.PeakConcurrency != got.PeakConcurrency {
		t.Fatalf("array file summary mismatch: got %+v, want %+v", fromArr, got)
	}
}

func TestDriverTestUnifiedChromeTraceFlowsAndLanes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX native testrun trace check requires unix")
	}
	if _, err := exec.LookPath("clang"); err != nil {
		t.Skip("clang not found on PATH")
	}
	spec, err := target.Resolve("", "", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	drv, err := NewDriver(DriverConfig{
		Backend:   be,
		CacheDir:  filepath.Join(t.TempDir(), "cache"),
		ClangPath: be.ClangPath(),
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	modDir := t.TempDir()
	writePkg := func(rel, body string) {
		full := filepath.Join(modDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writePkg("go.mod", "module example.com/tracetest\n\ngo 1.24\n")
	for _, pkg := range []string{"alpha", "beta", "gamma"} {
		writePkg(pkg+"/"+pkg+".go", "package "+pkg+"\nfunc Val() int { return 7 }\n")
		writePkg(pkg+"/"+pkg+"_test.go", "package "+pkg+"\nimport \"testing\"\nfunc TestVal(t *testing.T) { if Val() != 7 { t.Fatal(\"bad\") } }\n")
	}

	tracePath := filepath.Join(t.TempDir(), "unified_test_trace.json")
	var stdout bytes.Buffer
	results, err := drv.Test(context.Background(), build.Config{
		Dir:        modDir,
		Target:     spec,
		OptLevel:   build.OptO0,
		Jobs:       4,
		DebugTrace: tracePath,
		Test:       build.TestOptions{Stdout: &stdout},
	}, "./...")
	if err != nil {
		t.Fatalf("Driver.Test failed: %v\nstdout:\n%s", err, stdout.String())
	}
	if len(results) != 3 {
		t.Fatalf("got %d test results, want 3", len(results))
	}
	for _, r := range results {
		if !r.Passed {
			t.Fatalf("test %s failed:\n%s", r.PkgPath, r.Output)
		}
	}

	summary, err := AnalyzeTraceFile(tracePath)
	if err != nil {
		t.Fatalf("AnalyzeTraceFile: %v", err)
	}
	if summary.WorkerLanes != 4 {
		t.Fatalf("WorkerLanes = %d, want 4", summary.WorkerLanes)
	}
	if summary.WallTime <= 0 || summary.TotalWorkerActiveTime <= 0 || summary.PeakConcurrency < 2 {
		t.Fatalf("unexpected trace summary: %+v", summary)
	}

	raw, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatalf("read trace: %v", err)
	}
	var doc TraceDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode trace: %v", err)
	}
	starts := make(map[uint64]TraceEvent)
	ends := make(map[uint64]TraceEvent)
	var testExecCount int
	var linkToExecFlows int
	for _, ev := range doc.TraceEvents {
		switch ev.Ph {
		case "X":
			if ev.Cat == "test_exec" {
				testExecCount++
			}
		case "s":
			starts[ev.ID] = ev
		case "f":
			ends[ev.ID] = ev
			if ev.BP != "e" {
				t.Fatalf("flow end missing bp=e: %+v", ev)
			}
			if strings.Contains(ev.Name, "link:") && strings.Contains(ev.Name, "-> test_exec:") {
				linkToExecFlows++
			}
		}
	}
	if testExecCount != 3 {
		t.Fatalf("test_exec span count = %d, want 3", testExecCount)
	}
	if linkToExecFlows != 3 {
		t.Fatalf("link -> test_exec flow count = %d, want 3", linkToExecFlows)
	}
	if len(starts) != len(ends) || len(starts) == 0 {
		t.Fatalf("unbalanced flow events: starts=%d ends=%d", len(starts), len(ends))
	}
	for id := range starts {
		if _, ok := ends[id]; !ok {
			t.Fatalf("flow start id=%d missing matching end", id)
		}
	}
}
