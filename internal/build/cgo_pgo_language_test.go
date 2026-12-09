package build

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	llvmenv "github.com/xgo-dev/llgo/xtool/env/llvm"
)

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
			args := []string{"-x", tc.language}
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
