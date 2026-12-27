package pgo

import (
	"bytes"
	"math"
	"os"
	"path/filepath"
	"runtime/pprof"
	"strings"
	"testing"
	"time"
)

func TestParseSyntheticRawAndGzipped(t *testing.T) {
	spec := SyntheticSpec{
		Samples: []SyntheticSample{
			{
				// main.main:20 -> example.com/lib.HotWork:45 -> example.com/lib.(*Acc).Add:12
				Frames: []SyntheticFrame{
					{FuncName: "example.com/lib.(*Acc).Add", Line: 12},
					{FuncName: "example.com/lib.HotWork", Line: 45},
					{FuncName: "main.main", Line: 20},
				},
				Value: 800,
			},
			{
				// Second call site in main.main:30 -> example.com/lib.HotWork (cold!)
				Frames: []SyntheticFrame{
					{FuncName: "example.com/lib.HotWork", Line: 40},
					{FuncName: "main.main", Line: 30},
				},
				Value: 5,
			},
			{
				// Cold helper
				Frames: []SyntheticFrame{
					{FuncName: "main.coldHelper", Line: 99},
					{FuncName: "main.main", Line: 50},
				},
				Value: 195,
			},
		},
	}

	for _, gzipped := range []bool{false, true} {
		spec.Gzip = gzipped
		raw, err := EncodeSynthetic(spec)
		if err != nil {
			t.Fatalf("EncodeSynthetic(gzip=%v): %v", gzipped, err)
		}
		prof, err := ParseBytes(raw)
		if err != nil {
			t.Fatalf("ParseBytes(gzip=%v): %v", gzipped, err)
		}
		if prof.TotalWeight != 1000 {
			t.Fatalf("TotalWeight = %d, want 1000", prof.TotalWeight)
		}
		if prof.SampleType != "cpu/nanoseconds" {
			t.Fatalf("SampleType = %q, want cpu/nanoseconds", prof.SampleType)
		}

		// Method canonicalization: gc "example.com/lib.(*Acc).Add" matches LLGo "(*example.com/lib.Acc).Add".
		if got := prof.EdgeWeight("example.com/lib.HotWork", "(*example.com/lib.Acc).Add"); got != 800 {
			t.Fatalf("canonical method EdgeWeight = %d, want 800", got)
		}
		if got := prof.FuncSelfFraction("(*example.com/lib.Acc).Add"); math.Abs(got-0.8) > 1e-9 {
			t.Fatalf("Acc.Add SelfFraction = %v, want 0.8", got)
		}
		if got := prof.FuncCumFraction("main.main"); math.Abs(got-1.0) > 1e-9 {
			t.Fatalf("main.main CumFraction = %v, want 1.0", got)
		}

		// Line-specific call site disambiguation: line 20 is 80%, line 30 is 0.5%.
		if got := prof.CallSiteFraction("main.main", 20, "example.com/lib.HotWork"); math.Abs(got-0.8) > 1e-9 {
			t.Fatalf("line 20 CallSiteFraction = %v, want 0.8", got)
		}
		if got := prof.CallSiteFraction("main.main", 30, "example.com/lib.HotWork"); math.Abs(got-0.005) > 1e-9 {
			t.Fatalf("line 30 CallSiteFraction = %v, want 0.005", got)
		}
		// Unsampled call site line 77 in main.main must NOT inherit line 20's weight.
		if got := prof.CallSiteWeight("main.main", 77, "example.com/lib.HotWork"); got != 0 {
			t.Fatalf("unsampled line 77 CallSiteWeight = %d, want 0", got)
		}
		if !prof.HasHotCalleeInPkg("example.com/lib") {
			t.Fatal("expected example.com/lib to be marked hot")
		}
		if prof.HasHotCalleeInPkg("example.com/cold") {
			t.Fatal("unexpected hot package example.com/cold")
		}
	}
}

func TestParseRealRuntimePprofCPUProfile(t *testing.T) {
	var buf bytes.Buffer
	if err := pprof.StartCPUProfile(&buf); err != nil {
		t.Skipf("StartCPUProfile unavailable: %v", err)
	}
	// Burn CPU briefly so runtime/pprof captures at least one valid sample or header.
	deadline := time.Now().Add(40 * time.Millisecond)
	var acc uint64
	for time.Now().Before(deadline) {
		for i := uint64(0); i < 10000; i++ {
			acc += i*31 ^ (acc >> 3)
		}
	}
	pprof.StopCPUProfile()
	if acc == 0 {
		t.Log("zero acc")
	}

	prof, err := Parse(&buf)
	if err != nil {
		t.Fatalf("Parse(real runtime/pprof CPU profile): %v", err)
	}
	if prof.SampleType != "cpu/nanoseconds" && prof.SampleType != "samples/count" {
		t.Fatalf("unexpected SampleType %q", prof.SampleType)
	}
}

func TestParseErrorsAndEmptyProfile(t *testing.T) {
	// Empty CPU profile (valid header, 0 samples) succeeds cleanly.
	emptyRaw, err := EncodeSynthetic(SyntheticSpec{SampleType: "samples", SampleUnit: "count"})
	if err != nil {
		t.Fatal(err)
	}
	prof, err := ParseBytes(emptyRaw)
	if err != nil {
		t.Fatalf("empty CPU profile failed: %v", err)
	}
	if prof.TotalWeight != 0 || prof.IsHotEdge("main.a", 0, "main.b", 0) {
		t.Fatalf("unexpected non-empty profile: %+v", prof)
	}

	// Non-CPU heap profile is rejected.
	heapRaw, err := EncodeSynthetic(SyntheticSpec{SampleType: "alloc_objects", SampleUnit: "count"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseBytes(heapRaw); err == nil || !strings.Contains(err.Error(), "not a CPU profile") {
		t.Fatalf("expected non-CPU profile error, got %v", err)
	}

	// Corrupt payloads fail cleanly.
	for _, bad := range [][]byte{
		nil,
		[]byte("not a protobuf"),
		{0x1f, 0x8b, 0x08, 0x00, 0xff, 0xff}, // corrupt gzip
	} {
		if _, err := ParseBytes(bad); err == nil {
			t.Errorf("ParseBytes(%x) unexpectedly succeeded", bad)
		}
	}
}

func TestHotBudgetScalingAndRecursionDedup(t *testing.T) {
	raw, err := EncodeSynthetic(SyntheticSpec{
		Samples: []SyntheticSample{
			{
				// Recursive stack: main.rec appears twice in the same sample.
				Frames: []SyntheticFrame{
					{FuncName: "main.hotLeaf"},
					{FuncName: "main.rec"},
					{FuncName: "main.rec"},
					{FuncName: "main.entry"},
				},
				Value: 970,
			},
			{
				// Warm edge (2.5% of total -> between 1% and 5%).
				Frames: []SyntheticFrame{
					{FuncName: "main.warmLeaf"},
					{FuncName: "main.entry"},
				},
				Value: 25,
			},
			{
				// Cold edge (0.5% of total -> below 1% threshold).
				Frames: []SyntheticFrame{
					{FuncName: "main.coldLeaf"},
					{FuncName: "main.entry"},
				},
				Value: 5,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	prof, err := ParseBytes(raw)
	if err != nil {
		t.Fatal(err)
	}

	// Recursive sample must not double-count main.rec cum weight beyond TotalWeight.
	if got := prof.FuncCumFraction("main.rec"); math.Abs(got-0.97) > 1e-9 {
		t.Fatalf("main.rec CumFraction = %v, want 0.97", got)
	}

	// Hot edge (97%) gets full 4x budget (320).
	if b := prof.HotBudget("main.rec", 0, "main.hotLeaf", 80, 320); b != 320 {
		t.Fatalf("hotLeaf HotBudget = %d, want 320", b)
	}
	// Warm edge (2.5%) gets scaled budget between 2x (160) and 4x (320).
	warmB := prof.HotBudget("main.entry", 0, "main.warmLeaf", 80, 320)
	if warmB < 160 || warmB >= 320 {
		t.Fatalf("warmLeaf HotBudget = %d, want in [160, 320)", warmB)
	}
	// Cold edge (0.5%) stays at base budget 80.
	if b := prof.HotBudget("main.entry", 0, "main.coldLeaf", 80, 320); b != 80 {
		t.Fatalf("coldLeaf HotBudget = %d, want 80", b)
	}
}

func TestResolvePathModes(t *testing.T) {
	workDir := t.TempDir()
	mainDir := filepath.Join(workDir, "cmd", "app")
	if err := os.MkdirAll(mainDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Empty and "off" disable PGO.
	for _, m := range []string{"", "off", "OFF"} {
		p, enabled, err := ResolvePath(m, workDir, mainDir)
		if err != nil || enabled || p != "" {
			t.Fatalf("ResolvePath(%q) = (%q, %v, %v), want (\"\", false, nil)", m, p, enabled, err)
		}
	}

	// "auto" without default.pgo disables PGO without error.
	if p, enabled, err := ResolvePath("auto", workDir, mainDir); err != nil || enabled || p != "" {
		t.Fatalf("ResolvePath(auto, absent) = (%q, %v, %v), want (\"\", false, nil)", p, enabled, err)
	}

	// "auto" discovers default.pgo in main package directory.
	defPath := filepath.Join(mainDir, DefaultProfileFile)
	if err := os.WriteFile(defPath, []byte("stub"), 0o644); err != nil {
		t.Fatal(err)
	}
	if p, enabled, err := ResolvePath("auto", workDir, mainDir); err != nil || !enabled || p != defPath {
		t.Fatalf("ResolvePath(auto, present) = (%q, %v, %v), want (%q, true, nil)", p, enabled, err, defPath)
	}

	// Explicit relative path resolves against workDir.
	customPath := filepath.Join(workDir, "cpu.pprof")
	if err := os.WriteFile(customPath, []byte("stub"), 0o644); err != nil {
		t.Fatal(err)
	}
	if p, enabled, err := ResolvePath("cpu.pprof", workDir, mainDir); err != nil || !enabled || p != customPath {
		t.Fatalf("ResolvePath(cpu.pprof) = (%q, %v, %v), want (%q, true, nil)", p, enabled, err, customPath)
	}

	// Missing explicit file returns clear error.
	if _, _, err := ResolvePath("missing.pprof", workDir, mainDir); err == nil {
		t.Fatal("expected error for missing explicit profile")
	}
}

func TestCanonicalSymbolAndPkgPath(t *testing.T) {
	if got := CanonicalSymbol("example.com/a/b.(*Widget).Run"); got != "(*example.com/a/b.Widget).Run" {
		t.Fatalf("CanonicalSymbol = %q", got)
	}
	for _, tc := range []struct {
		sym  string
		want string
	}{
		{"main.foo", "main"},
		{"example.com/a/b.Fn", "example.com/a/b"},
		{"(*example.com/a/b.Widget).Run", "example.com/a/b"},
		{"(example.com/a/b.Widget).Run", "example.com/a/b"},
		{"example.com/a/b.(*Widget).Run", "example.com/a/b"},
	} {
		if got := PkgPathFromSymbol(tc.sym); got != tc.want {
			t.Errorf("PkgPathFromSymbol(%q) = %q, want %q", tc.sym, got, tc.want)
		}
	}
}
