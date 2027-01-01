package toolcompile

import (
	"context"
	"errors"
	"fmt"
	"go/scanner"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

var toolCompileSharedCacheDir string

func TestMain(m *testing.M) {
	var tempCacheDir string
	if envCache := strings.TrimSpace(os.Getenv("LLGO_CACHE")); envCache != "" {
		if absCache, err := filepath.Abs(envCache); err == nil {
			toolCompileSharedCacheDir = absCache
		} else {
			toolCompileSharedCacheDir = envCache
		}
		_ = os.MkdirAll(toolCompileSharedCacheDir, 0o700)
	} else if dir, err := os.MkdirTemp("", "llgo-toolcompile-cache-*"); err == nil {
		tempCacheDir = dir
		toolCompileSharedCacheDir = dir
	}
	code := m.Run()
	if tempCacheDir != "" {
		_ = os.RemoveAll(tempCacheDir)
	}
	os.Exit(code)
}

func sharedToolCompileCache(t *testing.T) string {
	t.Helper()
	if toolCompileSharedCacheDir != "" {
		return toolCompileSharedCacheDir
	}
	return filepath.Join(t.TempDir(), "cache")
}

func TestToolCompileMultiPackageImportCfgAndWorkspace(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	cacheDir := sharedToolCompileCache(t)

	// 1. Compile package a -> a.o, then compile package b importing a via -importcfg.
	aPath := filepath.Join(root, "a.go")
	if err := os.WriteFile(aPath, []byte("package a\n\nimport \"fmt\"\n\nfunc Hello() string { return fmt.Sprint(42) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	aObj := filepath.Join(root, "a.o")
	resA, err := Compile(context.Background(), Options{
		Dir:           root,
		Files:         []string{aPath},
		PkgPath:       "example.com/orig/a",
		OutputPath:    aObj,
		UnlimitedErrs: true,
		CacheDir:      cacheDir,
	})
	if err != nil || resA.Failed || len(resA.ExportData) == 0 {
		t.Fatalf("compile a failed: res=%+v err=%v", resA, err)
	}

	cfgPath := filepath.Join(root, "importcfg")
	cfgContent := "# comment\nimportmap my/a=example.com/orig/a\npackagefile example.com/orig/a=" + aObj + "\n"
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o644); err != nil {
		t.Fatal(err)
	}

	bPath := filepath.Join(root, "b.go")
	if err := os.WriteFile(bPath, []byte("package b\n\nimport \"my/a\"\n\nvar S = a.Hello()\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resB, err := Compile(context.Background(), Options{
		Dir:           root,
		Files:         []string{bPath},
		ImportCfg:     cfgPath,
		UnlimitedErrs: true,
		CacheDir:      cacheDir,
	})
	if err != nil || resB.Failed {
		t.Fatalf("compile b with importcfg failed: res=%+v err=%v", resB, err)
	}

	// 2. Workspace go.mod + relative import + sibling directory resolution.
	ws := filepath.Join(root, "ws")
	if err := os.MkdirAll(filepath.Join(ws, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module testmod // comment\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "sub", "sub.go"), []byte("package sub\n\nconst V = 99\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mainPath := filepath.Join(ws, "main.go")
	if err := os.WriteFile(mainPath, []byte("package main\n\nimport (\n\t\"testmod/sub\"\n\ts2 \"./sub\"\n)\n\nvar _ = sub.V + s2.V\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resWS, err := Compile(context.Background(), Options{
		Dir:           ws,
		Files:         []string{mainPath},
		UnlimitedErrs: true,
		CacheDir:      cacheDir,
	})
	if err != nil || resWS.Failed {
		t.Fatalf("compile workspace failed: res=%+v err=%v", resWS, err)
	}
}

func TestToolCompileChecksAndDiagnostics(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cacheDir := sharedToolCompileCache(t)

	writeSrc := func(name, content string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// Syntax error path (also exercise HaltOnErr and ShowRawFilename with //line).
	syn := writeSrc("syn.go", "package p\n//line virtual.go:42\nfunc f( {\n")
	res, err := Compile(context.Background(), Options{
		Dir: dir, Files: []string{syn}, UnlimitedErrs: true, HaltOnErr: true, ShowRawFilename: true, CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || len(res.Diagnostics) != 1 {
		t.Fatalf("expected halted syntax failure, got res=%+v err=%v", res, err)
	}
	if res.Diagnostics[0].RawFile != syn || res.Diagnostics[0].RawLine != 3 {
		t.Fatalf("expected raw position %s:3, got %+v", syn, res.Diagnostics[0])
	}

	// Mismatched package names across multiple files.
	pkgA := writeSrc("pkga.go", "package a\n")
	pkgB := writeSrc("pkgb.go", "package b\n")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{pkgA, pkgB}, CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || !strings.Contains(res.Diagnostics[0].Message, "found packages a") {
		t.Fatalf("expected package mismatch, got res=%+v err=%v", res, err)
	}

	// -nolocalimports + absolute import + non-canonical import.
	impBad := writeSrc("impbad.go", "package p\nimport _ \"./rel\"\nimport _ \"/abs/path\"\nimport _ \"unicode//utf8\"\n")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{impBad}, NoLocalImports: true, UnlimitedErrs: true, CacheDir: cacheDir,
	})
	if err != nil || !res.Failed {
		t.Fatalf("expected import path failures, got res=%+v err=%v", res, err)
	}
	joined := joinDiagMessages(res.Diagnostics)
	for _, want := range []string{"local import", "import path cannot be absolute path", "non-canonical import path"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in diagnostics:\n%s", want, joined)
		}
	}

	// -complete rejects bodyless function without link directive, allows with //go:linkname.
	comp := writeSrc("comp.go", "package p\nimport _ \"unsafe\"\nfunc missing()\n//go:linkname linked runtime.linked\nfunc linked()\n")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{comp}, Complete: true, CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || len(res.Diagnostics) != 1 || res.Diagnostics[0].Message != "missing function body" {
		t.Fatalf("unexpected -complete diagnostics: %+v err=%v", res, err)
	}

	// Directive checks: //go:embed version, missing import "embed", //go:noescape on body, //go:uintptrkeepalive without nosplit.
	embOld := writeSrc("embold.go", "package p\nimport _ \"embed\"\n//go:embed embold.go\nvar s string\n")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{embOld}, Lang: "go1.15", CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "go:embed requires go1.16 or later") {
		t.Fatalf("expected go:embed version error, got %+v err=%v", res, err)
	}

	embNoImp := writeSrc("embnoimp.go", "package p\n//go:embed embnoimp.go\nvar s string\n")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{embNoImp}, CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), `import "embed"`) {
		t.Fatalf("expected missing embed import error, got %+v err=%v", res, err)
	}

	pragmas := writeSrc("pragmas.go", "package p\n//go:noescape\nfunc withBody() {}\n//go:uintptrkeepalive\nfunc needNoSplit(uintptr) {}\n")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{pragmas}, Std: true, CacheDir: cacheDir,
	})
	if err != nil || !res.Failed {
		t.Fatalf("expected pragma diagnostics, got %+v err=%v", res, err)
	}
	pJoined := joinDiagMessages(res.Diagnostics)
	if !strings.Contains(pJoined, "can only use //go:noescape") || !strings.Contains(pJoined, "go:uintptrkeepalive requires go:nosplit") {
		t.Fatalf("unexpected pragma diagnostics:\n%s", pJoined)
	}

	// Type limits: chan element >= 64KiB and array > address space.
	limits := writeSrc("limits.go", "package p\nvar c chan [1 << 16]byte\ntype Big [1 << 50]byte\n")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{limits}, CacheDir: cacheDir,
	})
	if err != nil || !res.Failed {
		t.Fatalf("expected type limit errors, got %+v err=%v", res, err)
	}
	lJoined := joinDiagMessages(res.Diagnostics)
	if !strings.Contains(lJoined, "channel element type too large") || !strings.Contains(lJoined, "larger than address space") {
		t.Fatalf("unexpected type limit diagnostics:\n%s", lJoined)
	}

	// -h halts after the first typecheck error (preserving continuation lines), and -L attaches raw //line coords.
	multiErr := writeSrc("multierr.go", "package p\n//line fake.go:100\nvar _ = undef1\nvar _ = undef2\n")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{multiErr}, HaltOnErr: true, ShowRawFilename: true, CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || len(res.Diagnostics) != 1 {
		t.Fatalf("expected halted single error, got %+v err=%v", res, err)
	}
	if filepath.Base(res.Diagnostics[0].File) != "fake.go" || res.Diagnostics[0].RawFile != multiErr || res.Diagnostics[0].RawLine != 3 {
		t.Fatalf("expected raw position %s:3, got %+v", multiErr, res.Diagnostics[0])
	}

	// -lang=go1.17 version annotation + pre-1.18 ineffectual linkname tolerance.
	langFile := writeSrc("lang.go", "package p\ntype T[X any] struct{}\n")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{langFile}, Lang: "go1.17", CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "-lang was set to go1.17; check go.mod") {
		t.Fatalf("expected -lang suffix diagnostic, got %+v err=%v", res, err)
	}

	pre118Link := writeSrc("pre118.go", "package p\nimport _ \"unsafe\"\n//go:linkname ghost ghost\n")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{pre118Link}, Lang: "go1.17", CacheDir: cacheDir,
	})
	if err != nil || res.Failed {
		t.Fatalf("expected pre-1.18 linkname to pass, got %+v err=%v", res, err)
	}

	// Per-file //go:build go1.21 version annotation.
	buildVer := writeSrc("bver.go", "//go:build go1.21\n\npackage p\nfunc f() { for range 10 {} }\n")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{buildVer}, CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "file declares //go:build go1.21") {
		t.Fatalf("expected //go:build version annotation, got %+v err=%v", res, err)
	}

	// Error cases: no files, cancelled context, invalid -importcfg.
	if _, err := Compile(context.Background(), Options{Dir: dir}); err == nil {
		t.Fatal("expected error for empty Files")
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Compile(cancelled, Options{Dir: dir, Files: []string{pkgA}}); err == nil {
		t.Fatal("expected error for cancelled context")
	}
	if _, err := Compile(context.Background(), Options{Dir: dir, Files: []string{filepath.Join(dir, "missing.go")}}); err == nil {
		t.Fatal("expected error for missing source file")
	}
	if _, err := Compile(context.Background(), Options{Dir: dir, Files: []string{pkgA}, ImportCfg: filepath.Join(dir, "no-such-cfg")}); err == nil {
		t.Fatal("expected error for missing importcfg")
	}
	if _, err := Compile(context.Background(), Options{Dir: dir, Files: []string{pkgA}, GOOS: "invalidos", GOARCH: "invalidarch"}); err == nil {
		t.Fatal("expected error for invalid GOOS/GOARCH")
	}
}

func TestToolCompileImporterSourcesCachingAndEdgeCases(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	cacheDir := sharedToolCompileCache(t)

	// 1. GOROOT cache warm-up + cache hit + vendored stdlib package + runtime scope.
	stdFile := filepath.Join(root, "std.go")
	if err := os.WriteFile(stdFile, []byte("package p\n\nimport (\n\t\"fmt\"\n\t\"runtime\"\n\t\"unsafe\"\n)\n\nvar _ = fmt.Sprint(runtime.GOOS, unsafe.Sizeof(0))\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for pass := range 2 {
		res, err := Compile(context.Background(), Options{
			Files:        []string{stdFile},
			CacheDir:     cacheDir,
			CompilingRT:  pass == 1,
			EnvOverrides: map[string]string{"GOOS": "linux", "GOARCH": "amd64"},
		})
		if err != nil || res.Failed {
			t.Fatalf("pass %d std compile failed: res=%+v err=%v", pass, res, err)
		}
	}

	// 2. -I source subdir, -I bad object file, GOPATH/src lookup, sibling subdir, and missing pkg.
	incRoot := filepath.Join(root, "inc")
	if err := os.MkdirAll(filepath.Join(incRoot, "incsrc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(incRoot, "incsrc", "x.go"), []byte("package incsrc\nconst K = 7\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(incRoot, "badobj.a"), []byte("NOT_LLGO_MAGIC"), 0o644); err != nil {
		t.Fatal(err)
	}

	gopath := filepath.Join(root, "gopath")
	if err := os.MkdirAll(filepath.Join(gopath, "src", "gp/lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gopath, "src", "gp/lib", "lib.go"), []byte("package lib\nconst M = 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	work := filepath.Join(root, "work")
	if err := os.MkdirAll(filepath.Join(work, "sib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "sib", "sib.go"), []byte("package sib\nconst S = 5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	useAll := filepath.Join(work, "use.go")
	if err := os.WriteFile(useAll, []byte("package main\nimport (\n\t\"incsrc\"\n\t\"gp/lib\"\n\t\"sib\"\n)\nvar _ = incsrc.K + lib.M + sib.S\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := Compile(context.Background(), Options{
		Dir:          work,
		Files:        []string{useAll},
		IncludeDirs:  []string{incRoot},
		CacheDir:     cacheDir,
		EnvOverrides: map[string]string{"GOPATH": gopath},
	})
	if err != nil || res.Failed {
		t.Fatalf("multi-source import failed: res=%+v err=%v", res, err)
	}

	// Bad object format in -I and missing package produce clean typecheck diagnostics.
	useBad := filepath.Join(work, "bad.go")
	if err := os.WriteFile(useBad, []byte("package main\nimport _ \"badobj\"\nimport _ \"no/such/pkg\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resBad, err := Compile(context.Background(), Options{
		Dir:           work,
		Files:         []string{useBad},
		IncludeDirs:   []string{incRoot},
		UnlimitedErrs: true,
		CacheDir:      cacheDir,
	})
	if err != nil || !resBad.Failed || len(resBad.Diagnostics) < 2 {
		t.Fatalf("expected 2 import diagnostics, got res=%+v err=%v", resBad, err)
	}

	// 3. 32-bit target array/struct size limit & helper unit coverage.
	s32 := filepath.Join(work, "s32.go")
	if err := os.WriteFile(s32, []byte("package p\ntype Wrap struct { A [1 << 16]byte }\nvar c chan Wrap\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res32, err := Compile(context.Background(), Options{
		Dir:      work,
		Files:    []string{s32},
		GOOS:     "linux",
		GOARCH:   "386",
		CacheDir: cacheDir,
	})
	if err != nil || !res32.Failed || !strings.Contains(joinDiagMessages(res32.Diagnostics), "channel element type too large") {
		t.Fatalf("expected 32-bit chan struct limit error, got res=%+v err=%v", res32, err)
	}

	if m, ok := parseGoMinorVersion("1.17.3"); !ok || m != 17 {
		t.Fatalf("parseGoMinorVersion(1.17.3) = (%d, %v)", m, ok)
	}
	if _, ok := parseGoMinorVersion("go2.0"); ok {
		t.Fatal("expected go2.0 to return ok=false")
	}
	if _, ok := parseGoMinorVersion("bad"); ok {
		t.Fatal("expected bad to return ok=false")
	}
	if got := annotateLangVersionDiagnostic("requires go1.18 or later", "x.go", "1.17", nil); !strings.Contains(got, "-lang was set to go1.17") {
		t.Fatalf("annotateLangVersionDiagnostic(1.17) = %q", got)
	}
	if got := annotateLangVersionDiagnostic("requires go1.18 or later", "x.go", "", nil); got != "requires go1.18 or later" {
		t.Fatalf("annotateLangVersionDiagnostic(empty) = %q", got)
	}
	if got := releaseTagsForGoMinor(0); len(got) != 27 {
		t.Fatalf("releaseTagsForGoMinor(0) len = %d, want 27", len(got))
	}

	// Direct helper checks for GOEXPERIMENT tag filtering, scanner errors, and truncation.
	gotTags := applyGoExperimentTags([]string{"unix", "goexperiment.old"}, "foo,nobar,,baz")
	if !slices.Equal(gotTags, []string{"unix", "goexperiment.foo", "goexperiment.baz"}) {
		t.Fatalf("applyGoExperimentTags = %v", gotTags)
	}
	if gotNone := applyGoExperimentTags([]string{"unix", "goexperiment.old"}, "none"); !slices.Equal(gotNone, []string{"unix"}) {
		t.Fatalf("applyGoExperimentTags(none) = %v", gotNone)
	}
	singleScan := appendScannerDiagnostics(nil, &scanner.Error{
		Pos: token.Position{Filename: "x.go", Line: 2, Column: 3},
		Msg: "bad token",
	})
	singleScan = appendScannerDiagnostics(singleScan, errors.New("generic"))
	if len(singleScan) != 2 || singleScan[0].File != "x.go" || singleScan[1].Message != "generic" {
		t.Fatalf("appendScannerDiagnostics = %+v", singleScan)
	}
	trunc := truncateAtFirstError([]Diagnostic{
		{Message: "first"},
		{Message: "\tcont"},
		{Message: "second"},
	})
	if len(trunc) != 2 || trunc[1].Message != "\tcont" {
		t.Fatalf("truncateAtFirstError = %+v", trunc)
	}
	if len(truncateAtFirstError(nil)) != 0 {
		t.Fatal("expected empty truncateAtFirstError(nil)")
	}
}

func joinDiagMessages(ds []Diagnostic) string {
	var b strings.Builder
	for _, d := range ds {
		b.WriteString(d.Message)
		b.WriteByte('\n')
	}
	return b.String()
}

func TestToolCompileCyclesLocalDirTypeLimitsAndCacheKey(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	cacheDir := sharedToolCompileCache(t)

	// 1. Relative cycle: a -> ../b -> ../a, plus module root cycle: root -> sub -> root.
	dirA, dirB := filepath.Join(root, "a"), filepath.Join(root, "b")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirB, 0o755); err != nil {
		t.Fatal(err)
	}
	aFile := filepath.Join(dirA, "a.go")
	if err := os.WriteFile(aFile, []byte("package a\nimport _ \"../b\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirB, "b.go"), []byte("package b\nimport _ \"../a\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := Compile(context.Background(), Options{Dir: dirA, Files: []string{aFile}, CacheDir: cacheDir})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "import cycle not allowed") {
		t.Fatalf("expected relative import cycle diagnostic, got res=%+v err=%v", res, err)
	}

	ws, sub := filepath.Join(root, "ws"), filepath.Join(root, "ws", "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module example.com/cyc\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rootFile := filepath.Join(ws, "root.go")
	if err := os.WriteFile(rootFile, []byte("package root\nimport _ \"example.com/cyc/sub\"\nconst RootVal = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "sub.go"), []byte("package sub\nimport _ \"example.com/cyc\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = Compile(context.Background(), Options{Dir: ws, Files: []string{rootFile}, PkgPath: "example.com/cyc", CacheDir: cacheDir})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "import cycle not allowed") {
		t.Fatalf("expected root import cycle diagnostic, got res=%+v err=%v", res, err)
	}

	// 2. LocalImportDir (-D) precedence over source dir.
	srcDir, altDir := filepath.Join(root, "src"), filepath.Join(root, "alt")
	for _, d := range []string{filepath.Join(srcDir, "dep"), filepath.Join(altDir, "dep")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(srcDir, "dep", "dep.go"), []byte("package dep\nconst FromSrc = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(altDir, "dep", "dep.go"), []byte("package dep\nconst FromAlt = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mainFile := filepath.Join(srcDir, "main.go")
	if err := os.WriteFile(mainFile, []byte("package main\nimport \"./dep\"\nvar _ = dep.FromAlt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res, err = Compile(context.Background(), Options{
		Dir: srcDir, LocalImportDir: altDir, Files: []string{mainFile}, CacheDir: cacheDir,
	}); err != nil || res.Failed {
		t.Fatalf("expected -D (%s) to win over srcDir (%s), got res=%+v err=%v", altDir, srcDir, res, err)
	}

	// 3. Per-arch MaxWidth table, amd64/386 boundaries, and exponential DAG memoization.
	if archMaxWidth(&target.Spec{GOARCH: "amd64"}) != 1<<50 ||
		archMaxWidth(&target.Spec{GOARCH: "wasm"}) != 1<<50 ||
		archMaxWidth(&target.Spec{GOARCH: "386"}) != (1<<32)-1 ||
		archMaxWidth(&target.Spec{GOARCH: "mips"}) != (1<<31)-1 ||
		archMaxWidth(nil) != 1<<50 {
		t.Fatal("archMaxWidth table mismatch")
	}
	ok49 := filepath.Join(root, "ok49.go")
	ok2GiB := filepath.Join(root, "ok2gib.go")
	bad4GiB := filepath.Join(root, "bad4gib.go")
	if err := os.WriteFile(ok49, []byte("package p\ntype A [1 << 49]byte\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ok2GiB, []byte("package p\ntype A [1 << 30][2]byte\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad4GiB, []byte("package p\ntype A [1 << 30][4]byte\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res, err = Compile(context.Background(), Options{Dir: root, Files: []string{ok49}, GOOS: "linux", GOARCH: "amd64", CacheDir: cacheDir}); err != nil || res.Failed {
		t.Fatalf("expected [1<<49]byte to pass on amd64, got res=%+v err=%v", res, err)
	}
	if res, err = Compile(context.Background(), Options{Dir: root, Files: []string{ok2GiB}, GOOS: "linux", GOARCH: "386", CacheDir: cacheDir}); err != nil || res.Failed {
		t.Fatalf("expected [1<<30][2]byte to pass on 386, got res=%+v err=%v", res, err)
	}
	if res, err = Compile(context.Background(), Options{Dir: root, Files: []string{bad4GiB}, GOOS: "linux", GOARCH: "386", CacheDir: cacheDir}); err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "larger than address space") {
		t.Fatalf("expected [1<<30][4]byte to fail on 386, got res=%+v err=%v", res, err)
	}
	var dagSrc strings.Builder
	dagSrc.WriteString("package p\ntype T0 = struct { x byte }\n")
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&dagSrc, "type T%d = struct { a, b T%d }\n", i, i-1)
	}
	dagSrc.WriteString("var c chan T40\n")
	dagFile := filepath.Join(root, "dag40.go")
	if err := os.WriteFile(dagFile, []byte(dagSrc.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	res, err = Compile(context.Background(), Options{Dir: root, Files: []string{dagFile}, GOOS: "linux", GOARCH: "amd64", CacheDir: cacheDir})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "channel element type too large") {
		t.Fatalf("expected chan T40 too large, got res=%+v err=%v", res, err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("DAG type size check took too long (%v), missing memoization", time.Since(start))
	}

	// 4. Valid //go:uintptrkeepalive forms (bodyless, uintptrescapes, nosplit,
	// including across blank lines) and invalid blank-line binding without nosplit.
	kaFile := filepath.Join(root, "keepalive.go")
	kaSrc := "package p\n//go:uintptrkeepalive\nfunc extKA(uintptr)\n//go:uintptrkeepalive\n//go:uintptrescapes\nfunc escKA(uintptr) {}\n//go:uintptrkeepalive\n\n//go:nosplit\nfunc blankNSKA(uintptr) {}\n//go:uintptrkeepalive\n//go:nosplit\nfunc nsKA(uintptr) {}\n"
	if err := os.WriteFile(kaFile, []byte(kaSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if res, err = Compile(context.Background(), Options{Dir: root, Files: []string{kaFile}, Std: true, CacheDir: cacheDir}); err != nil || res.Failed {
		t.Fatalf("expected valid uintptrkeepalive cases to pass, got res=%+v err=%v", res, err)
	}
	kaBadFile := filepath.Join(root, "keepalive_bad.go")
	kaBadSrc := "package p\n//go:uintptrkeepalive\n\nfunc detKA(uintptr) {}\n"
	if err := os.WriteFile(kaBadFile, []byte(kaBadSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if res, err = Compile(context.Background(), Options{Dir: root, Files: []string{kaBadFile}, Std: true, CacheDir: cacheDir}); err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "go:uintptrkeepalive requires go:nosplit") {
		t.Fatalf("expected blank-line uintptrkeepalive without nosplit to fail, got res=%+v err=%v", res, err)
	}

	// 5. Cache hardening (symlink rejection + 0700) and cache-key separation.
	if runtime.GOOS != "windows" {
		realDir := filepath.Join(root, "real-cache")
		if err := os.MkdirAll(realDir, 0o700); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(root, "link-cache")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatal(err)
		}
		if _, err := Compile(context.Background(), Options{Dir: root, Files: []string{kaFile}, CacheDir: linkDir}); err == nil {
			t.Fatal("expected symlinked CacheDir to be rejected")
		}
	}
	hardenedCache := filepath.Join(root, "hardened-cache")
	useErrFile := filepath.Join(root, "useerr.go")
	if err := os.WriteFile(useErrFile, []byte("package p\nimport \"errors\"\nvar _ = errors.New(\"x\")\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res, err = Compile(context.Background(), Options{Dir: root, Files: []string{useErrFile}, CacheDir: hardenedCache}); err != nil || res.Failed {
		t.Fatalf("compile with hardened cache failed: res=%+v err=%v", res, err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(hardenedCache)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o700 {
			t.Fatalf("cacheDir perm = %o, want 0700", perm)
		}
	}
	k1 := computeGorootL1ActionID("errors", 1, 8, 8, 8, "linux", "amd64", "", false, nil, []string{"go1.27"}, []string{"a.go"}, [][]byte{[]byte("v1")})
	k2 := computeGorootL1ActionID("errors", 1, 4, 8, 8, "linux", "amd64", "", false, nil, []string{"go1.27"}, []string{"a.go"}, [][]byte{[]byte("v1")})
	k3 := computeGorootL1ActionID("errors", 1, 8, 8, 8, "linux", "amd64", "", false, []string{"goexperiment.foo"}, []string{"go1.27"}, []string{"a.go"}, [][]byte{[]byte("v1")})
	k4 := computeGorootL1ActionID("errors", 1, 8, 8, 8, "linux", "amd64", "", false, nil, []string{"go1.27"}, []string{"a.go"}, [][]byte{[]byte("v2")})
	if k1 == k2 || k1 == k3 || k4 == k1 {
		t.Fatalf("expected distinct cache keys across PtrSize/tags/content: k1=%x k2=%x k3=%x k4=%x", k1, k2, k3, k4)
	}
}

func TestToolCompileWindowsDriveImportAndWarmCacheAliasDiagnostics(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "warm-cache")

	// 1. Windows drive-letter import paths ("c:/foo", "c://foo") must report
	// invalid character rather than "import path cannot be absolute path".
	impFile := filepath.Join(dir, "imp_win.go")
	impSrc := "package main\nimport \"/foo\"\nimport \"c:/foo\"\nimport \"c://foo\"\n"
	if err := os.WriteFile(impFile, []byte(impSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := Compile(context.Background(), Options{
		Dir:           dir,
		Files:         []string{impFile},
		UnlimitedErrs: true,
		CacheDir:      cacheDir,
		GOOS:          "windows",
		GOARCH:        "amd64",
	})
	if err != nil || !res.Failed {
		t.Fatalf("expected import path diagnostics, got res=%+v err=%v", res, err)
	}
	diagByLine := make(map[int]string, len(res.Diagnostics))
	for _, d := range res.Diagnostics {
		diagByLine[d.Line] += d.Message + "\n"
	}
	if !strings.Contains(diagByLine[2], "import path cannot be absolute path") {
		t.Fatalf("line 2 (/foo) diag = %q, want absolute path error", diagByLine[2])
	}
	for _, ln := range []int{3, 4} {
		if !strings.Contains(diagByLine[ln], "invalid character") || strings.Contains(diagByLine[ln], "cannot be absolute") {
			t.Fatalf("line %d (drive import) diag = %q, want invalid character error", ln, diagByLine[ln])
		}
	}

	// 2. Warm L1 cache must preserve predeclared byte/rune alias names in
	// cross-package diagnostics (matching GOROOT/test/alias.go across cold & warm cache).
	aliasFile := filepath.Join(dir, "alias_warm.go")
	aliasSrc := `package main

import (
	"fmt"
	"unicode/utf8"
)

func main() {
	var x float64
	var ff fmt.Formatter
	var fs fmt.State
	ff.Format(fs, x)
	utf8.RuneStart(x)
}
`
	if err := os.WriteFile(aliasFile, []byte(aliasSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	for pass := range 2 {
		ares, aerr := Compile(context.Background(), Options{
			Dir:           dir,
			Files:         []string{aliasFile},
			UnlimitedErrs: true,
			CacheDir:      cacheDir,
		})
		if aerr != nil || !ares.Failed {
			t.Fatalf("pass %d: expected typecheck failure, got res=%+v err=%v", pass, ares, aerr)
		}
		joined := joinDiagMessages(ares.Diagnostics)
		if !strings.Contains(joined, "as rune value") || !strings.Contains(joined, "as byte value") {
			t.Fatalf("pass %d: expected byte/rune alias diagnostics, got:\n%s", pass, joined)
		}
	}
}

func TestToolCompileVendoredStdlibL1CachePkgIdentity(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")

	// Seed the L1 disk cache with crypto/ecdsa + net/http so vendored GOROOT
	// export blobs (vendor/golang.org/x/crypto/cryptobyte, .../asn1, .../bidi,
	// .../bidirule) exist on disk.
	seedFile := filepath.Join(dir, "seed.go")
	seedSrc := "package p\nimport (\n\t_ \"crypto/ecdsa\"\n\t_ \"net/http\"\n)\n"
	if err := os.WriteFile(seedFile, []byte(seedSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := Compile(context.Background(), Options{
		Dir:           dir,
		Files:         []string{seedFile},
		UnlimitedErrs: true,
		CacheDir:      cacheDir,
	})
	if err != nil || res.Failed {
		t.Fatalf("seed compile failed: res=%+v err=%v", res, err)
	}

	// Deterministic pointer-identity check: loading a vendored GOROOT package
	// first via its canonical "vendor/..." path (as export blobs do) and then
	// importing the unprefixed "golang.org/x/..." path must return the exact
	// same *go/types.Package instance.
	spec, err := target.Resolve("", "", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{})
	if err != nil {
		t.Fatalf("toolchain.ResolveGo: %v", err)
	}
	imp, err := newImporter(dir, Options{Dir: dir, CacheDir: cacheDir}, spec, goTC, cacheDir, true, "", "")
	if err != nil {
		t.Fatalf("newImporter: %v", err)
	}
	pVendor, err := imp.ImportFrom("vendor/golang.org/x/crypto/cryptobyte/asn1", "", 0)
	if err != nil {
		t.Fatalf("ImportFrom vendor path: %v", err)
	}
	pUnprefixed, err := imp.ImportFrom("golang.org/x/crypto/cryptobyte/asn1", "", 0)
	if err != nil {
		t.Fatalf("ImportFrom unprefixed path: %v", err)
	}
	if pVendor != pUnprefixed {
		t.Fatalf("vendored package identity split: %p != %p", pVendor, pUnprefixed)
	}

	// Also verify warm Compile on crypto/x509 + net/http succeeds cleanly.
	checkFile := filepath.Join(dir, "check.go")
	checkSrc := "package p\nimport (\n\t_ \"crypto/x509\"\n\t_ \"net/http\"\n)\n"
	if err := os.WriteFile(checkFile, []byte(checkSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = Compile(context.Background(), Options{
		Dir:           dir,
		Files:         []string{checkFile},
		UnlimitedErrs: true,
		CacheDir:      cacheDir,
	})
	if err != nil || res.Failed {
		t.Fatalf("warm vendored-stdlib compile failed: res=%+v err=%v", res, err)
	}
}
