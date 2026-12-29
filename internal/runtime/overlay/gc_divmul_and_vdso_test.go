package overlay_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

func TestGCClassDivMulExactAcrossAllSmallSpans(t *testing.T) {
	// Mirror exact tables from _files/runtime/gc_heap.go and verify 100%
	// mathematical equivalence with off/elemSize for every offset in [0, 65536).
	classSizes := [24]uint32{
		8, 16, 24, 32, 48, 64, 96, 128, 192, 256, 384, 512,
		768, 1024, 1536, 2048, 3072, 4096, 6144, 8192, 12288, 16384, 24576, 32768,
	}
	classDivMul := [24]uint32{
		0x20000000, 0x10000000, 0x0aaaaaab, 0x08000000, 0x05555556, 0x04000000, 0x02aaaaab, 0x02000000,
		0x01555556, 0x01000000, 0x00aaaaab, 0x00800000, 0x00555556, 0x00400000, 0x002aaaab, 0x00200000,
		0x00155556, 0x00100000, 0x000aaaab, 0x00080000, 0x00055556, 0x00040000, 0x0002aaab, 0x00020000,
	}

	for cls, sz := range classSizes {
		wantMul := uint32(((uint64(1) << 32) + uint64(sz) - 1) / uint64(sz))
		if classDivMul[cls] != wantMul {
			t.Fatalf("class %d (size=%d): divMul=%#x, want %#x", cls, sz, classDivMul[cls], wantMul)
		}
		mul := uint64(classDivMul[cls])
		for off := uint32(0); off < 65536; off++ {
			got := uint32((uint64(off) * mul) >> 32)
			want := off / sz
			if got != want {
				t.Fatalf("class %d (size=%d) off=%d: got %d, want %d", cls, sz, off, got, want)
			}
		}
	}
}

func TestLinuxVDSOOverlayFilesResolve(t *testing.T) {
	for _, goarch := range []string{"amd64", "arm64"} {
		t.Run("linux_"+goarch, func(t *testing.T) {
			spec, err := target.Resolve("linux", goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve: %v", err)
			}
			ps, err := overlay.Resolve("runtime", overlay.Config{Target: spec})
			if err != nil {
				t.Fatalf("overlay.Resolve: %v", err)
			}
			wantSuffixes := []string{
				"vdso_linux.go",
				"vdso_linux_" + goarch + ".go",
				"vgetrandom_linux.go",
				"gc_arena.go",
				"reflectcall_cache.go",
			}
			for _, sfx := range wantSuffixes {
				found := false
				for _, f := range ps.Sources {
					if strings.HasSuffix(f.Name, sfx) {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("linux/%s missing expected overlay file %s", goarch, sfx)
				}
			}
		})
	}
}
