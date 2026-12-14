package build

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/packages"
	llvmenv "github.com/xgo-dev/llgo/xtool/env/llvm"
	"github.com/xgo-dev/llvm"
)

func nativePGOConfig(t *testing.T) *Config {
	t.Helper()
	if !supportedPGOTarget(runtime.GOOS, runtime.GOARCH) {
		t.Skip("requires a native LLVM PGO target")
	}
	if err := llvm.CheckIRPGOAvailable(); err != nil {
		t.Skip(err)
	}
	return &Config{Goos: runtime.GOOS, Goarch: runtime.GOARCH, BuildMode: BuildModeExe}
}

func TestLLVMProfileSnapshot(t *testing.T) {
	conf := nativePGOConfig(t)
	dir := t.TempDir()
	conf.LLVMPGO = "train.profdata"
	tool := filepath.Join(llvmenv.New("").BinDir(), "llvm-profdata")
	text := filepath.Join(dir, "train.txt")
	if err := os.WriteFile(text, []byte(":ir\ntrain\n42\n1\n5\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(tool, "merge", text, "-o", filepath.Join(dir, conf.LLVMPGO))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create LLVM profile: %v\n%s", err, out)
	}
	snapshot, err := prepareLLVMProfile(conf, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(snapshot.Path) })
	input := filepath.Join(dir, conf.LLVMPGO)
	original, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(input, []byte("replaced during compilation"), 0600); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(snapshot.Path)
	if err != nil || !bytes.Equal(content, original) || snapshot.Digest != digestBytes(original) || snapshot.Generate {
		t.Fatalf("unstable profile snapshot %+v: %v", snapshot, err)
	}
	if _, err := prepareLLVMProfile(conf, dir); err == nil || !strings.Contains(err.Error(), conf.LLVMPGO) {
		t.Fatalf("invalid replacement accepted or missing file context: %v", err)
	}
}

func TestLLVMProfileArchiveCache(t *testing.T) {
	root := t.TempDir()
	t.Setenv("LLGO_BUILD_CACHE", "1")
	c := &context{conf: &packages.Config{}, buildConf: &Config{}, cacheManager: &cacheManager{root: root}}
	archive := filepath.Join(root, "fixture.a")
	if err := os.WriteFile(archive, []byte("!<arch>\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		profile *llvmProfile
		wantHit bool
	}{
		{nil, false},
		{&llvmProfile{Generate: true}, false},
		{&llvmProfile{Digest: digestBytes([]byte("A")), Path: "/first"}, false},
		{&llvmProfile{Digest: digestBytes([]byte("A")), Path: "/second"}, true},
		{&llvmProfile{Digest: digestBytes([]byte("B")), Path: "/second"}, false},
	} {
		c.buildConf.llvmProfile = tc.profile
		pkg := &aPackage{Package: &packages.Package{ID: "dep", Name: "dep", PkgPath: "example.com/dep"}}
		if err := c.collectFingerprint(pkg); err != nil {
			t.Fatal(err)
		}
		if got := c.tryLoadFromCache(pkg); got != tc.wantHit {
			t.Fatalf("profile %+v: hit=%v, want %v", tc.profile, got, tc.wantHit)
		}
		if tc.wantHit {
			if pkg.pgoMatched != 7 {
				t.Fatalf("cached profile match count=%d, want 7", pkg.pgoMatched)
			}
			continue
		}
		pkg.ArchiveFile = archive
		if tc.profile != nil && !tc.profile.Generate {
			pkg.pgoMatched = 7
		}
		if err := c.saveToCache(pkg); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLLVMProfileTestOutput(t *testing.T) {
	conf := nativePGOConfig(t)
	conf.Mode, conf.LLVMPGO = ModeTest, "generate"
	dir := t.TempDir()
	t.Setenv("LLVM_PROFILE_FILE", "")
	pgo, err := prepareLLVMProfile(conf, dir)
	if err != nil || pgo.testOutput != filepath.Join(dir, "llgo-%m-%p.profraw") {
		t.Fatalf("test output: %+v, %v", pgo, err)
	}
	t.Setenv("LLVM_PROFILE_FILE", "chosen-%p.profraw")
	pgo, err = prepareLLVMProfile(conf, dir)
	if err != nil || pgo.testOutput != "" {
		t.Fatalf("overrode user-supplied output: %+v, %v", pgo, err)
	}
}

func TestLLVMProfileUnsupportedTarget(t *testing.T) {
	for _, tc := range []struct {
		conf Config
		want string
	}{
		{Config{Target: "wasi"}, "-target=wasi"},
		{Config{Goos: "windows", Goarch: "amd64", BuildMode: BuildModeExe}, "selected windows/amd64"},
		{Config{Mode: ModeGen}, "LLVM IR generation"},
		{Config{ForceEspClang: true}, "-force-espclang"},
		{Config{Tags: "llgo,baremetal", BuildMode: BuildModeExe}, `build tag "baremetal"`},
		{Config{Tags: "llgo wasm", BuildMode: BuildModeExe}, `build tag "wasm"`},
		{Config{BuildMode: BuildModeCArchive}, "selected c-archive"},
	} {
		tc.conf.LLVMPGO = "missing.profdata"
		_, err := Build(Invocation{Config: &tc.conf, Dir: t.TempDir()})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%+v: got %v, want %q", tc.conf, err, tc.want)
		}
	}
}
