package packages

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

// TestBareMetalMasksForeignArchBuildTags verifies that legacy TinyGo board
// JSONs (which list GOOS/GOARCH tags for a host build, e.g. "linux" and
// "arm" on a riscv32 board) cannot leak a foreign architecture tag into the
// bare-metal build context. A leaked "arm" tag selects
// internal/runtime/atomic/atomic_arm.s on riscv32 targets.
func TestBareMetalMasksForeignArchBuildTags(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":           "module example.com/bmarch\n\ngo 1.24\n",
		"common.go":        "package bmarch\n",
		"tag_arm.go":       "//go:build arm\n\npackage bmarch\n",
		"tag_riscv32.go":   "//go:build riscv32\n\npackage bmarch\n",
		"tag_linux.go":     "//go:build linux\n\npackage bmarch\n",
		"tag_baremetal.go": "//go:build baremetal\n\npackage bmarch\n",
		"file_arm.go":      "package bmarch\n",
		"file_riscv32.go":  "package bmarch\n",
		"file_xtensa.go":   "package bmarch\n",
		"file_linux.go":    "package bmarch\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	cases := []struct {
		name   string
		goarch string
		tag    string
		want   []string
		forbid []string
	}{
		{
			name:   "riscv32",
			goarch: "riscv32",
			tag:    "riscv32",
			want:   []string{"common.go", "tag_riscv32.go", "tag_baremetal.go", "file_riscv32.go"},
			forbid: []string{"tag_arm.go", "tag_linux.go", "file_arm.go", "file_xtensa.go", "file_linux.go"},
		},
		{
			name:   "xtensa",
			goarch: "xtensa",
			tag:    "xtensa",
			want:   []string{"common.go", "tag_baremetal.go", "file_xtensa.go"},
			forbid: []string{"tag_arm.go", "tag_riscv32.go", "tag_linux.go", "file_arm.go", "file_riscv32.go"},
		},
		{
			name:   "arm_kept",
			goarch: "arm",
			tag:    "arm",
			want:   []string{"common.go", "tag_arm.go", "tag_baremetal.go", "file_arm.go"},
			forbid: []string{"tag_riscv32.go", "tag_linux.go", "file_riscv32.go", "file_xtensa.go"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Legacy board JSON shape: stale host GOOS/GOARCH tags alongside
			// bare-metal metadata.
			spec := &target.Spec{
				Name:      "legacy-baremetal",
				GOOS:      "linux",
				GOARCH:    tc.goarch,
				Triple:    tc.goarch + "-unknown-none-elf",
				BuildTags: []string{"baremetal", "linux", tc.tag, "arm"},
				GC:        "none",
				Scheduler: "none",
			}
			spec.Finalize()
			if !spec.IsBareMetal() {
				t.Fatalf("spec must be bare-metal")
			}
			bc := newBuildContext(&Config{Dir: dir, Target: spec}, 27)
			if bc.goos != "none" || bc.goarch != tc.goarch {
				t.Fatalf("buildContext goos/goarch = %q/%q, want none/%s", bc.goos, bc.goarch, tc.goarch)
			}
			for _, tag := range []string{"linux", "unix"} {
				if bc.tags[tag] {
					t.Errorf("bare-metal build context leaked host tag %q", tag)
				}
			}
			for _, tag := range []string{"arm", "riscv32", "xtensa"} {
				want := tag == tc.goarch
				if bc.tags[tag] != want {
					t.Errorf("tags[%q] = %v, want %v", tag, bc.tags[tag], want)
				}
			}
			if !bc.tags["baremetal"] {
				t.Errorf("bare-metal build context lost the baremetal tag")
			}

			sd, err := bc.scanDir(dir, false)
			if err != nil {
				t.Fatalf("scanDir: %v", err)
			}
			got := make([]string, 0, len(sd.goFiles))
			for _, f := range sd.goFiles {
				got = append(got, filepath.Base(f))
			}
			for _, w := range tc.want {
				if !slices.Contains(got, w) {
					t.Errorf("missing %s in %v", w, got)
				}
			}
			for _, f := range tc.forbid {
				if slices.Contains(got, f) {
					t.Errorf("forbidden %s selected in %v", f, got)
				}
			}
		})
	}
}
