package packages_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestScanBareMetalMasksLinuxAndUnixTags(t *testing.T) {
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{})
	if err != nil {
		t.Fatalf("ResolveGo: %v", err)
	}

	dir := t.TempDir()
	files := map[string]string{
		"go.mod":         "module example.com/bmscan\n\ngo 1.24\n",
		"common.go":      "package bmscan\n\nconst Common = 1\n",
		"os_linux.go":    "package bmscan\n\nconst FromLinuxSuffix = 1\n",
		"build_linux.go": "//go:build linux\n\npackage bmscan\n\nconst FromLinuxTag = 1\n",
		"build_unix.go":  "//go:build unix\n\npackage bmscan\n\nconst FromUnixTag = 1\n",
		"bm_only.go":     "//go:build baremetal\n\npackage bmscan\n\nconst FromBareMetal = 1\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	// Legacy board JSON style: GOOS="linux" paired with "baremetal" AND legacy
	// "linux"/"unix"/"darwin"/"windows"/"wasip1"/"js" entries in BuildTags
	// (e.g. targets/cortex-m.json and targets/riscv-basic.json -> esp32c3.json).
	spec := &target.Spec{
		GOOS:      "linux",
		GOARCH:    "arm",
		Triple:    "riscv32-esp-elf",
		BuildTags: []string{"", "baremetal", "cortexm", "linux", "unix", "darwin", "windows", "wasip1", "js"},
	}
	spec.Finalize()

	graph, err := (&packages.Config{
		Dir:         dir,
		GoToolchain: goTC,
		Target:      spec,
	}).LoadGraph(".")
	if err != nil {
		t.Fatalf("LoadGraph: %v", err)
	}
	node := graph.Node("example.com/bmscan")
	if node == nil {
		t.Fatal("missing node example.com/bmscan")
	}
	got := make([]string, len(node.GoFiles))
	for i, p := range node.GoFiles {
		got[i] = filepath.Base(p)
	}
	slices.Sort(got)
	want := []string{"bm_only.go", "common.go"}
	if !slices.Equal(got, want) {
		t.Fatalf("bare-metal scan selected %v, want %v (must mask linux/unix tags and *_linux.go)", got, want)
	}
}
