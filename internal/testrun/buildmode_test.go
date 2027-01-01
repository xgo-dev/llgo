package testrun

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/target"
)

func TestResolveTestOutputPathLibraryBuildModes(t *testing.T) {
	tgt := &testTarget{pkgPath: "example.com/std/strings", dir: t.TempDir()}
	workDir := t.TempDir()

	darwinSpec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	linuxSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	winSpec, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		mode build.BuildMode
		spec *target.Spec
		want string
	}{
		{"darwin_c_shared", build.ModeCShared, darwinSpec, "libstrings.test.dylib"},
		{"linux_c_shared", build.ModeCShared, linuxSpec, "libstrings.test.so"},
		{"windows_c_shared", build.ModeCShared, winSpec, "libstrings.test.dll"},
		{"darwin_c_archive", build.ModeCArchive, darwinSpec, "libstrings.test.a"},
		{"linux_c_archive", build.ModeCArchive, linuxSpec, "libstrings.test.a"},
		{"darwin_plugin", build.ModePlugin, darwinSpec, "strings.test.dylib"},
		{"linux_plugin", build.ModePlugin, linuxSpec, "strings.test.so"},
		{"windows_plugin", build.ModePlugin, winSpec, "strings.test.dll"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, tmp, keep, err := resolveTestOutputPath(build.Config{
				Dir:  workDir,
				Mode: tc.mode,
				Test: build.TestOptions{CompileOnly: true},
			}, tgt, tc.spec, false)
			if err != nil || tmp != "" || !keep {
				t.Fatalf("resolveTestOutputPath = (%q, %q, %v, %v)", p, tmp, keep, err)
			}
			wantPath := filepath.Join(workDir, tc.want)
			if p != wantPath {
				t.Fatalf("output path = %q, want %q", p, wantPath)
			}
		})
	}
}

func TestGenerateTestMainLibraryBuildModesExportRunners(t *testing.T) {
	dt := &discoveredTests{
		PkgPath:            "example.com/foo",
		InternalImportPath: "example.com/foo",
		ImportTest:         true,
		NeedTest:           true,
		Tests:              []discoveredTestFunc{{PkgAlias: "_test", Name: "TestAlpha"}},
	}

	exeSrc, err := generateTestMainSourceWithOptions(dt, nil, build.ModeExe)
	if err != nil {
		t.Fatalf("generate exe testmain: %v", err)
	}
	if strings.Contains(string(exeSrc), "//export llgo_test_run") {
		t.Fatalf("exe testmain must not export llgo_test_run:\n%s", string(exeSrc))
	}

	for _, mode := range []build.BuildMode{build.ModeCShared, build.ModeCArchive, build.ModePlugin} {
		src, err := generateTestMainSourceWithOptions(dt, nil, mode)
		if err != nil {
			t.Fatalf("generate %s testmain: %v", testBuildModeName(mode), err)
		}
		text := string(src)
		for _, want := range []string{`"unsafe"`, "//export llgo_test_run", "//export llgo_test_run_args"} {
			if !strings.Contains(text, want) {
				t.Fatalf("%s testmain missing %q:\n%s", testBuildModeName(mode), want, text)
			}
		}
	}
}
