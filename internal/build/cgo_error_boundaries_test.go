package build

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/crosscompile"
	"github.com/xgo-dev/llgo/internal/packages"
)

func TestCgoFlagsAndPackageHelpersGuards(t *testing.T) {
	// splitCgoEnvFlags whitespace, quotes, and unterminated quote errors.
	if got, err := splitCgoEnvFlags(commandEnv{environ: []string{"K=  \t  "}}, "K"); err != nil || len(got) != 0 {
		t.Fatalf("whitespace-only split = %v, %v", got, err)
	}
	if got, err := splitCgoEnvFlags(commandEnv{environ: []string{`K=-DFOO 'a b' "c d"`}}, "K"); err != nil || len(got) != 3 {
		t.Fatalf("quoted split = %v, %v", got, err)
	}
	for _, key := range []string{"CGO_CPPFLAGS", "CGO_CFLAGS", "CGO_CXXFLAGS", "CGO_LDFLAGS"} {
		env := commandEnv{environ: []string{key + `="unterminated`}}
		if _, _, _, err := cgoCompilationFlags(env, nil, nil, true); err == nil {
			t.Fatalf("expected unterminated quote error for %s", key)
		}
	}

	// buildCgoSourcePackage nil and AltPkg branches.
	if got := buildCgoSourcePackage(nil, nil); got != nil {
		t.Fatalf("buildCgoSourcePackage(nil) = %v, want nil", got)
	}
	altFile := &ast.File{}
	mainPkg := &packages.Package{PkgPath: "main"}
	altPkg := &packages.Package{PkgPath: "alt", Syntax: []*ast.File{altFile}}
	ap := &aPackage{Package: mainPkg, AltPkg: &packages.Cached{Package: altPkg, Syntax: []*ast.File{altFile}}}
	if got := buildCgoSourcePackage(ap, []*ast.File{altFile}); got != altPkg {
		t.Fatalf("buildCgoSourcePackage(alt) = %v, want altPkg", got)
	}
	if got := buildCgoSourcePackage(ap, nil); got != mainPkg {
		t.Fatalf("buildCgoSourcePackage(main) = %v, want mainPkg", got)
	}

	// (*context).packageUsesOriginalCgo nil, AltPkg import "C", and missing GoFile error.
	ctx := &context{buildConf: &Config{}}
	if ok, err := ctx.packageUsesOriginalCgo(nil); err != nil || ok {
		t.Fatalf("packageUsesOriginalCgo(nil) = %v, %v", ok, err)
	}
	dir := t.TempDir()
	cgoFile := filepath.Join(dir, "c.go")
	if err := os.WriteFile(cgoFile, []byte("package alt\nimport \"C\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	altPkg.GoFiles = []string{cgoFile}
	if ok, err := ctx.packageUsesOriginalCgo(ap); err != nil || !ok {
		t.Fatalf("packageUsesOriginalCgo(alt with C) = %v, %v", ok, err)
	}
	badPkg := &aPackage{Package: &packages.Package{GoFiles: []string{filepath.Join(dir, "missing.go")}}}
	if _, err := ctx.packageUsesOriginalCgo(badPkg); err == nil {
		t.Fatal("expected error for missing GoFile in packageUsesOriginalCgo")
	}

	// parseCgoFilePreambles happy path (#cgo CPPFLAGS/CFLAGS) and error propagation.
	fset := token.NewFileSet()
	goodPreambleSrc := "package p\n// #cgo CPPFLAGS: -DFOO=1\n// #cgo CFLAGS: -O2\nimport \"C\"\n"
	goodParsed, err := parser.ParseFile(fset, "good.go", goodPreambleSrc, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	preambles, decls, err := parseCgoFilePreambles(commandEnv{}, nil, fset, []*ast.File{goodParsed}, "C", "")
	if err != nil || len(preambles) != 1 || len(decls) != 2 {
		t.Fatalf("parseCgoFilePreambles(good) = %d preambles, %d decls, %v", len(preambles), len(decls), err)
	}
	if cf, _, _ := collectCgoFlags(decls); len(cf) != 2 {
		t.Fatalf("collectCgoFlags = %v, want 2 flags", cf)
	}
	badPreambleSrc := "package p\n// #cgo unknownflag: -foo\nimport \"C\"\n"
	parsed, err := parser.ParseFile(fset, "bad.go", badPreambleSrc, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := parseCgoFilePreambles(commandEnv{}, nil, fset, []*ast.File{parsed}, "C", ""); err == nil {
		t.Fatal("expected parseCgoFilePreambles error for invalid #cgo directive")
	}
}

func TestCgoAssemblyInputGuards(t *testing.T) {
	// llgoFileIsAssembly with -x flags and -xray- passthrough.
	ctx := &context{
		buildConf: &Config{Goos: runtime.GOOS, Goarch: runtime.GOARCH},
		crossCompile: crosscompile.Export{
			CC: "clang",
		},
	}
	if !llgoFileIsAssembly(ctx, []string{"-x", "assembler"}, "foo.c") {
		t.Fatal("expected -x assembler to mark .c as assembly")
	}
	if !llgoFileIsAssembly(ctx, []string{"-xassembler-with-cpp"}, "foo.c") {
		t.Fatal("expected -xassembler-with-cpp to mark .c as assembly")
	}
	if llgoFileIsAssembly(ctx, []string{"-xc"}, "foo.s") {
		t.Fatal("expected -xc to mark .s as non-assembly")
	}
	if !llgoFileIsAssembly(ctx, []string{"-xc", "-x", "none", "-xray-instrument"}, "foo.s") {
		t.Fatal("expected -x none to restore .s assembly classification")
	}

	// validateExplicitAssemblyOwners duplicate .s error.
	if err := validateExplicitAssemblyOwners([]llgoFileInput{{path: "a.c"}, {path: "x.s"}, {path: "./x.s"}}); err == nil {
		t.Fatal("expected duplicate explicit LLGoFiles assembly owner error")
	}

	// selectedOriginalCgoFiles deleted overlay, missing file, and syntax error.
	dir := t.TempDir()
	deleted := filepath.Join(dir, "del.go")
	badGo := filepath.Join(dir, "bad.go")
	if err := os.WriteFile(badGo, []byte("package p\nimport ("), 0o600); err != nil {
		t.Fatal(err)
	}
	ctxOverlay := &context{buildConf: &Config{Overlay: map[string][]byte{deleted: nil}}}
	if _, _, err := selectedOriginalCgoFiles(ctxOverlay, &packages.Package{GoFiles: []string{deleted}}); err == nil {
		t.Fatal("expected deleted overlay error")
	}
	if _, _, err := selectedOriginalCgoFiles(ctxOverlay, &packages.Package{GoFiles: []string{badGo}}); err == nil {
		t.Fatal("expected parse error from selectedOriginalCgoFiles")
	}

	// cgoAssemblyInputs CGO_ENABLED=0, runtime/cgo non-gcc filtering, invalid preamble error, and duplicate explicit owner error.
	cgoGo := filepath.Join(dir, "cgo.go")
	if err := os.WriteFile(cgoGo, []byte("package p\nimport \"C\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	asmPath := filepath.Join(dir, "foo.S")
	if err := os.WriteFile(asmPath, []byte(".text\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cgoPkg := &packages.Package{PkgPath: "example.com/cgo", Dir: dir, GoFiles: []string{cgoGo}, OtherFiles: []string{asmPath}}
	if inputs, err := cgoAssemblyInputs(&context{commands: commandEnv{environ: []string{"CGO_ENABLED=0"}}}, cgoPkg, nil); err != nil || inputs != nil {
		t.Fatalf("CGO_ENABLED=0 cgoAssemblyInputs = %v, %v", inputs, err)
	}
	rtCgoNonGcc := &packages.Package{PkgPath: "runtime/cgo", Dir: dir, GoFiles: []string{cgoGo}, OtherFiles: []string{filepath.Join(dir, "asm_amd64.s")}}
	if inputs, err := cgoAssemblyInputs(&context{buildConf: &Config{Goos: "linux", Goarch: "amd64"}}, rtCgoNonGcc, nil); err != nil || inputs != nil {
		t.Fatalf("runtime/cgo non-gcc assembly = %v, %v", inputs, err)
	}
	badCgoGo := filepath.Join(dir, "bad_cgo.go")
	if err := os.WriteFile(badCgoGo, []byte("package p\n// #cgo unknown: -x\nimport \"C\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := cgoAssemblyInputs(&context{buildConf: &Config{Goos: "linux", Goarch: "amd64"}}, &packages.Package{PkgPath: "example.com/badcgo", Dir: dir, GoFiles: []string{badCgoGo}, OtherFiles: []string{asmPath}}, nil); err == nil {
		t.Fatal("expected parseCgoFilePreambles error in cgoAssemblyInputs")
	}
	if _, err := cgoAssemblyInputs(&context{buildConf: &Config{Goos: "linux", Goarch: "amd64"}}, cgoPkg, []llgoFileInput{{path: asmPath}}); err == nil {
		t.Fatal("expected duplicate cgo + explicit LLGoFiles owner error")
	}

}

func TestBuildCgoErrorAndCXXGuards(t *testing.T) {
	t.Run("packageUsesOriginalCgo error", func(t *testing.T) {
		dir := t.TempDir()
		file, pkg, ctx := buildCgoTestFile(t, dir, "")
		pkg.GoFiles = []string{filepath.Join(dir, "missing.go")}
		ctx.commands.environ = withEnv(ctx.commands.environ, "CGO_ENABLED=1")
		if _, _, err := buildCgo(ctx, pkg, []*ast.File{file}, nil, false); err == nil {
			t.Fatal("expected buildCgo to propagate packageUsesOriginalCgo error")
		}
	})

	t.Run("cgoCompilationFlags error", func(t *testing.T) {
		dir := t.TempDir()
		goFile := filepath.Join(dir, "cgo.go")
		src := "package demo\nimport \"C\"\n"
		if err := os.WriteFile(goFile, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, goFile, src, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		pkg := &aPackage{Package: &packages.Package{
			Fset:       fset,
			PkgPath:    "example.com/cgoerr",
			Dir:        dir,
			GoFiles:    []string{goFile},
			ExportFile: filepath.Join(dir, "demo.a"),
		}}
		ctx := &context{
			conf:      &packages.Config{},
			buildConf: &Config{Goos: runtime.GOOS, Goarch: runtime.GOARCH},
			commands: commandEnv{
				dir:     dir,
				environ: withEnv(os.Environ(), "CGO_ENABLED=1", `CGO_CPPFLAGS="-unterminated`),
			},
		}
		if _, _, err := buildCgo(ctx, pkg, []*ast.File{file}, nil, false); err == nil || !strings.Contains(err.Error(), "CGO_CPPFLAGS") {
			t.Fatalf("buildCgo(malformed CGO_CPPFLAGS) err = %v, want CGO_CPPFLAGS parse error", err)
		}
	})

	t.Run("sibling C++ source uses cxxflags", func(t *testing.T) {
		if _, err := exec.LookPath("clang++"); err != nil {
			if _, err2 := exec.LookPath("clang"); err2 != nil {
				t.Skip("clang/clang++ not found")
			}
		}
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "helper.cpp"), []byte("extern \"C\" int cpp_helper_val() { return CXX_MACRO; }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		file, pkg, ctx := buildCgoTestFile(t, dir, "#cgo CXXFLAGS: -DCXX_MACRO=9\nint c_preamble_val = 1;")
		objects, _, err := buildCgo(ctx, pkg, []*ast.File{file}, nil, false)
		if err != nil {
			t.Fatalf("buildCgo with sibling .cpp failed: %v", err)
		}
		defer removeFiles(objects)
		if len(objects) != 2 {
			t.Fatalf("buildCgo(.cpp + preamble) objects = %v, want 2", objects)
		}
	})
}

func runFakeCCHelper(mode string) {
	var outPath string
	for i := 1; i < len(os.Args); i++ {
		if os.Args[i] == "-o" && i+1 < len(os.Args) {
			outPath = os.Args[i+1]
			break
		}
	}
	if outPath == "" {
		os.Exit(2)
	}
	switch mode {
	case "empty":
		if err := os.WriteFile(outPath, nil, 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
	case "dir":
		_ = os.Remove(outPath)
		if err := os.MkdirAll(outPath, 0o700); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(4)
		}
		if err := os.WriteFile(filepath.Join(outPath, "keep"), []byte("x"), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(5)
		}
	case "unreadable":
		if err := os.WriteFile(outPath, []byte("nonempty"), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(6)
		}
		if err := os.Chmod(outPath, 0o000); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(7)
		}
	default:
		os.Exit(8)
	}
}

func TestLLGoFilesReuseAndFingerprintErrorGuards(t *testing.T) {
	// llgoPkgFileInputs rejects duplicate explicit .s owners declared via LLGoFiles.
	_, dupPkg := assemblyLanguageTestFixture(t, "example.com/dupllgo", false, false)
	dupPkg.Types.Scope().Insert(types.NewConst(token.NoPos, dupPkg.Types, "LLGoFiles", types.Typ[types.String], constant.MakeString("a.s; ./a.s")))
	if _, err := llgoPkgFileInputs(&context{buildConf: &Config{}}, dupPkg); err == nil || !strings.Contains(err.Error(), "duplicate explicit LLGoFiles owners") {
		t.Fatalf("llgoPkgFileInputs(duplicate .s) err = %v, want duplicate explicit owner error", err)
	}

	// reuseCompiledObject guards: missing file, directory, 0-byte file, and bad temp dir.
	dir := t.TempDir()
	if _, err := reuseCompiledObject("a.S", filepath.Join(dir, "missing.o")); err == nil {
		t.Fatal("expected reuseCompiledObject error for missing object")
	}
	if _, err := reuseCompiledObject("a.S", dir); err == nil {
		t.Fatal("expected reuseCompiledObject error for directory")
	}
	emptyObj := filepath.Join(dir, "empty.o")
	if err := os.WriteFile(emptyObj, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := reuseCompiledObject("a.S", emptyObj); err == nil {
		t.Fatal("expected reuseCompiledObject error for empty object")
	}
	goodObj := filepath.Join(dir, "good.o")
	if err := os.WriteFile(goodObj, []byte("objdata"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Run("reuseCompiledObject temp dir error", func(t *testing.T) {
		badTmp := filepath.Join(t.TempDir(), "no-such-tmp")
		t.Setenv("TMPDIR", badTmp)
		t.Setenv("TMP", badTmp)
		t.Setenv("TEMP", badTmp)
		if _, err := reuseCompiledObject("a.S", goodObj); err == nil {
			t.Fatal("expected reuseCompiledObject error when temp dir does not exist")
		}
	})

	// digestLLGoFileInputs error propagation for both assembly and C preprocessor paths.
	if _, err := exec.LookPath("clang"); err == nil {
		badAsm := filepath.Join(dir, "bad.S")
		badC := filepath.Join(dir, "bad.c")
		if err := os.WriteFile(badAsm, []byte(".llgo_invalid_asm_directive\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(badC, []byte("#error boom\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		fpCtx := &context{
			mode:              ModeBuild,
			buildConf:         &Config{Goos: runtime.GOOS, Goarch: runtime.GOARCH},
			commands:          commandEnv{dir: dir, environ: os.Environ()},
			llgoFileHashCache: make(map[llgoFileHashKey]string),
		}
		if _, err := digestLLGoFileInputs(fpCtx, []llgoFileInput{{path: badAsm}}, nil); err == nil {
			t.Fatal("expected digestLLGoFileInputs error for invalid assembly")
		}
		if _, err := digestLLGoFileInputs(fpCtx, []llgoFileInput{{path: badC}}, nil); err == nil || !strings.Contains(err.Error(), "preprocess file") {
			t.Fatalf("digestLLGoFileInputs(bad .c) err = %v, want preprocess error", err)
		}
	}

	// digestNativeAssemblyObject error branches: temp creation failure, empty object,
	// non-regular output directory (also exercises defer os.Remove error join), and unreadable object.
	asmSrc := filepath.Join(dir, "stub.S")
	if err := os.WriteFile(asmSrc, []byte(".text\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Run("digestNativeAssemblyObject temp dir error", func(t *testing.T) {
		badTmp := filepath.Join(t.TempDir(), "no-such-tmp")
		t.Setenv("TMPDIR", badTmp)
		t.Setenv("TMP", badTmp)
		t.Setenv("TEMP", badTmp)
		ctx := &context{buildConf: &Config{Goos: runtime.GOOS, Goarch: runtime.GOARCH}}
		if _, _, err := digestNativeAssemblyObject(ctx, asmSrc, nil, false); err == nil || !strings.Contains(err.Error(), "create assembly fingerprint object") {
			t.Fatalf("digestNativeAssemblyObject(bad temp) err = %v, want create error", err)
		}
	})

	fakeCC := writeBuildTestTool(t, t.TempDir(), "clang")
	for _, mode := range []string{"empty", "dir", "unreadable"} {
		t.Run("fakeCC-"+mode, func(t *testing.T) {
			if mode == "unreadable" && (runtime.GOOS == "windows" || os.Geteuid() == 0) {
				t.Skip("chmod 0000 unreadable file test requires non-root Unix")
			}
			tmpDir := t.TempDir()
			t.Setenv("TMPDIR", tmpDir)
			t.Setenv("TMP", tmpDir)
			t.Setenv("TEMP", tmpDir)
			t.Cleanup(func() {
				entries, _ := os.ReadDir(tmpDir)
				for _, e := range entries {
					p := filepath.Join(tmpDir, e.Name())
					_ = os.Chmod(p, 0o700)
					_ = os.RemoveAll(p)
				}
			})
			ctx := &context{
				buildConf:    &Config{Goos: runtime.GOOS, Goarch: runtime.GOARCH},
				crossCompile: crosscompile.Export{CC: fakeCC},
				commands:     commandEnv{dir: dir, environ: withEnv(os.Environ(), "LLGO_TEST_FAKE_CC_HELPER="+mode)},
			}
			_, _, err := digestNativeAssemblyObject(ctx, asmSrc, nil, false)
			if err == nil {
				t.Fatalf("digestNativeAssemblyObject(%s) unexpectedly succeeded", mode)
			}
			if mode == "dir" && !strings.Contains(err.Error(), "remove assembly fingerprint object") {
				t.Fatalf("digestNativeAssemblyObject(dir) err = %v, want joined remove error", err)
			}
		})
	}
}
