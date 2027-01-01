package main

import (
	"context"
	"debug/elf"
	"debug/pe"
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestSummarizeAndPercentiles(t *testing.T) {
	in := []float64{40, 10, 30, 20, 50}
	orig := slices.Clone(in)
	s := Summarize(in)
	if !slices.Equal(in, orig) {
		t.Fatalf("Summarize mutated input: got %v want %v", in, orig)
	}
	if s.Count != 5 || s.Min != 10 || s.Max != 50 || s.Median != 30 || s.Mean != 30 {
		t.Fatalf("unexpected odd summary: %+v", s)
	}
	if math.Abs(s.Q1-20) > 1e-9 || math.Abs(s.Q3-40) > 1e-9 || math.Abs(s.IQR-20) > 1e-9 {
		t.Fatalf("unexpected odd quartiles: %+v", s)
	}

	even := Summarize([]float64{10, 20, 30, 40})
	if even.Count != 4 || even.Median != 25 || even.Min != 10 || even.Max != 40 {
		t.Fatalf("unexpected even summary: %+v", even)
	}
	if math.Abs(even.Q1-17.5) > 1e-9 || math.Abs(even.Q3-32.5) > 1e-9 || math.Abs(even.IQR-15) > 1e-9 {
		t.Fatalf("unexpected even quartiles: %+v", even)
	}

	empty := Summarize(nil)
	if empty.Count != 0 || empty.Median != 0 {
		t.Fatalf("unexpected empty summary: %+v", empty)
	}
}

func TestABBAOrder(t *testing.T) {
	got2 := ABBAOrder(2, 2)
	want2 := []int{0, 1, 1, 0, 0, 1, 1, 0}
	if !slices.Equal(got2, want2) {
		t.Fatalf("ABBAOrder(2, 2) = %v, want %v", got2, want2)
	}

	got3 := ABBAOrder(3, 3)
	if len(got3) != 18 {
		t.Fatalf("ABBAOrder(3, 3) len = %d, want 18", len(got3))
	}
	// Verify every target appears identically often with identical sum of positions
	// (zero linear drift bias).
	var counts [3]int
	var posSum [3]int
	for pos, idx := range got3 {
		counts[idx]++
		posSum[idx] += pos
	}
	for i := range 3 {
		if counts[i] != 6 {
			t.Fatalf("target %d count = %d, want 6", i, counts[i])
		}
		if posSum[i] != posSum[0] {
			t.Fatalf("target %d position sum = %d, want %d (drift bias)", i, posSum[i], posSum[0])
		}
	}
}

func TestNormalizeRusageMaxRSS(t *testing.T) {
	if got := normalizeRusageMaxRSS("darwin", 1048576); got != 1048576 {
		t.Fatalf("darwin MaxRSS = %d, want 1048576", got)
	}
	if got := normalizeRusageMaxRSS("linux", 1024); got != 1048576 {
		t.Fatalf("linux MaxRSS = %d, want 1048576", got)
	}
	if got := normalizeRusageMaxRSS("linux", 0); got != 0 {
		t.Fatalf("zero MaxRSS = %d, want 0", got)
	}
}

func TestSectionClassifiersAndInspectBinary(t *testing.T) {
	machoCases := []struct {
		seg, name string
		want      sectionBucket
	}{
		{"__TEXT", "__text", bucketText},
		{"__TEXT", "__stubs", bucketText},
		{"__TEXT", "__const", bucketROData},
		{"__TEXT", "__cstring", bucketROData},
		{"__TEXT", "__llgo_pcln", bucketPCLNMeta},
		{"__TEXT", "__llgo_pcln_data", bucketPCLNMeta},
		{"__TEXT", "__llgo_pcln_str", bucketPCLNMeta},
		{"__TEXT", "__gopclntab", bucketPCLNMeta},
		{"__TEXT", "__unwind_info", bucketPCLNMeta},
		{"__TEXT", "__eh_frame", bucketPCLNMeta},
		{"__DATA_CONST", "__const", bucketROData},
		{"__DATA_CONST", "__go_type", bucketROData},
		{"__DATA_CONST", "__go_func", bucketPCLNMeta},
		{"__DATA", "__data", bucketData},
		{"__DATA", "__noptrdata", bucketData},
		{"__DATA", "__go_buildinfo", bucketPCLNMeta},
		{"__DATA", "__bss", bucketBSS},
		{"__DATA", "__common", bucketBSS},
		{"__DWARF", "__debug_info", bucketIgnore},
	}
	for _, tc := range machoCases {
		if got := classifyMachOSection(tc.seg, tc.name); got != tc.want {
			t.Errorf("classifyMachOSection(%q, %q) = %v, want %v", tc.seg, tc.name, got, tc.want)
		}
	}

	elfCases := []struct {
		name  string
		flags elf.SectionFlag
		typ   elf.SectionType
		want  sectionBucket
	}{
		{".text", elf.SHF_ALLOC | elf.SHF_EXECINSTR, elf.SHT_PROGBITS, bucketText},
		{".rodata", elf.SHF_ALLOC, elf.SHT_PROGBITS, bucketROData},
		{".data", elf.SHF_ALLOC | elf.SHF_WRITE, elf.SHT_PROGBITS, bucketData},
		{".bss", elf.SHF_ALLOC | elf.SHF_WRITE, elf.SHT_NOBITS, bucketBSS},
		{".gopclntab", elf.SHF_ALLOC, elf.SHT_PROGBITS, bucketPCLNMeta},
		{".llgo_pcln", elf.SHF_ALLOC, elf.SHT_PROGBITS, bucketPCLNMeta},
		{".eh_frame", elf.SHF_ALLOC, elf.SHT_PROGBITS, bucketPCLNMeta},
		{".debug_info", 0, elf.SHT_PROGBITS, bucketIgnore},
	}
	for _, tc := range elfCases {
		if got := classifyELFSection(tc.name, tc.flags, tc.typ); got != tc.want {
			t.Errorf("classifyELFSection(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}

	if got := classifyPESection(".text", pe.IMAGE_SCN_CNT_CODE); got != bucketText {
		t.Errorf("classifyPESection(.text) = %v, want bucketText", got)
	}
	if got := classifyPESection(".pdata", pe.IMAGE_SCN_CNT_INITIALIZED_DATA); got != bucketPCLNMeta {
		t.Errorf("classifyPESection(.pdata) = %v, want bucketPCLNMeta", got)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bd, err := InspectBinary(exe)
	if err != nil {
		t.Fatalf("InspectBinary(%s): %v", exe, err)
	}
	if bd.FileBytes == 0 || bd.TextBytes == 0 || bd.Format == "" {
		t.Fatalf("unexpected InspectBinary result on test exe: %+v", bd)
	}
}

func TestParseCLIAndDims(t *testing.T) {
	cfg, err := parseCLI([]string{
		"--dims=web,compute",
		"--rounds=5",
		"--llgo=/tmp/llgo",
		"--go=/usr/bin/go",
		"--clang=/usr/bin/clang",
		"--json-out=out.json",
		"--md-out=out.md",
		"--include-selfhost",
	})
	if err != nil {
		t.Fatalf("parseCLI valid flags failed: %v", err)
	}
	if !slices.Equal(cfg.dims, []string{"web", "compute"}) {
		t.Fatalf("dims = %v, want [web compute]", cfg.dims)
	}
	if cfg.rounds != 5 || !cfg.includeSelfHost || cfg.jsonOut != "out.json" || cfg.mdOut != "out.md" {
		t.Fatalf("unexpected config: %+v", cfg)
	}

	allCfg, err := parseCLI([]string{"--dims=all"})
	if err != nil || !slices.Equal(allCfg.dims, validDims) {
		t.Fatalf("parseCLI --dims=all: cfg=%+v err=%v", allCfg, err)
	}

	if _, err := parseCLI([]string{"--dims=invalid"}); err == nil {
		t.Fatal("expected error for invalid dimension")
	}
	if _, err := parseCLI([]string{"--rounds=0"}); err == nil {
		t.Fatal("expected error for --rounds=0")
	}
}

func TestReportJSONAndMarkdownFormatting(t *testing.T) {
	rep := &Report{
		Environment: EnvInfo{
			TimestampUTC: "2026-12-31T00:00:00Z",
			GitCommit:    "5f03ae41b6",
			GOOS:         "darwin",
			GOARCH:       "arm64",
			OSVersion:    "Darwin 27.0.0 arm64",
			CPUModel:     "Apple M4 Max",
			NumCPU:       16,
			RAMGiB:       128,
			GoVersion:    "go version go1.27.4 darwin/arm64",
			LLGoVersion:  "llgo version v1.2.0",
			ClangVersion: "Homebrew clang version 23.1.7",
		},
		Methodology: Methodology{
			Rounds:         3,
			SamplesPerCase: 6,
			Order:          "paired ABBA",
			IsolatedCaches: true,
			PinnedFlags: map[string]string{
				"web_llgo":     "llgo build -O2 -ldflags=\"-s -w\"",
				"compute_llgo": "llgo build -O3",
			},
		},
		Dimensions: validDims,
		Web: &WebResult{
			Requests: 2000,
			Warmup:   200,
			Workers:  8,
			Go: WebTargetResult{
				ReqPerSec:   Summarize([]float64{25000, 26000, 25500, 25800}),
				NSPerOp:     Summarize([]float64{39000, 38500, 39200, 38800}),
				P99NS:       Summarize([]float64{450000, 460000, 455000, 452000}),
				MaxRSSBytes: Summarize([]float64{20 << 20, 21 << 20, 20 << 20, 21 << 20}),
				Binary:      BinaryBreakdown{Format: "macho", FileBytes: 6 << 20},
				Checksum:    0xdeadbeef,
			},
			LLGo: WebTargetResult{
				ReqPerSec:   Summarize([]float64{27000, 27500, 27200, 27400}),
				NSPerOp:     Summarize([]float64{36500, 36200, 36800, 36400}),
				P99NS:       Summarize([]float64{410000, 415000, 412000, 411000}),
				MaxRSSBytes: Summarize([]float64{18 << 20, 19 << 20, 18 << 20, 19 << 20}),
				Binary:      BinaryBreakdown{Format: "macho", FileBytes: 5 << 20},
				Checksum:    0xdeadbeef,
			},
		},
		Compute: []ComputeCaseResult{
			{
				Name:        "nbody",
				Category:    "compute",
				Unit:        "ns/step",
				Ops:         5000000,
				Checksum:    -169087,
				Go:          Summarize([]float64{35.0, 35.2, 35.1, 35.3}),
				LLGo:        Summarize([]float64{20.0, 20.1, 20.2, 20.0}),
				Clang:       Summarize([]float64{19.8, 20.0, 19.9, 20.1}),
				LLGoToGo:    20.05 / 35.15,
				LLGoToClang: 20.05 / 19.95,
			},
		},
		Size: []SizeCaseResult{
			{
				Name:     "hello",
				Category: "minimal",
				Variants: map[string]SizeVariant{
					"go":       {Toolchain: "go", Breakdown: BinaryBreakdown{Format: "macho", FileBytes: 1200000, TextBytes: 600000, RODataBytes: 100000, DataBytes: 50000, PCLNMetaBytes: 400000}},
					"llgo_o2":  {Toolchain: "llgo", Breakdown: BinaryBreakdown{Format: "macho", FileBytes: 50120, TextBytes: 200, RODataBytes: 100, DataBytes: 64, PCLNMetaBytes: 300}},
					"llgo_oz":  {Toolchain: "llgo", Breakdown: BinaryBreakdown{Format: "macho", FileBytes: 50120, TextBytes: 200, RODataBytes: 100, DataBytes: 64, PCLNMetaBytes: 300}},
					"clang_o3": {Toolchain: "clang", Breakdown: BinaryBreakdown{Format: "macho", FileBytes: 33432, TextBytes: 64, RODataBytes: 32, DataBytes: 16, PCLNMetaBytes: 88}},
				},
			},
		},
		Build: []BuildCaseResult{
			{
				Name:        "cold_hello",
				Description: "Empty-cache cold build (hello / println)",
				GoMS:        Summarize([]float64{1100, 1150, 1120, 1140}),
				LLGoMS:      Summarize([]float64{1200, 1250, 1210, 1230}),
				LLGoToGo:    1220.0 / 1130.0,
			},
		},
	}

	rawJSON, err := MarshalJSONReport(rep)
	if err != nil {
		t.Fatalf("MarshalJSONReport: %v", err)
	}
	var decoded Report
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatalf("json.Unmarshal round-trip: %v", err)
	}
	if decoded.Environment.GitCommit != "5f03ae41b6" || decoded.Web == nil || len(decoded.Compute) != 1 || len(decoded.Size) != 1 || len(decoded.Build) != 1 {
		t.Fatalf("unexpected decoded report: %+v", decoded)
	}

	md := RenderMarkdown(rep)
	for _, want := range []string{
		"# LLGo 4-Dimension Real-World Benchmark Report",
		"go version go1.27.4 darwin/arm64",
		"Homebrew clang version 23.1.7",
		"Dimension 1: Real Web / JSON / Template Service",
		"Dimension 2: Compute and C FFI Interop",
		"Dimension 3: Binary Size Spectrum (Stripped)",
		"Section Breakdown (Mach-O / ELF)",
		"Dimension 4: Build Speed (Isolated Caches)",
		"Throughput (req/s, higher better)",
		"P99 Latency (us, lower better)",
		"MaxRSS (MiB, lower better)",
		"`nbody`",
		"`hello`",
		"`cold_hello`",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("Markdown report missing %q:\n%s", want, md)
		}
	}
	for i := 0; i < len(md); i++ {
		if md[i] > 127 {
			t.Errorf("Markdown report contains non-ASCII byte 0x%x at offset %d", md[i], i)
			break
		}
	}
}

func TestBenchmarkFixturesCompileAndSmoke(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping realworld fixture smoke in -short mode")
	}
	if runtime.GOOS == "js" || runtime.GOOS == "wasip1" {
		t.Skip("skipping host fixture compilation on wasm")
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go binary not in PATH")
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root, err := FindRepoRoot(wd)
	if err != nil {
		t.Fatalf("FindRepoRoot: %v", err)
	}
	layout := RepoLayout{Root: root}

	// Verify all reused and local fixture files exist.
	for _, p := range []string{
		layout.HelloGo(),
		layout.FmtConstGo(),
		layout.WebServiceGo(),
		layout.NetHTTPClientGo(),
		layout.JsonFmtGo(),
		layout.CFile("bench_clock.h"),
		layout.CFile("hello.c"),
		layout.CFile("fmt_const.c"),
	} {
		if !fileExists(p) {
			t.Fatalf("missing fixture file: %s", p)
		}
	}

	ctx := context.Background()
	tmpDir := t.TempDir()

	// 1. Compile and smoke-test pure-Go web, size, and build fixtures.
	pureGoCases := []struct {
		name      string
		src       string
		runArgs   []string
		wantSub   string
		checkJSON bool
	}{
		{"hello", layout.HelloGo(), nil, "Hello, world", false},
		{"fmt_const", layout.FmtConstGo(), nil, "Hello, world", false},
		{"net_http_client", layout.NetHTTPClientGo(), nil, "usage: net_http_client <url>", false},
		{"jsonfmt", layout.JsonFmtGo(), nil, "ok:1:telemetry:3", false},
		{"webservice", layout.WebServiceGo(), []string{"-requests=8", "-warmup=2", "-workers=2"}, `"requests":8`, true},
	}
	for _, tc := range pureGoCases {
		modDir := filepath.Join(tmpDir, "go_"+tc.name)
		if err := PrepareGoModule(modDir, "example.com/test_"+tc.name, map[string]string{"main.go": tc.src}); err != nil {
			t.Fatalf("prepare %s: %v", tc.name, err)
		}
		bin := nativeExePath(filepath.Join(tmpDir, "bin_"+tc.name))
		if _, err := RunCommand(ctx, modDir, os.Environ(), goBin, "build", "-o", bin, "."); err != nil {
			t.Fatalf("go build %s: %v", tc.name, err)
		}
		res, err := RunCommand(ctx, tmpDir, os.Environ(), bin, tc.runArgs...)
		if err != nil {
			t.Fatalf("smoke run %s: %v", tc.name, err)
		}
		combined := res.Stdout + res.Stderr
		if !strings.Contains(combined, tc.wantSub) {
			t.Fatalf("smoke %s output %q missing %q", tc.name, combined, tc.wantSub)
		}
		if tc.checkJSON {
			var ws webRunOutput
			if err := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &ws); err != nil {
				t.Fatalf("smoke %s invalid JSON %q: %v", tc.name, res.Stdout, err)
			}
			if ws.Requests != 8 || ws.Checksum == 0 {
				t.Fatalf("smoke %s unexpected summary: %+v", tc.name, ws)
			}
		}
	}

	// 2. Compile and smoke-test Dim 2 compute & CGo fixtures (plus C parity if clang is present).
	cgoEnabled := false
	if res, err := RunCommand(ctx, root, os.Environ(), goBin, "env", "CGO_ENABLED"); err == nil && strings.TrimSpace(res.Stdout) == "1" {
		cgoEnabled = true
	}
	clangBin, _ := exec.LookPath("clang")

	smokeN := map[string]string{
		"nbody":                "-n=100",
		"bsearch_1m":           "-n=1000",
		"fib":                  "-n=12",
		"ffi_call_nonblocking": "-n=1000",
		"export_callback":      "-n=1000",
	}
	for _, sp := range computeSpecs(layout) {
		if sp.category == "ffi" && (!cgoEnabled || runtime.GOOS == "windows") {
			continue
		}
		modDir := filepath.Join(tmpDir, "comp_"+sp.name)
		if err := PrepareGoModule(modDir, "example.com/test_"+sp.name, sp.goFiles); err != nil {
			t.Fatalf("prepare compute %s: %v", sp.name, err)
		}
		goOutBin := nativeExePath(filepath.Join(tmpDir, "comp_"+sp.name+"_go"))
		if _, err := RunCommand(ctx, modDir, os.Environ(), goBin, "build", "-o", goOutBin, "."); err != nil {
			t.Fatalf("go build compute %s: %v", sp.name, err)
		}
		resGo, err := RunCommand(ctx, tmpDir, os.Environ(), goOutBin, smokeN[sp.name])
		if err != nil {
			t.Fatalf("smoke compute %s (go): %v", sp.name, err)
		}
		var outGo computeRunOutput
		if err := json.Unmarshal([]byte(strings.TrimSpace(resGo.Stdout)), &outGo); err != nil {
			t.Fatalf("parse compute %s (go): %v", sp.name, err)
		}

		if clangBin != "" && runtime.GOOS != "windows" {
			cOutBin := nativeExePath(filepath.Join(tmpDir, "comp_"+sp.name+"_clang"))
			if err := CompileClangC(ctx, clangBin, filepath.Join(tmpDir, "c_"+sp.name), layout.CDir(), sp.cFiles, cOutBin, false); err != nil {
				t.Fatalf("clang build compute %s: %v", sp.name, err)
			}
			resC, err := RunCommand(ctx, tmpDir, os.Environ(), cOutBin, smokeN[sp.name])
			if err != nil {
				t.Fatalf("smoke compute %s (clang): %v", sp.name, err)
			}
			var outC computeRunOutput
			if err := json.Unmarshal([]byte(strings.TrimSpace(resC.Stdout)), &outC); err != nil {
				t.Fatalf("parse compute %s (clang): %v", sp.name, err)
			}
			if outGo.Checksum != outC.Checksum {
				t.Fatalf("compute %s checksum mismatch: go=%d clang=%d", sp.name, outGo.Checksum, outC.Checksum)
			}
		}
	}
}
