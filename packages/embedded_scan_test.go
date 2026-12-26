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
		"os_freebsd.go":  "package bmscan\n\nconst FromFreeBSDSuffix = 1\n",
		"build_linux.go": "//go:build linux\n\npackage bmscan\n\nconst FromLinuxTag = 1\n",
		"build_unix.go":  "//go:build unix\n\npackage bmscan\n\nconst FromUnixTag = 1\n",
		"build_bsd.go":   "//go:build freebsd || netbsd || openbsd\n\npackage bmscan\n\nconst FromBSDTag = 1\n",
		"build_other.go": "//go:build android || ios || solaris || plan9 || aix || dragonfly || hurd || illumos || nacl || tamago || zos\n\npackage bmscan\n\nconst FromOtherOSTag = 1\n",
		"bm_only.go":     "//go:build baremetal\n\npackage bmscan\n\nconst FromBareMetal = 1\n",
		"switch_only.go": "//go:build nintendoswitch\n\npackage bmscan\n\nconst FromSwitch = 1\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	// Legacy board JSON style: GOOS="linux" paired with "baremetal" AND any known
	// go/build GOOS value plus derived "unix" in BuildTags must all be masked
	// when effective GOOS is normalized to "none".
	spec := &target.Spec{
		GOOS:   "linux",
		GOARCH: "arm",
		Triple: "riscv32-esp-elf",
		BuildTags: []string{
			"", "baremetal", "cortexm",
			"aix", "android", "darwin", "dragonfly", "freebsd", "hurd",
			"illumos", "ios", "js", "linux", "nacl", "netbsd", "openbsd",
			"plan9", "solaris", "tamago", "unix", "wasip1", "windows", "zos",
		},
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
		t.Fatalf("bare-metal scan selected %v, want %v (must mask all known GOOS/unix tags and *_<os>.go)", got, want)
	}

	// Freestanding board without an explicit "baremetal" build-tag in JSON:
	// targets/nintendoswitch.json declares goos="linux", triple="aarch64",
	// libc="picolibc". It must still normalize GOOS to "none" and never select
	// *_linux.go or //go:build linux / unix files.
	switchSpec, err := target.ResolveWithTargetsDir("", "", "nintendoswitch", filepath.Join("..", "targets"))
	if err != nil {
		t.Fatalf("Resolve(nintendoswitch): %v", err)
	}
	if !switchSpec.IsBareMetal() || switchSpec.IsLinux() {
		t.Fatalf("nintendoswitch spec: IsBareMetal=%v IsLinux=%v, want true/false", switchSpec.IsBareMetal(), switchSpec.IsLinux())
	}
	switchGraph, err := (&packages.Config{
		Dir:         dir,
		GoToolchain: goTC,
		Target:      switchSpec,
	}).LoadGraph(".")
	if err != nil {
		t.Fatalf("LoadGraph(nintendoswitch): %v", err)
	}
	switchNode := switchGraph.Node("example.com/bmscan")
	if switchNode == nil {
		t.Fatal("missing node example.com/bmscan for nintendoswitch")
	}
	gotSwitch := make([]string, len(switchNode.GoFiles))
	for i, p := range switchNode.GoFiles {
		gotSwitch[i] = filepath.Base(p)
	}
	slices.Sort(gotSwitch)
	wantSwitch := []string{"bm_only.go", "common.go", "switch_only.go"}
	if !slices.Equal(gotSwitch, wantSwitch) {
		t.Fatalf("nintendoswitch scan selected %v, want %v (must not leak linux/unix files)", gotSwitch, wantSwitch)
	}
}
