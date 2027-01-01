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
			wantBytes:   "const gcCompactSmallSpanBytes uintptr = 4096",
			want4KSpans: true,
		},
		{
			name: "host_darwin_arm64",
			cfg: overlay.Config{
				Target:  &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
				GoMinor: 27,
			},
			wantFile:   "gc_span_tuning_other.go",
			forbidFile: "gc_span_tuning_baremetal.go",
			wantBytes:  "const gcCompactSmallSpanBytes uintptr = 0",
		},
		{
			name: "wasip1_wasm",
			cfg: overlay.Config{
				Target:  &target.Spec{GOOS: "wasip1", GOARCH: "wasm"},
				GoMinor: 27,
			},
			wantFile:   "gc_span_tuning_other.go",
			forbidFile: "gc_span_tuning_baremetal.go",
			wantBytes:  "const gcCompactSmallSpanBytes uintptr = 0",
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
				t.Fatal("gc_heap.go must select gcCompactSmallSpanBytes for classes 0..17")
			}
			if !tc.want4KSpans {
				return
			}
			for file, needle := range map[string]string{
				"gc_heap.go":     "gcIdleSmall4K",
				"gc_mcache.go":   "gcIdleSmall4KCount",
				"gc_sweep.go":    "gcDrainIdleSpanList(&gcIdleSmall4K)",
				"gc_memlimit.go": "gcIdleSmall4KCount",
			} {
				if !strings.Contains(src[file], needle) {
					t.Errorf("%s missing 4K idle-span handling %q", file, needle)
				}
			}
		})
	}
}
