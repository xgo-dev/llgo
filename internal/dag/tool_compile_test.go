package dag

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestToolCompileMultiPackageImportCfgAndWorkspace(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")

	// 1. Compile package a -> a.o, then compile package b importing a via -importcfg.
	aPath := filepath.Join(root, "a.go")
	if err := os.WriteFile(aPath, []byte("package a\n\nimport \"fmt\"\n\nfunc Hello() string { return fmt.Sprint(42) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	aObj := filepath.Join(root, "a.o")
	resA, err := ToolCompile(context.Background(), ToolCompileOptions{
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
	resB, err := ToolCompile(context.Background(), ToolCompileOptions{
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
	resWS, err := ToolCompile(context.Background(), ToolCompileOptions{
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
	dir := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")

	writeSrc := func(name, content string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// Syntax error path.
	syn := writeSrc("syn.go", "package p\nfunc f( {\n")
	res, err := ToolCompile(context.Background(), ToolCompileOptions{
		Dir: dir, Files: []string{syn}, UnlimitedErrs: true, CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || len(res.Diagnostics) == 0 {
		t.Fatalf("expected syntax failure, got res=%+v err=%v", res, err)
	}

	// Mismatched package names across multiple files.
	p1 := writeSrc("p1.go", "package a\n")
	p2 := writeSrc("p2.go", "package b\n")
	res, err = ToolCompile(context.Background(), ToolCompileOptions{
		Dir: dir, Files: []string{p1, p2}, CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || !strings.Contains(res.Diagnostics[0].Message, "found packages a") {
		t.Fatalf("expected package mismatch, got res=%+v err=%v", res, err)
	}

	// -nolocalimports + absolute import + non-canonical import.
	impBad := writeSrc("impbad.go", "package p\nimport _ \"./rel\"\nimport _ \"/abs/path\"\nimport _ \"unicode//utf8\"\n")
	res, err = ToolCompile(context.Background(), ToolCompileOptions{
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
	res, err = ToolCompile(context.Background(), ToolCompileOptions{
		Dir: dir, Files: []string{comp}, Complete: true, CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || len(res.Diagnostics) != 1 || res.Diagnostics[0].Message != "missing function body" {
		t.Fatalf("unexpected -complete diagnostics: %+v err=%v", res, err)
	}

	// Directive checks: //go:embed version, missing import "embed", //go:noescape on body, //go:uintptrkeepalive without nosplit.
	embOld := writeSrc("embold.go", "package p\nimport _ \"embed\"\n//go:embed embold.go\nvar s string\n")
	res, err = ToolCompile(context.Background(), ToolCompileOptions{
		Dir: dir, Files: []string{embOld}, Lang: "go1.15", CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "go:embed requires go1.16 or later") {
		t.Fatalf("expected go:embed version error, got %+v err=%v", res, err)
	}

	embNoImp := writeSrc("embnoimp.go", "package p\n//go:embed embnoimp.go\nvar s string\n")
	res, err = ToolCompile(context.Background(), ToolCompileOptions{
		Dir: dir, Files: []string{embNoImp}, CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), `import "embed"`) {
		t.Fatalf("expected missing embed import error, got %+v err=%v", res, err)
	}

	pragmas := writeSrc("pragmas.go", "package p\n//go:noescape\nfunc withBody() {}\n//go:uintptrkeepalive\nfunc needNoSplit(uintptr) {}\n")
	res, err = ToolCompile(context.Background(), ToolCompileOptions{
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
	res, err = ToolCompile(context.Background(), ToolCompileOptions{
		Dir: dir, Files: []string{limits}, CacheDir: cacheDir,
	})
	if err != nil || !res.Failed {
		t.Fatalf("expected type limit errors, got %+v err=%v", res, err)
	}
	lJoined := joinDiagMessages(res.Diagnostics)
	if !strings.Contains(lJoined, "channel element type too large") || !strings.Contains(lJoined, "larger than address space") {
		t.Fatalf("unexpected type limit diagnostics:\n%s", lJoined)
	}

	// -lang=go1.17 version annotation + pre-1.18 ineffectual linkname tolerance.
	langFile := writeSrc("lang.go", "package p\ntype T[X any] struct{}\n")
	res, err = ToolCompile(context.Background(), ToolCompileOptions{
		Dir: dir, Files: []string{langFile}, Lang: "go1.17", CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "-lang was set to go1.17; check go.mod") {
		t.Fatalf("expected -lang suffix diagnostic, got %+v err=%v", res, err)
	}

	pre118Link := writeSrc("pre118.go", "package p\nimport _ \"unsafe\"\n//go:linkname ghost ghost\n")
	res, err = ToolCompile(context.Background(), ToolCompileOptions{
		Dir: dir, Files: []string{pre118Link}, Lang: "go1.17", CacheDir: cacheDir,
	})
	if err != nil || res.Failed {
		t.Fatalf("expected pre-1.18 linkname to pass, got %+v err=%v", res, err)
	}

	// Per-file //go:build go1.21 version annotation.
	buildVer := writeSrc("bver.go", "//go:build go1.21\n\npackage p\nfunc f() { for range 10 {} }\n")
	res, err = ToolCompile(context.Background(), ToolCompileOptions{
		Dir: dir, Files: []string{buildVer}, CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "file declares //go:build go1.21") {
		t.Fatalf("expected //go:build version annotation, got %+v err=%v", res, err)
	}

	// Error cases: no files, cancelled context, invalid -importcfg.
	if _, err := ToolCompile(context.Background(), ToolCompileOptions{Dir: dir}); err == nil {
		t.Fatal("expected error for empty Files")
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ToolCompile(cancelled, ToolCompileOptions{Dir: dir, Files: []string{p1}}); err == nil {
		t.Fatal("expected error for cancelled context")
	}
	if _, err := ToolCompile(context.Background(), ToolCompileOptions{Dir: dir, Files: []string{filepath.Join(dir, "missing.go")}}); err == nil {
		t.Fatal("expected error for missing source file")
	}
	if _, err := ToolCompile(context.Background(), ToolCompileOptions{Dir: dir, Files: []string{p1}, ImportCfg: filepath.Join(dir, "no-such-cfg")}); err == nil {
		t.Fatal("expected error for missing importcfg")
	}
	if _, err := ToolCompile(context.Background(), ToolCompileOptions{Dir: dir, Files: []string{p1}, GOOS: "invalidos", GOARCH: "invalidarch"}); err == nil {
		t.Fatal("expected error for invalid GOOS/GOARCH")
	}
}

func TestToolCompileImporterSourcesCachingAndEdgeCases(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")

	// 1. GOROOT cache warm-up + cache hit + vendored stdlib package + runtime scope.
	stdFile := filepath.Join(root, "std.go")
	if err := os.WriteFile(stdFile, []byte("package p\n\nimport (\n\t\"fmt\"\n\t\"runtime\"\n\t\"unsafe\"\n)\n\nvar _ = fmt.Sprint(runtime.GOOS, unsafe.Sizeof(0))\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for pass := range 2 {
		res, err := ToolCompile(context.Background(), ToolCompileOptions{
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
	res, err := ToolCompile(context.Background(), ToolCompileOptions{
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
	resBad, err := ToolCompile(context.Background(), ToolCompileOptions{
		Dir:           work,
		Files:         []string{useBad},
		IncludeDirs:   []string{incRoot},
		UnlimitedErrs: true,
		CacheDir:      cacheDir,
	})
	if err != nil || !resBad.Failed || len(resBad.Diagnostics) < 2 {
		t.Fatalf("expected 2 import diagnostics, got res=%+v err=%v", resBad, err)
	}

	// 3. 32-bit target array/struct size limit & parseGoMinorVersion helpers.
	s32 := filepath.Join(work, "s32.go")
	if err := os.WriteFile(s32, []byte("package p\ntype Wrap struct { A [1 << 16]byte }\nvar c chan Wrap\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res32, err := ToolCompile(context.Background(), ToolCompileOptions{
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
}

func joinDiagMessages(ds []ToolCompileDiagnostic) string {
	var b strings.Builder
	for _, d := range ds {
		b.WriteString(d.Message)
		b.WriteByte('\n')
	}
	return b.String()
}
