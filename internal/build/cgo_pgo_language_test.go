package build

import (
	"go/ast"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	llvmenv "github.com/xgo-dev/llgo/xtool/env/llvm"
)

func TestClangInputLanguageOperands(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"-xc", "-mllvm", "-x86-asm-syntax=intel"}, "c"},
		{[]string{"-Xlinker", "-x", "-xc++"}, "c++"},
		{[]string{"-Xclang", "-xassembler", "-Xpreprocessor", "-xc"}, ""},
		{[]string{"-x", "assembler", "-Xassembler", "-xc"}, "assembler"},
		{[]string{"-Xarch_arm64", "-xc", "-Xopenmp-target=arm64", "-xc++"}, ""},
		{[]string{"-mllvm=-x86-asm-syntax=intel", "-xc"}, "c"},
		{[]string{"-Xclang=-Wall", "-xnone"}, "none"},
		{[]string{"-x", "c", "-include", "-xassembler", "-isystem", "-x"}, "c"},
		{[]string{"-iwithsysroot", "-xc", "--include-directory", "-xassembler"}, ""},
		{[]string{"-sectcreate", "SEG", "SECT", "-xc", "-segaddr", "SEG", "-xc++"}, ""},
		{[]string{"--language", "c++", "-x"}, "c++"},
		{[]string{"--language", "c", "--language=assembler", "--", "-xc"}, "assembler"},
	} {
		if got := clangInputLanguage(tc.args); got != tc.want {
			t.Errorf("clangInputLanguage(%q) = %q, want %q", tc.args, got, tc.want)
		}
	}
}

func TestPGOSourceLanguageOverrides(t *testing.T) {
	dir := t.TempDir()
	ctx := llgoFilesBuildContext(dir, false)
	ctx.crossCompile.CC = filepath.Join(llvmenv.New("").BinDir(), "clang")
	ctx.buildConf.llvmProfile = &llvmProfile{Generate: true}
	ctx.nativeAsmObjects = make(map[llgoFileHashKey]string)
	t.Cleanup(ctx.cleanupNativeAsmObjects)

	for _, tc := range []struct {
		name, language, content string
		assembly                bool
	}{
		{"data.c", "assembler-with-cpp", "#ifdef __LLVM_INSTR_PROFILE_GENERATE\n#error instrumented assembly\n#endif\n.data\n.byte 42\n", true},
		{"counter.S", "c", "#ifndef __LLVM_INSTR_PROFILE_GENERATE\n#error uninstrumented C\n#endif\nint counter(void) { return 42; }\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := assemblyLanguageTestWrite(t, dir, tc.name, tc.content)
			// A directory named like a language option must not affect
			// either the fingerprint or the object compilation.
			args := []string{"-x", tc.language, "-I", "-xassembler"}
			digests, err := digestLLGoFileInputs(ctx, []llgoFileInput{{path: source, compilerArgs: args}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			digest := digests[0]
			if (digest.ObjectHash != "") != tc.assembly || (digest.PreprocessedHash != "") == tc.assembly {
				t.Fatalf("digest for %s: %#v", tc.language, digest)
			}
			object, err := clFile(ctx, args, source, "", "test/pgo", false)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Remove(object) })
		})
	}
}

func TestPGOPreambleInsideModule(t *testing.T) {
	// TMPDIR can point inside the module. Strip the generated root exactly
	// once, so the profile name never includes the random cgo directory.
	module := t.TempDir()
	tmpRoot := filepath.Join(module, "llgo-cgo-random")
	ctx := llgoFilesBuildContext(module, false)
	ctx.buildConf.llvmProfile = &llvmProfile{Generate: true, clangRoot: module}
	source := filepath.Join(tmpRoot, "example.org", "lib", "cgo", "test.go.3.c")
	args := llgoFileCompilerArgs(ctx, nil, source, tmpRoot)
	var strip []string
	for _, arg := range args {
		if strings.HasPrefix(arg, "-static-func-strip-dirname-prefix=") {
			strip = append(strip, arg)
		}
	}
	if want := pgoClangStripFlag(tmpRoot)[1:]; !slices.Equal(strip, want) {
		t.Fatalf("strip-prefix flags for generated source = %q, want %q", strip, want)
	}
}

func TestPGOCgoPreambleMetadata(t *testing.T) {
	nativePGOConfig(t)
	for _, profile := range []*llvmProfile{{Generate: true}, {Path: filepath.Join(t.TempDir(), "missing.profdata")}} {
		dir := t.TempDir()
		// The backend option starts with -x but leaves the preamble in C mode.
		preamble := "#cgo CFLAGS: -mllvm -x86-asm-syntax=intel\n#ifndef " + profile.clangMacro() + "\n#error missing mode macro\n#endif\nint pick(void) { return 1; }"
		file, pkg, ctx := buildCgoTestFile(t, dir, preamble)
		ctx.crossCompile.CC = filepath.Join(llvmenv.New("").BinDir(), "clang")
		ctx.crossCompile.CCFLAGS = []string{"-Werror"}
		ctx.buildConf.llvmProfile = profile
		objects, _, err := buildCgo(ctx, pkg, []*ast.File{file}, nil, false)
		removeFiles(objects)
		if profile.Generate {
			if err != nil || len(objects) != 1 {
				t.Fatalf("training preamble: got %d objects, %v", len(objects), err)
			}
		} else if err == nil || !strings.HasPrefix(err.Error(), "compile ") {
			// Both metadata probes see the mode macro without accessing the
			// profile. Only the subsequent object compile needs the file.
			t.Fatalf("expected the missing profile to fail in object compilation, got %v", err)
		}
	}
}
