package build

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/crosscompile"
	"github.com/xgo-dev/llgo/internal/packages"
	llvmenv "github.com/xgo-dev/llgo/xtool/env/llvm"
)

func TestCgoPreambleSourceNames(t *testing.T) {
	pre := cgoPreamble{goFile: "sample.go", line: 42}
	pkg := "example.com/lib"
	var plain []string
	for _, profile := range []*llvmProfile{nil, nil, {Generate: true}, {Path: "sample.profdata"}} {
		name, cleanup, err := pre.tempSource(pkg, profile)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(cleanup) })
		if profile == nil {
			matches, err := filepath.Match("-cgo-*.c", filepath.Base(name))
			if err != nil || !matches || name != cleanup {
				t.Fatalf("ordinary cgo source path %q, cleanup %q", name, cleanup)
			}
			plain = append(plain, name)
		} else if name != filepath.Join(cleanup, pkg, "cgo", "sample.go.42.c") {
			t.Fatalf("profiled cgo source path %q, root %q", name, cleanup)
		}
	}
	if plain[0] == plain[1] {
		t.Fatal("ordinary cgo sources would overwrite the same -gen-llfiles output")
	}
}

func TestClangPGOSourceRoundTrip(t *testing.T) {
	nativePGOConfig(t)
	work := t.TempDir()
	profile := filepath.Join(work, "indexed.profdata")
	raw := filepath.Join(work, "run.profraw")
	bins := llvmenv.New("").BinDir()
	for _, generate := range []bool{true, false} {
		dir := t.TempDir()
		override := t.TempDir()
		if err := os.WriteFile(filepath.Join(override, "value.h"), []byte("#define VALUE 13\n"), 0600); err != nil {
			t.Fatal(err)
		}
		header := filepath.Join(dir, "value.h")
		if err := os.WriteFile(header, []byte("#define VALUE 73\n"), 0600); err != nil {
			t.Fatal(err)
		}
		actualHeader := filepath.Join(dir, "mapped.h")
		if err := os.WriteFile(actualHeader, []byte("#define VALUE 42\n"), 0600); err != nil {
			t.Fatal(err)
		}
		vfs := filepath.Join(dir, "vfs.json")
		mapping := fmt.Sprintf(`{"version":0,"roots":[{"type":"file","name":%q,"external-contents":%q}]}`, header, actualHeader)
		if err := os.WriteFile(vfs, []byte(mapping), 0600); err != nil {
			t.Fatal(err)
		}
		cFile := filepath.Join(dir, "main.go.3.c")
		c := "#include <string.h>\n#include \"value.h\"\nstatic __attribute__((noinline)) int check(int x) { return x * 2; }\nextern int cpp(int);\nint main(int argc, char **argv) { return strcmp(__FILE__, \"/mapped/main.go.3.c\") || strcmp(__BASE_FILE__, __FILE__) || check(cpp(argc)) != VALUE; }\n"
		if err := os.WriteFile(cFile, []byte(c), 0600); err != nil {
			t.Fatal(err)
		}
		cxx := filepath.Join(dir, "helper.cpp")
		if err := os.WriteFile(cxx, []byte("static __attribute__((noinline)) int fromCpp(int x) { return x+20; }\nextern \"C\" int cpp(int x) { return fromCpp(x); }\n"), 0600); err != nil {
			t.Fatal(err)
		}
		ctx := llgoFilesBuildContext(dir, true)
		ctx.crossCompile.CC = filepath.Join(bins, "clang")
		ctx.crossCompile.CXX = filepath.Join(bins, "clang++")
		ctx.crossCompile.CCFLAGS = []string{"-O0", "-iquote", override, "-ivfsoverlay", vfs, "-ffile-prefix-map=" + dir + "=/mapped"}
		ctx.buildConf.llvmProfile = &llvmProfile{Generate: generate, Path: profile, clangRoot: dir}
		export := filepath.Join(dir, "archive-")
		binary := filepath.Join(dir, "app")
		linkArgs := []string{"-o", binary}
		for _, source := range []struct{ file, logical, function string }{
			{cFile, "cgo/main.go.3.c", "@check("},
			{cxx, "helper.cpp", "@_ZL7fromCppi("},
		} {
			object, err := clFile(ctx, nil, source.file, export, "example.org/mixed", false)
			if err != nil {
				t.Fatal(err)
			}
			defer os.Remove(object)
			linkArgs = append(linkArgs, object)
			if !generate {
				data, err := os.ReadFile(export + filepath.Base(source.file) + ".ll")
				if err != nil {
					t.Fatal(err)
				}
				var annotation string
				for line := range strings.SplitSeq(string(data), "\n") {
					if strings.HasPrefix(line, "define ") && strings.Contains(line, source.function) {
						annotation = line
					}
				}
				if !strings.Contains(annotation, "!prof !") {
					t.Fatalf("%s lost its static function profile after relocation: %s", source.logical, annotation)
				}
			}
		}
		if generate {
			linkArgs = append(linkArgs, "-fprofile-generate")
		}
		if out, err := exec.Command(ctx.crossCompile.CXX, linkArgs...).CombinedOutput(); err != nil {
			t.Fatalf("link: %v\n%s", err, out)
		}
		cmd := exec.Command(binary)
		cmd.Env = withEnv(os.Environ(), "LLVM_PROFILE_FILE="+raw)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("run: %v\n%s", err, out)
		}
		if generate {
			profdata := filepath.Join(bins, "llvm-profdata")
			if out, err := exec.Command(profdata, "merge", raw, "-o", profile).CombinedOutput(); err != nil {
				t.Fatalf("merge: %v\n%s", err, out)
			}
			out, err := exec.Command(profdata, "show", "--all-functions", "--counts", profile).CombinedOutput()
			if err != nil || !strings.Contains(string(out), "main.go.3.c;check") ||
				!strings.Contains(string(out), "helper.cpp;_ZL7fromCppi") {
				t.Fatalf("static counters: %v\n%s", err, out)
			}
		}
	}
}

func TestPGOClangDriverValidation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	driver := filepath.Join(t.TempDir(), "extld")
	if err := os.WriteFile(driver, []byte("#!/bin/sh\necho 'GNU ld 2.45'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := &crosscompile.Export{Linker: driver}
	if err := configurePGOClang(commandEnv{}, cfg, true); err == nil || !strings.Contains(err.Error(), "Clang") {
		t.Fatalf("training link via raw GNU ld: %v", err)
	}
	if err := configurePGOClang(commandEnv{}, cfg, false); err != nil {
		t.Fatal(err)
	}
}

func TestClangPGOPreprocessedHeaders(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "training.c")
	header := filepath.Join(dir, "training.h")
	if err := os.WriteFile(source, []byte("#ifdef __LLVM_INSTR_PROFILE_GENERATE\n#include \"training.h\"\n#endif\n"), 0600); err != nil {
		t.Fatal(err)
	}
	digest := func(pgo *llvmProfile) string {
		t.Helper()
		ctx := llgoFilesBuildContext(dir, false)
		ctx.crossCompile.CC = filepath.Join(llvmenv.New("").BinDir(), "clang")
		ctx.buildConf.llvmProfile = pgo
		files, err := digestLLGoFileInputs(ctx, []llgoFileInput{{path: source}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return files[0].PreprocessedHash
	}
	var plain, training []string
	for _, content := range []string{"int first;", "int second;"} {
		if err := os.WriteFile(header, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		plain = append(plain, digest(nil))
		training = append(training, digest(&llvmProfile{Generate: true}))
	}
	if plain[0] != plain[1] || training[0] == training[1] {
		t.Fatalf("conditional header fingerprint: plain=%v training=%v", plain, training)
	}
}

func TestPGOCgoFrontendCacheKey(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "types.go")
	if err := os.WriteFile(source, []byte("package example\n"), 0600); err != nil {
		t.Fatal(err)
	}
	pure := &aPackage{Package: &packages.Package{ID: "pure", GoFiles: []string{source}, CompiledGoFiles: []string{source}}}
	cgoSource := filepath.Join(dir, "native.go")
	if err := os.WriteFile(cgoSource, []byte("package example\nimport \"C\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	native := &aPackage{Package: &packages.Package{ID: "native", GoFiles: []string{cgoSource}, CompiledGoFiles: []string{filepath.Join(dir, "cgo-gotypes.go")}}}
	user := &aPackage{Package: &packages.Package{ID: "consumer", Imports: map[string]*packages.Package{"native": native.Package}}}
	for _, pkg := range []*aPackage{pure, native, user} {
		var keys []string
		for _, mode := range []*llvmProfile{nil, {Generate: true}, {Path: "a.profdata"}, {Path: "b.profdata"}} {
			ctx := &context{conf: &packages.Config{}, buildConf: &Config{llvmProfile: mode}}
			frontend := &frontendCache{ctx: ctx, keys: map[string]string{}, locals: map[string]string{}}
			key, err := frontend.inputKey(pkg)
			if err != nil {
				t.Fatal(err)
			}
			keys = append(keys, key)
		}
		if pkg == pure {
			if keys[0] != keys[1] || keys[0] != keys[2] || keys[0] != keys[3] {
				t.Fatal("pure Go frontend exports depend on LLVM profile settings")
			}
		} else if keys[0] == keys[1] || keys[0] == keys[2] || keys[1] == keys[2] || keys[2] != keys[3] {
			t.Fatalf("%s: frontend keys must follow Clang's mode macro: %v", pkg.ID, keys)
		}
	}
}
