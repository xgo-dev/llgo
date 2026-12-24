package dag

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestResolveOutputPathWindowsExe(t *testing.T) {
	workDir := t.TempDir()
	entry := &packages.GraphNode{Dir: filepath.Join(workDir, "myapp")}
	winSpec, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve(windows/amd64): %v", err)
	}
	linuxSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve(linux/amd64): %v", err)
	}

	gotWin, err := resolveOutputPath(build.Config{Dir: workDir}, winSpec, entry)
	if err != nil {
		t.Fatalf("resolveOutputPath(windows): %v", err)
	}
	if want := filepath.Join(workDir, "myapp.exe"); gotWin != want {
		t.Fatalf("windows default output = %q, want %q", gotWin, want)
	}

	// Do not double-append .exe if entry dir already ends in .exe.
	exeEntry := &packages.GraphNode{Dir: filepath.Join(workDir, "tool.exe")}
	gotNoDup, err := resolveOutputPath(build.Config{Dir: workDir}, winSpec, exeEntry)
	if err != nil {
		t.Fatalf("resolveOutputPath(windows .exe): %v", err)
	}
	if want := filepath.Join(workDir, "tool.exe"); gotNoDup != want {
		t.Fatalf("windows existing .exe output = %q, want %q", gotNoDup, want)
	}

	gotLinux, err := resolveOutputPath(build.Config{Dir: workDir}, linuxSpec, entry)
	if err != nil {
		t.Fatalf("resolveOutputPath(linux): %v", err)
	}
	if want := filepath.Join(workDir, "myapp"); gotLinux != want {
		t.Fatalf("linux default output = %q, want %q", gotLinux, want)
	}
}

func TestResolveTestOutputPathWindowsExe(t *testing.T) {
	workDir := t.TempDir()
	tgt := &testTarget{pkgPath: "example.com/sub/foo", dir: t.TempDir()}
	winSpec, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve(windows/amd64): %v", err)
	}

	p, tmp, keep, err := resolveTestOutputPath(build.Config{
		Dir:  workDir,
		Test: build.TestOptions{CompileOnly: true},
	}, tgt, winSpec, false)
	if err != nil || tmp != "" || !keep || p != filepath.Join(workDir, "foo.test.exe") {
		t.Fatalf("windows -c output = (%q, %q, %v, %v), want foo.test.exe", p, tmp, keep, err)
	}

	outDir := filepath.Join(workDir, "bins")
	p, tmp, keep, err = resolveTestOutputPath(build.Config{
		Dir:        workDir,
		OutputPath: outDir + string(filepath.Separator),
	}, tgt, winSpec, true)
	if err != nil || tmp != "" || !keep || p != filepath.Join(outDir, "foo.test.exe") {
		t.Fatalf("windows -o dir output = (%q, %q, %v, %v), want foo.test.exe", p, tmp, keep, err)
	}

	// Non-compile-only temp path also carries .exe suffix for Windows execution.
	p, tmp, keep, err = resolveTestOutputPath(build.Config{Dir: workDir}, tgt, winSpec, false)
	if tmp != "" {
		t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	}
	if err != nil || tmp == "" || keep || !strings.HasSuffix(p, "foo.test.exe") {
		t.Fatalf("windows temp test output = (%q, %q, %v, %v), want *foo.test.exe", p, tmp, keep, err)
	}
}

func TestFindWindowsFallbackLinkerWith(t *testing.T) {
	// Sibling lld-link.exe next to Windows backslash clang.exe path.
	wantSibling := `C:\Program Files\LLVM\bin\lld-link.exe`
	got := findWindowsFallbackLinkerWith(
		`C:\Program Files\LLVM\bin\clang.exe`,
		func(p string) bool { return p == wantSibling },
		func(string) (string, error) { return "", os.ErrNotExist },
	)
	if got != wantSibling {
		t.Fatalf("sibling lld-link.exe = %q, want %q", got, wantSibling)
	}

	// Falls back to LookPath("lld-link") when sibling is absent.
	gotLook := findWindowsFallbackLinkerWith(
		`C:\custom\clang.exe`,
		func(string) bool { return false },
		func(name string) (string, error) {
			if name == "lld-link" {
				return `D:\llvm\bin\lld-link.exe`, nil
			}
			return "", os.ErrNotExist
		},
	)
	if gotLook != `D:\llvm\bin\lld-link.exe` {
		t.Fatalf("LookPath fallback = %q, want D:\\llvm\\bin\\lld-link.exe", gotLook)
	}
}

func TestWellKnownWindowsClangCandidates(t *testing.T) {
	env := map[string]string{
		"ProgramFiles":      `C:\Program Files`,
		"ProgramFiles(x86)": `C:\Program Files (x86)`,
		"USERPROFILE":       `C:\Users\builder`,
		"ProgramData":       `C:\ProgramData`,
		"MSYS2_ROOT":        `D:\msys64`,
	}
	cands := toolchain.WellKnownWindowsLLVMPaths("clang", func(k string) string { return env[k] })
	for _, want := range []string{
		`C:\Program Files\LLVM\bin\clang.exe`,
		`C:\Program Files (x86)\LLVM\bin\clang.exe`,
		`C:\Users\builder\scoop\apps\llvm\current\bin\clang.exe`,
		`C:\Users\builder\scoop\shims\clang.exe`,
		`C:\ProgramData\chocolatey\bin\clang.exe`,
		`D:\msys64\clang64\bin\clang.exe`,
		`D:\msys64\clangarm64\bin\clang.exe`,
	} {
		if !slices.Contains(cands, want) {
			t.Errorf("WellKnownWindowsLLVMPaths missing %q; got %v", want, cands)
		}
	}
	empty := toolchain.WellKnownWindowsLLVMPaths("clang", func(string) string { return "" })
	for _, forbidden := range []string{`C:\msys64\clang64\bin\clang.exe`, `C:\msys64\clangarm64\bin\clang.exe`} {
		if slices.Contains(empty, forbidden) {
			t.Errorf("WellKnownWindowsLLVMPaths must not include unauthenticated %q without MSYS2_ROOT", forbidden)
		}
	}
}

func TestDiskCacheCrossPlatformSafetyChecks(t *testing.T) {
	// Creating a cache directory writes the LLGo README marker recognized by IsDiskCacheDir.
	cacheDir := filepath.Join(t.TempDir(), "llgo-cache")
	if IsDiskCacheDir(cacheDir) {
		t.Fatal("non-existent dir must not report IsDiskCacheDir=true")
	}
	dc, err := OpenDiskCache(cacheDir, DiskCacheOptions{})
	if err != nil {
		t.Fatalf("OpenDiskCache: %v", err)
	}
	if dc.Dir() != cacheDir || !IsDiskCacheDir(cacheDir) {
		t.Fatalf("expected IsDiskCacheDir(%q) == true after OpenDiskCache", cacheDir)
	}

	// Regular file at cache path must be rejected on every OS (including Windows).
	regFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(regFile, []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenDiskCache(regFile, DiskCacheOptions{}); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("expected OpenDiskCache on regular file to fail with not a directory, got %v", err)
	}
}
