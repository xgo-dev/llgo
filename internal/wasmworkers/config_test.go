package wasmworkers

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestParse(t *testing.T) {
	for _, test := range []struct {
		value string
		count int
		err   bool
	}{
		{count: 1},
		{value: "1", count: 1},
		{value: "2", count: 2},
		{value: "16", count: 16},
		{value: "0", err: true},
		{value: "17", err: true},
		{value: "-1", err: true},
		{value: "two", err: true},
	} {
		got, err := Parse(test.value)
		if (err != nil) != test.err {
			t.Fatalf("Parse(%q) error = %v, want error %v", test.value, err, test.err)
		}
		if !test.err && got.Count != test.count {
			t.Fatalf("Parse(%q).Count = %d, want %d", test.value, got.Count, test.count)
		}
	}
}

func TestValidateTarget(t *testing.T) {
	targetsDir := filepath.Join("..", "..", "targets")

	em32, err := target.ResolveWithTargetsDir("", "", "emscripten", targetsDir)
	if err != nil {
		t.Fatalf("Resolve(emscripten): %v", err)
	}
	em64, err := target.ResolveWithTargetsDir("", "", "emscripten-memory64", targetsDir)
	if err != nil {
		t.Fatalf("Resolve(emscripten-memory64): %v", err)
	}
	wasi, err := target.ResolveWithTargetsDir("", "", "wasi", targetsDir)
	if err != nil {
		t.Fatalf("Resolve(wasi): %v", err)
	}
	native, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("Resolve(linux/amd64): %v", err)
	}

	enabled := Config{Count: 2}
	if err := enabled.ValidateTarget(em32); err != nil {
		t.Fatalf("emscripten j32 rejected: %v", err)
	}
	if err := enabled.ValidateTarget(em64); err != nil {
		t.Fatalf("emscripten j64 rejected: %v", err)
	}
	gojs := &target.Spec{GOOS: "js", GOARCH: "wasm", WasmProfile: "j32", WasmProvider: "gojs"}
	for _, bad := range []*target.Spec{nil, gojs, wasi, native} {
		if err := enabled.ValidateTarget(bad); err == nil {
			t.Fatalf("ValidateTarget(%+v) succeeded, want error", bad)
		}
	}
	if err := (Config{Count: 1}).ValidateTarget(native); err != nil {
		t.Fatalf("disabled config rejected native target: %v", err)
	}
	if err := (Config{Count: 1}).ValidateTarget(nil); err != nil {
		t.Fatalf("disabled config rejected nil target: %v", err)
	}
}

func TestPathsAndWorkerFlags(t *testing.T) {
	root := "llgo"
	if got, want := PreJSPath(root), filepath.Join("llgo", "internal", "wasmworkers", "worker_pre.js"); got != want {
		t.Fatalf("PreJSPath() = %q, want %q", got, want)
	}
	if got, want := BrowserFSPath(root), filepath.Join("llgo", "internal", "wasmworkers", "browser_fs.js"); got != want {
		t.Fatalf("BrowserFSPath() = %q, want %q", got, want)
	}
	if got, want := BrowserFSSnapshotPath(root), filepath.Join("llgo", "internal", "wasmworkers", "browser_fs_snapshot.js"); got != want {
		t.Fatalf("BrowserFSSnapshotPath() = %q, want %q", got, want)
	}
	if got, want := WasmFSPreJSPath(root), filepath.Join("llgo", "targets", "wasm_fs.js"); got != want {
		t.Fatalf("WasmFSPreJSPath() = %q, want %q", got, want)
	}

	disabled := Config{Count: DefaultCount}
	if disabled.Enabled() || disabled.BuildTags() != nil || disabled.CFlags() != nil || disabled.LinkArgs(root) != nil {
		t.Fatalf("disabled config produced unexpected flags: tags=%v cflags=%v ldflags=%v",
			disabled.BuildTags(), disabled.CFlags(), disabled.LinkArgs(root))
	}

	cfg := Config{Count: 4}
	if !cfg.Enabled() {
		t.Fatal("Count=4 should report Enabled() == true")
	}
	if !slices.Equal(cfg.BuildTags(), []string{"llgo.wasm.workers"}) {
		t.Fatalf("BuildTags() = %v", cfg.BuildTags())
	}
	if !slices.Equal(cfg.CFlags(), []string{"-pthread", "-DLLGO_WASM_WORKERS=4"}) {
		t.Fatalf("CFlags() = %v", cfg.CFlags())
	}
	wantLink := []string{
		"--pre-js", PreJSPath(root),
		"-pthread",
		"-sPTHREAD_POOL_SIZE=4",
		"-sPROXY_TO_PTHREAD=1",
		"-sEXIT_RUNTIME=1",
		"-sEXPORT_ALL=0",
	}
	if got := cfg.LinkArgs(root); !slices.Equal(got, wantLink) {
		t.Fatalf("LinkArgs() = %v, want %v", got, wantLink)
	}

	wantFS := []string{
		"--pre-js", WasmFSPreJSPath(root),
		"--js-library", BrowserFSPath(root),
		"--js-library", BrowserFSSnapshotPath(root),
		EmscriptenBrowserFSRoot,
	}
	if got := BrowserFSLinkArgs(root); !slices.Equal(got, wantFS) {
		t.Fatalf("BrowserFSLinkArgs() = %v, want %v", got, wantFS)
	}
}
