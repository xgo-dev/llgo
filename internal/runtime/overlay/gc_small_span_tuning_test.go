package overlay_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

func TestGCCompactSmallSpanTuning(t *testing.T) {
	riscv32, err := target.Resolve("", "", "riscv32-none")
	if err != nil {
		t.Fatalf("target.Resolve(riscv32-none): %v", err)
	}
	bare := *riscv32
	bare.GC = "compact"
	bare.Scheduler = "cooperative"
	bare.Finalize()

	cases := []struct {
		name        string
		cfg         overlay.Config
		wantFile    string
		forbidFile  string
		wantBytes   string
		want4KSpans bool
		noTuning    bool
	}{
		{
			name: "baremetal_compact_gc",
			cfg: overlay.Config{
				Target:    &bare,
				GoMinor:   27,
				GCProfile: "compact",
			},
			wantFile:    "gc_span_tuning_baremetal.go",
			forbidFile:  "gc_span_tuning_other.go",
			wantBytes:   "gcCompactSmallSpanBytes uintptr = 4096",
			want4KSpans: true,
		},
		{
			name: "baremetal_conservative_gc",
			cfg: overlay.Config{
				Target:    &bare,
				GoMinor:   27,
				GCProfile: "conservative",
			},
			wantFile:    "gc_span_tuning_baremetal.go",
			forbidFile:  "gc_span_tuning_other.go",
			wantBytes:   "gcCompactSmallSpanBytes uintptr = 4096",
			want4KSpans: true,
		},
		{
			name: "baremetal_tiny_gc",
			cfg: overlay.Config{
				Target:    &bare,
				GoMinor:   27,
				GCProfile: "tiny",
			},
			wantFile:    "gc_span_tuning_baremetal.go",
			forbidFile:  "gc_span_tuning_other.go",
			wantBytes:   "gcCompactSmallSpanBytes uintptr = 4096",
			want4KSpans: true,
		},
		{
			name: "baremetal_precise_gc",
			cfg: overlay.Config{
				Target:    &bare,
				GoMinor:   27,
				GCProfile: "precise",
			},
			wantFile:    "gc_span_tuning_baremetal.go",
			forbidFile:  "gc_span_tuning_other.go",
			wantBytes:   "gcCompactSmallSpanBytes uintptr = 4096",
			want4KSpans: true,
		},
		{
			name: "baremetal_nogc",
			cfg: overlay.Config{
				Target:    &bare,
				GoMinor:   27,
				GCProfile: "none",
			},
			noTuning: true,
		},
		{
			name: "host_darwin_arm64",
			cfg: overlay.Config{
				Target:  &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
				GoMinor: 27,
			},
			wantFile:   "gc_span_tuning_other.go",
			forbidFile: "gc_span_tuning_baremetal.go",
			wantBytes:  "gcCompactSmallSpanBytes uintptr = 0",
		},
		{
			name: "wasip1_wasm",
			cfg: overlay.Config{
				Target:  &target.Spec{GOOS: "wasip1", GOARCH: "wasm"},
				GoMinor: 27,
			},
			wantFile:   "gc_span_tuning_other.go",
			forbidFile: "gc_span_tuning_baremetal.go",
			wantBytes:  "gcCompactSmallSpanBytes uintptr = 0",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ps, err := overlay.Resolve("runtime", tc.cfg)
			if err != nil {
				t.Fatalf("overlay.Resolve: %v", err)
			}
			src := make(map[string]string, len(ps.Sources))
			for _, sf := range ps.Sources {
				src[sf.Name] = string(sf.Src)
			}
			if tc.noTuning {
				for _, name := range []string{"gc_span_tuning_baremetal.go", "gc_span_tuning_other.go"} {
					if _, ok := src[name]; ok {
						t.Fatalf("unexpected tuning file %s for %s", name, tc.name)
					}
				}
				for _, name := range []string{"gc_heap.go", "gc_sweep.go", "gc_mcache.go"} {
					if _, ok := src[name]; ok {
						t.Fatalf("unexpected GC file %s for %s", name, tc.name)
					}
				}
				return
			}
			if _, ok := src[tc.forbidFile]; ok {
				t.Fatalf("unexpected %s in runtime overlay", tc.forbidFile)
			}
			got, ok := src[tc.wantFile]
			if !ok {
				t.Fatalf("missing %s in runtime overlay", tc.wantFile)
			}
			if !strings.Contains(got, tc.wantBytes) {
				t.Fatalf("%s missing %q", tc.wantFile, tc.wantBytes)
			}
			if !strings.Contains(src["gc_heap.go"], "return gcCompactSmallSpanBytes") {
				t.Fatal("gc_heap.go must select gcCompactSmallSpanBytes for eligible classes")
			}
			if !strings.Contains(got, "gcCompactSmallSpanMaxClass") {
				t.Fatal("tuning file must set gcCompactSmallSpanMaxClass")
			}
			if !strings.Contains(src["gc_heap.go"], "gcOSHeapBytes += uint64(slabBytes)") {
				t.Fatal("gc_heap.go must account header slab allocations")
			}
			if !strings.Contains(src["gc_heap.go"], "return int((spanBytes >> gcIdleLargeBucketShift) - 1)") {
				t.Fatal("gc_heap.go must decouple large-bucket granularity from page cache shift")
			}
			if !tc.want4KSpans {
				return
			}
			for _, want := range []struct{ file, needle string }{
				{"gc_heap.go", "gcIdleSmall4K"},
				{"gc_heap.go", "gcShouldTrimIdleSpans"},
				{"gc_sweep_conc.go", "gcIdleSmall4KCount"},
				{"gc_sweep_conc.go", "gcIdleSmall16KCount, warmBudget, agedFloor, scavList, scavCount = gcTrimIdlePoolLocked(&gcIdleSmall16K"},
				{"gc_sweep_conc.go", "gcIdleSmall4KCount, _, _, scavList, _ = gcTrimIdlePoolLocked(&gcIdleSmall4K, warmBudget, agedFloor"},
				{"gc_sweep.go", "gcIdleSmall4KCount"},
				{"gc_sweep.go", "gcDrainIdleSpanList(&gcIdleSmall4K)"},
				{"gc_memlimit.go", "gcIdleSmall4KCount"},
				{"os_baremetal.go", "bmFreeHead"},
			} {
				if !strings.Contains(src[want.file], want.needle) {
					t.Errorf("%s missing 4K/baremetal handling %q", want.file, want.needle)
				}
			}
		})
	}
}
