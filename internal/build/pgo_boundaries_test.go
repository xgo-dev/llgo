package build

import (
	"errors"
	"go/ast"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/optlevel"
	"github.com/xgo-dev/llgo/internal/packages"
	llssa "github.com/xgo-dev/llgo/ssa"
	llvmenv "github.com/xgo-dev/llgo/xtool/env/llvm"
	"github.com/xgo-dev/llvm"
	gopackages "golang.org/x/tools/go/packages"
)

func TestLLVMProfileSnapshotFailures(t *testing.T) {
	conf := nativePGOConfig(t)
	dir := t.TempDir()
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	conf.LLVMPGO = "missing.profdata"
	if _, err := prepareLLVMProfile(conf, dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("opening a missing input: %v", err)
	}
	conf.LLVMPGO = dir
	if _, err := prepareLLVMProfile(conf, dir); err == nil || !strings.Contains(err.Error(), "snapshot LLVM profile") {
		t.Fatalf("snapshotting a directory: %v", err)
	}
	if files, err := os.ReadDir(temp); err != nil || len(files) != 0 {
		t.Fatalf("partial snapshot after failed copy: %v, %v", files, err)
	}
	t.Setenv("TMPDIR", filepath.Join(temp, "missing"))
	if _, err := prepareLLVMProfile(conf, dir); err == nil || !strings.Contains(err.Error(), "create LLVM profile snapshot") {
		t.Fatalf("missing temporary directory: %v", err)
	}
}

func TestLLVMProfilePreamblePaths(t *testing.T) {
	nativePGOConfig(t)
	pre := cgoPreamble{goFile: "sample.go", line: 42}
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	path, root, err := pre.tempSource("../outside", &llvmProfile{Generate: true})
	if err != nil {
		t.Fatal(err)
	}
	logical, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(logical) || !strings.HasPrefix(logical, "pkg-") {
		t.Fatalf("escaped package name produced source %q under %q", path, root)
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pre.tempSource(strings.Repeat("x", 4096), &llvmProfile{Generate: true}); err == nil {
		t.Fatal("expected an overlong package path to fail")
	}
	if files, err := os.ReadDir(temp); err != nil || len(files) != 0 {
		t.Fatalf("left a partial preamble directory: %v, %v", files, err)
	}

	file, pkg, ctx := buildCgoTestFile(t, t.TempDir(), "int value;")
	t.Setenv("TMPDIR", filepath.Join(temp, "missing"))
	for _, mode := range []*llvmProfile{nil, {Generate: true}} {
		ctx.buildConf.llvmProfile = mode
		if _, _, err := buildCgo(ctx, pkg, []*ast.File{file}, nil, false); err == nil || !strings.Contains(err.Error(), "create cgo source") {
			t.Fatalf("missing preamble directory (profile=%v): %v", mode, err)
		}
	}
}

func TestLLVMProfileNativeModuleIdentity(t *testing.T) {
	root := t.TempDir()
	in := &packages.Package{Module: &gopackages.Module{Dir: root}}
	other := &packages.Package{Module: &gopackages.Module{Dir: t.TempDir()}}
	for _, tc := range []struct {
		selected []*packages.Package
		want     string
	}{
		{nil, ""}, {[]*packages.Package{{}}, ""},
		{[]*packages.Package{in, in}, root}, {[]*packages.Package{in, {}}, ""},
		{[]*packages.Package{in, other}, ""},
	} {
		if got := pgoClangSourceRoot(tc.selected); got != tc.want {
			t.Fatalf("source root = %q, want %q", got, tc.want)
		}
	}
	profile := &llvmProfile{Generate: true, clangRoot: root}
	if flags := profile.clangSourceFlags("runtime.s", "", "none"); len(flags) != 0 {
		t.Fatalf("assembler source received profile flags %q", flags)
	}
	source := filepath.Join(root, "header.h")
	if err := os.WriteFile(source, []byte("static int value;"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := &context{conf: &packages.Config{}, buildConf: &Config{llvmProfile: profile}}
	key := func() string {
		t.Helper()
		pkg := &aPackage{Package: &packages.Package{ID: "example/lib", OtherFiles: []string{source}}}
		if err := ctx.collectFingerprint(pkg); err != nil {
			t.Fatal(err)
		}
		return pkg.Fingerprint
	}
	inside := key()
	profile.clangRoot = other.Module.Dir
	if outside := key(); inside == outside {
		t.Fatal("moving native source outside the profile naming root reused its archive key")
	}
}

func TestLLVMProfileOptimizerErrors(t *testing.T) {
	nativePGOConfig(t)
	tm := nativePGOMachine(t)
	prog := llssa.NewProgram(nil)
	defer prog.Dispose()
	ctx := &context{prog: prog, buildConf: &Config{OptLevel: optlevel.O2}, passOpt: true}
	module := parsePGOModule(t, tm, "define i32 @f() { ret i32 1 }")
	ctx.buildConf.llvmProfile = &llvmProfile{Path: filepath.Join(t.TempDir(), "missing.profdata")}
	if _, err := optimizeLLVMModule(ctx, "example/dep", module); err == nil || !strings.Contains(err.Error(), "run LLVM PGO passes for example/dep") {
		t.Fatalf("lost profile-use package context: %v", err)
	}
	ctx.buildConf.llvmProfile = nil
	ctx.buildConf.OptLevel = optlevel.Unset
	if _, err := optimizeLLVMModule(ctx, "example/dep", module); err == nil || !strings.Contains(err.Error(), "run LLVM passes failed for example/dep") {
		t.Fatalf("malformed pass pipeline: %v", err)
	}
	module.Context().AddBasicBlock(module.NamedFunction("f"), "unterminated")
	if _, err := optimizeLLVMModule(ctx, "example/dep", module); err == nil || !strings.Contains(err.Error(), "verify LLVM module for example/dep") {
		t.Fatalf("malformed input IR: %v", err)
	}

	globals := parsePGOModule(t, tm, "@external_counter = extern_weak global i64")
	localizeWeakProfileData(globals)
	if got := globals.NamedGlobal("external_counter").Linkage(); got != llvm.ExternalWeakLinkage {
		t.Fatalf("changed linkage of external declaration to %v", got)
	}
}

func TestLLVMProfileTrainingLinkerFailure(t *testing.T) {
	nativePGOConfig(t)
	dir := t.TempDir()
	driver := filepath.Join(dir, "test-linker")
	if err := os.WriteFile(driver, []byte("#!/bin/sh\necho 'test linker unavailable' >&2\nexit 3\n"), 0700); err != nil {
		t.Fatal(err)
	}
	conf := NewDefaultConf(ModeBuild)
	conf.LLVMPGO = "generate"
	conf.LinkOptions.ExternalLinker = driver
	if _, err := Build(Invocation{Config: conf, Dir: dir}); err == nil ||
		!strings.Contains(err.Error(), driver) || !strings.Contains(err.Error(), "test linker unavailable") {
		t.Fatalf("training linker probe: %v", err)
	}
}

func TestLLVMProfileFailingTrainingTest(t *testing.T) {
	if testing.Short() {
		t.Skip("requires native test compilation")
	}
	nativePGOConfig(t)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "dep"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"go.mod":          "module example.org/profiletest\n\ngo 1.24\n",
		"dep/dep_test.go": "package dep\nimport \"testing\"\nfunc TestDependency(t *testing.T) {}\n",
		"fixture_test.go": "package fixture\nimport \"testing\"\nfunc TestTraining(t *testing.T) { t.Fatal(\"training failure\") }\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("LLVM_PROFILE_FILE", "")
	conf := NewDefaultConf(ModeTest)
	conf.LLVMPGO = "generate"
	stderr := captureStderr(t)
	_, err := Build(Invocation{Config: conf, Args: []string{"./..."}, Dir: dir})
	log := stderr()
	if !errors.Is(err, ErrTestFailed) {
		t.Fatalf("failing training test: %v\n%s", err, log)
	}
	if !strings.Contains(log, filepath.Join(dir, "llgo-%m-%p.profraw")) {
		t.Fatalf("missing default training output location: %s", log)
	}
	raw, err := filepath.Glob(filepath.Join(dir, "llgo-*.profraw"))
	if err != nil || len(raw) != 2 {
		t.Fatalf("training output: %v, %v", raw, err)
	}
	tool := filepath.Join(llvmenv.New("").BinDir(), "llvm-profdata")
	indexed := filepath.Join(dir, "tests.profdata")
	if out, err := exec.Command(tool, append([]string{"merge", "-o", indexed}, raw...)...).CombinedOutput(); err != nil {
		t.Fatalf("merge test profiles: %v\n%s", err, out)
	}
	for _, name := range []string{"TestTraining", "TestDependency"} {
		if out, err := exec.Command(tool, "show", "--function="+name, indexed).CombinedOutput(); err != nil || !strings.Contains(string(out), name) {
			t.Fatalf("missing test counters for %s: %v\n%s", name, err, out)
		}
	}
}

func TestLLVMProfileForeignProfileWarning(t *testing.T) {
	if testing.Short() {
		t.Skip("requires native compilation")
	}
	nativePGOConfig(t)
	dir := t.TempDir()
	text, indexed := filepath.Join(dir, "foreign.txt"), filepath.Join(dir, "foreign.profdata")
	if err := os.WriteFile(text, []byte(":ir\nforeign\n42\n1\n5\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(filepath.Join(llvmenv.New("").BinDir(), "llvm-profdata"), "merge", text, "-o", indexed).CombinedOutput(); err != nil {
		t.Fatalf("create foreign profile: %v\n%s", err, out)
	}
	fixture, err := filepath.Abs("testdata/llvm-pgo")
	if err != nil {
		t.Fatal(err)
	}
	conf := NewDefaultConf(ModeBuild)
	conf.LLVMPGO, conf.OutFile = indexed, filepath.Join(dir, "app")
	capture := captureStderr(t)
	_, err = Build(Invocation{Config: conf, Args: []string{"."}, Dir: fixture})
	log := capture()
	if err != nil || !strings.Contains(log, "matched no Go functions") || !strings.Contains(log, indexed) {
		t.Fatalf("foreign profile warning: %v\n%s", err, log)
	}
}

func TestLLVMProfileCmpTestReferenceBuild(t *testing.T) {
	nativePGOConfig(t)
	dir := t.TempDir()
	app := filepath.Join(dir, "app")
	for name, contents := range map[string]string{
		"app":     "#!/bin/sh\necho expected\n",
		"go.mod":  "module example.org/profilecmp\n\ngo 1.24\n",
		"main.go": "package main\nimport \"fmt\"\nfunc main(){fmt.Println(\"expected\")}\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0700); err != nil {
			t.Fatal(err)
		}
	}
	conf := &Config{Mode: ModeCmpTest, cmpTestGOFLAGS: "-llvmpgo=generate"}
	t.Setenv("GOFLAGS", conf.cmpTestGOFLAGS)
	// The reference build must filter the parent's LLGo-specific setting even
	// when the runner inherits its command environment from the process.
	if err := runInEmulator(commandEnv{dir: dir}, "sh", "", map[string]string{"out": app}, dir, ".", conf, ModeCmpTest, false); err != nil {
		t.Fatal(err)
	}
}
