// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/cmd/compiler/packages"
)

func TestCgoGoOverlay(t *testing.T) {
	dir := t.TempDir()
	backing := filepath.Join(dir, "backing.go")
	overlayJSON := filepath.Join(dir, "overlay.json")
	raw, _ := json.Marshal(map[string]any{
		"Replace": map[string]string{
			"rel/a.go":                   "sub/b.go",
			filepath.Join(dir, "abs.go"): backing,
		},
	})
	if err := os.WriteFile(overlayJSON, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	// Separate "-overlay <path>" flag form.
	got, err := cgoGoOverlay(&packages.Config{Dir: dir, BuildFlags: []string{"-overlay", "overlay.json"}})
	if err != nil {
		t.Fatalf("cgoGoOverlay(-overlay rel): %v", err)
	}
	if got[filepath.Join(dir, "rel/a.go")] != filepath.Join(dir, "sub/b.go") || got[filepath.Join(dir, "abs.go")] != backing {
		t.Fatalf("unexpected overlay map: %+v", got)
	}

	// Combined "-overlay=<path>" flag form.
	gotEq, err := cgoGoOverlay(&packages.Config{Dir: dir, BuildFlags: []string{"-overlay=" + overlayJSON}})
	if err != nil || len(gotEq) != 2 {
		t.Fatalf("cgoGoOverlay(-overlay=abs) = (%+v, %v)", gotEq, err)
	}

	// Missing overlay file errors cleanly.
	if _, err := cgoGoOverlay(&packages.Config{Dir: dir, BuildFlags: []string{"-overlay=missing.json"}}); err == nil {
		t.Fatal("expected error for missing overlay file")
	}

	// Malformed overlay JSON errors cleanly.
	badJSON := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badJSON, []byte("{bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := cgoGoOverlay(&packages.Config{Dir: dir, BuildFlags: []string{"-overlay=" + badJSON}}); err == nil {
		t.Fatal("expected error for malformed overlay JSON")
	}

	// refreshCgoMetadata propagates overlay errors before launching workers.
	ctx := &context{buildConf: NewDefaultConf(ModeBuild), sourceDigests: new(sourceDigests)}
	pkg := &packages.Package{
		ID:              "example.com/cgobadoverlay",
		GoFiles:         []string{filepath.Join(dir, "a.go")},
		CompiledGoFiles: []string{filepath.Join(dir, "gen.go")},
	}
	if err := ctx.refreshCgoMetadata([]*packages.Package{pkg}, &packages.Config{Dir: dir, BuildFlags: []string{"-overlay=" + badJSON}}); err == nil {
		t.Fatal("expected refreshCgoMetadata to propagate overlay error")
	}
}

func TestReadCgoGeneratedFilesInvalidation(t *testing.T) {
	dir := t.TempDir()
	genFile := filepath.Join(dir, "cgo_gen.go")
	if err := os.WriteFile(genFile, []byte("package p\nconst V = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := &context{sourceDigests: new(sourceDigests)}
	recPath := filepath.Join(dir, "rec.json")

	// Missing receipt returns nil.
	if got := ctx.readCgoGeneratedFiles(recPath, "k1", nil); got != nil {
		t.Fatalf("missing receipt = %v, want nil", got)
	}

	// Corrupt JSON returns nil.
	if err := os.WriteFile(recPath, []byte("{bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := ctx.readCgoGeneratedFiles(recPath, "k1", nil); got != nil {
		t.Fatalf("corrupt receipt = %v, want nil", got)
	}

	sum, err := ctx.sourceDigests.hash(genFile, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeRec := func(key, hash string) {
		raw, _ := json.Marshal(cgoGeneratedRecord{
			Input: key,
			Files: []fileDigest{{Path: genFile, ContentHash: hash}},
		})
		if err := os.WriteFile(recPath, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Key mismatch returns nil.
	writeRec("other-key", sum)
	if got := ctx.readCgoGeneratedFiles(recPath, "k1", nil); got != nil {
		t.Fatalf("mismatched key = %v, want nil", got)
	}

	// Valid receipt hits.
	writeRec("k1", sum)
	if got := ctx.readCgoGeneratedFiles(recPath, "k1", nil); len(got) != 1 || got[0] != genFile {
		t.Fatalf("valid receipt = %v, want [%s]", got, genFile)
	}

	// Tampering with generated file content invalidates the receipt.
	ctx.sourceDigests = new(sourceDigests)
	if err := os.WriteFile(genFile, []byte("package p\nconst V = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := ctx.readCgoGeneratedFiles(recPath, "k1", nil); got != nil {
		t.Fatalf("tampered file = %v, want nil", got)
	}
}

func TestHasCgoBindingPragma(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want bool
	}{
		{"plain", "package p\nfunc f() {}\n", false},
		{"string_literal", "package p\nvar s = \"//cgo:func foo\"\n", false},
		{"block_comment", "package p\n/* //cgo:var x */\n", false},
		{"unknown_directive", "package p\n//cgo:unknown foo\n", false},
		{"func", "package p\n//cgo:func foo\n", true},
		{"var", "package p\n//cgo:var x\n", true},
		{"type", "package p\n//cgo:type T\n", true},
		{"const", "package p\n//cgo:const C\n", true},
		{"dynload", "package p\n//cgo:dynload lib\n", true},
	}
	for _, tc := range cases {
		if got := hasCgoBindingPragma([]byte(tc.src)); got != tc.want {
			t.Errorf("hasCgoBindingPragma(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestRefreshCgoPackagePaths(t *testing.T) {
	dir := t.TempDir()
	cacheDir := t.TempDir()
	oldCacheRoot := cacheRootFunc
	cacheRootFunc = func() string { return cacheDir }
	t.Cleanup(func() { cacheRootFunc = oldCacheRoot })

	newCtx := func(toolTags []string) *context {
		conf := NewDefaultConf(ModeBuild)
		conf.Verbose = true
		conf.toolTags = toolTags
		return &context{
			buildConf:     conf,
			sourceDigests: new(sourceDigests),
			cacheManager:  newCacheManager(),
			commands:      commandEnv{dir: dir},
		}
	}

	// Non-cgo file (no import "C") returns nil early.
	plainPath := filepath.Join(dir, "plain.go")
	if err := os.WriteFile(plainPath, []byte("package p\nimport \"fmt\"\nvar _ = fmt.Sprint\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pPlain := &packages.Package{ID: "example.com/p", GoFiles: []string{plainPath}, CompiledGoFiles: []string{filepath.Join(dir, "gen.go")}}
	if err := newCtx(nil).refreshCgoPackage(&packages.Config{Dir: dir}, pPlain, nil, nil); err != nil {
		t.Fatalf("non-cgo refreshCgoPackage: %v", err)
	}

	// Overlay physical file read + //cgo:func with goexperiment.cgobindings skips refresh.
	overridePath := filepath.Join(dir, "override.go")
	if err := os.WriteFile(overridePath, []byte("package p\n//cgo:func foo\nimport \"C\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	logicalPath := filepath.Join(dir, "logical.go")
	pBinding := &packages.Package{ID: "example.com/p", GoFiles: []string{logicalPath}, CompiledGoFiles: []string{filepath.Join(dir, "gen.go")}}
	if err := newCtx([]string{"goexperiment.cgobindings"}).refreshCgoPackage(&packages.Config{Dir: dir}, pBinding, map[string]string{logicalPath: overridePath}, nil); err != nil {
		t.Fatalf("cgobindings refreshCgoPackage: %v", err)
	}

	// Missing source file returns error (and refreshCgoMetadata propagates worker errors).
	missingPath := filepath.Join(dir, "missing.go")
	pMissing := &packages.Package{ID: "example.com/missing", GoFiles: []string{missingPath}, CompiledGoFiles: []string{filepath.Join(dir, "gen.go")}}
	if err := newCtx(nil).refreshCgoMetadata([]*packages.Package{pMissing}, &packages.Config{Dir: dir}); err == nil {
		t.Fatal("expected error for missing source file")
	}

	// Syntax error in Go file returns parse error.
	badSyntax := filepath.Join(dir, "syntax.go")
	if err := os.WriteFile(badSyntax, []byte("package p\nimport (\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pSyntax := &packages.Package{ID: "example.com/syntax", GoFiles: []string{badSyntax}, CompiledGoFiles: []string{filepath.Join(dir, "gen.go")}}
	if err := newCtx(nil).refreshCgoPackage(&packages.Config{Dir: dir}, pSyntax, nil, nil); err == nil {
		t.Fatal("expected syntax error")
	}

	// Uncertified compiler error falls back to reloadCgoGeneratedFiles (which fails cleanly on bogus package).
	cgoSrc := filepath.Join(dir, "cgo.go")
	if err := os.WriteFile(cgoSrc, []byte("package p\n/*\n#include <stdint.h>\n*/\nimport \"C\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pUncert := &packages.Package{
		ID:              "example.com/uncert",
		PkgPath:         "example.com/uncert",
		Dir:             dir,
		GoFiles:         []string{cgoSrc},
		CompiledGoFiles: []string{filepath.Join(dir, "gen.go")},
	}
	failCompiler := func() (*cgoMetadataCompiler, error) {
		return nil, errors.New("probe rejected")
	}
	if err := newCtx(nil).refreshCgoPackage(&packages.Config{Dir: dir}, pUncert, nil, failCompiler); err == nil {
		t.Fatal("expected reload failure for nonexistent module package")
	}
	if _, err := newCtx(nil).cgoTypeInputKey(&packages.Config{Dir: dir}, pUncert, cgoSrc, nil, nil, failCompiler); err == nil {
		t.Fatal("expected cgoTypeInputKey to propagate compiler error")
	}

	// Invalid #cgo directive triggers preamble parse error.
	badCgo := filepath.Join(dir, "badcgo.go")
	if err := os.WriteFile(badCgo, []byte("package p\n// #cgo CFLAGS: \"unterminated\nimport \"C\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pBadCgo := &packages.Package{ID: "example.com/badcgo", GoFiles: []string{badCgo}, CompiledGoFiles: []string{filepath.Join(dir, "gen.go")}}
	if err := newCtx(nil).refreshCgoPackage(&packages.Config{Dir: dir}, pBadCgo, nil, failCompiler); err == nil {
		t.Fatal("expected preamble parse error for unterminated quote")
	}
}

func TestLoadCgoMetadataCompilerErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell stub for fake go binary")
	}
	// Missing GOROOT/bin/go.
	if _, err := loadCgoMetadataCompiler(&packages.Config{
		Dir: t.TempDir(),
		Env: []string{"GOROOT=" + t.TempDir()},
	}); err == nil {
		t.Fatal("expected error for missing go binary")
	}

	makeFakeGo := func(t *testing.T, output string) string {
		t.Helper()
		goroot := t.TempDir()
		binDir := filepath.Join(goroot, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\nprintf '%s' '" + strings.ReplaceAll(output, "'", "'\\''") + "'\n"
		goBin := filepath.Join(binDir, "go")
		if err := os.WriteFile(goBin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return goroot
	}

	// Malformed JSON from `go env -json`.
	if _, err := loadCgoMetadataCompiler(&packages.Config{
		Dir: t.TempDir(),
		Env: []string{"GOROOT=" + makeFakeGo(t, "{bad")},
	}); err == nil {
		t.Fatal("expected JSON decode error")
	}

	// Empty CC.
	if _, err := loadCgoMetadataCompiler(&packages.Config{
		Dir: t.TempDir(),
		Env: []string{"GOROOT=" + makeFakeGo(t, `{"CC":"","GOGCCFLAGS":""}`)},
	}); err == nil {
		t.Fatal("expected invalid CC error")
	}

	// Nonexistent CC binary on PATH.
	if _, err := loadCgoMetadataCompiler(&packages.Config{
		Dir: t.TempDir(),
		Env: []string{"GOROOT=" + makeFakeGo(t, `{"CC":"definitely_no_such_compiler_xyz","GOGCCFLAGS":""}`), "PATH=" + t.TempDir()},
	}); err == nil {
		t.Fatal("expected ErrNotFound for missing CC")
	}

	// CC binary fails --version.
	failCCDir := t.TempDir()
	failCC := filepath.Join(failCCDir, "failcc")
	if err := os.WriteFile(failCC, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := loadCgoMetadataCompiler(&packages.Config{
		Dir: t.TempDir(),
		Env: []string{"GOROOT=" + makeFakeGo(t, `{"CC":"`+failCC+`","GOGCCFLAGS":""}`)},
	}); err == nil {
		t.Fatal("expected --version failure")
	}

	// Unterminated quote in GOGCCFLAGS.
	okCC := filepath.Join(failCCDir, "okcc")
	if err := os.WriteFile(okCC, []byte("#!/bin/sh\necho ok-1.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := loadCgoMetadataCompiler(&packages.Config{
		Dir: t.TempDir(),
		Env: []string{"GOROOT=" + makeFakeGo(t, `{"CC":"`+okCC+`","GOGCCFLAGS":"\"unterminated"}`)},
	}); err == nil {
		t.Fatal("expected GOGCCFLAGS parse error")
	}

	// Valid CC + GOGCCFLAGS with -arch and -m flags.
	comp, err := loadCgoMetadataCompiler(&packages.Config{
		Dir: t.TempDir(),
		Env: []string{"GOROOT=" + makeFakeGo(t, `{"CC":"`+okCC+`","GOGCCFLAGS":"-fPIC -arch arm64 -m64 -pthread"}`)},
	})
	if err != nil {
		t.Fatalf("loadCgoMetadataCompiler valid failed: %v", err)
	}
	if got := strings.Join(comp.archFlags, " "); got != "-arch arm64 -m64" {
		t.Fatalf("archFlags = %q, want %q", got, "-arch arm64 -m64")
	}

	// Cache must re-resolve relative CC against PATH so a newly shadowing
	// compiler in an earlier PATH entry invalidates the cached compiler.
	cacheDir := t.TempDir()
	oldCacheRoot := cacheRootFunc
	cacheRootFunc = func() string { return cacheDir }
	t.Cleanup(func() { cacheRootFunc = oldCacheRoot })
	t.Setenv(llgoBuildCache, "1")

	earlyDir := t.TempDir()
	lateDir := t.TempDir()
	lateCC := filepath.Join(lateDir, "benchcc")
	if err := os.WriteFile(lateCC, []byte("#!/bin/sh\necho late-1.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	fakeGoRelCC := makeFakeGo(t, `{"CC":"benchcc","GOGCCFLAGS":""}`)
	relCfg := &packages.Config{
		Dir: t.TempDir(),
		Env: []string{"GOROOT=" + fakeGoRelCC, "PATH=" + earlyDir + string(os.PathListSeparator) + lateDir},
	}
	cLate1, err := loadCgoMetadataCompiler(relCfg)
	if err != nil {
		t.Fatalf("loadCgoMetadataCompiler cold late failed: %v", err)
	}
	if cLate1.config.CC != lateCC {
		t.Fatalf("cold CC = %q, want %q", cLate1.config.CC, lateCC)
	}
	// Warm hit still returns lateCC.
	cLate2, err := loadCgoMetadataCompiler(relCfg)
	if err != nil || cLate2.config.CC != lateCC {
		t.Fatalf("warm CC = (%+v, %v), want %q", cLate2, err, lateCC)
	}
	// Add shadowing benchcc in earlyDir with PATH unchanged.
	earlyCC := filepath.Join(earlyDir, "benchcc")
	if err := os.WriteFile(earlyCC, []byte("#!/bin/sh\necho early-2.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cEarly, err := loadCgoMetadataCompiler(relCfg)
	if err != nil {
		t.Fatalf("loadCgoMetadataCompiler after shadow failed: %v", err)
	}
	if cEarly.config.CC != earlyCC {
		t.Fatalf("shadowed CC = %q, want %q", cEarly.config.CC, earlyCC)
	}
}

func TestReloadCgoGeneratedFilesPaths(t *testing.T) {
	dir := t.TempDir()
	goMod := filepath.Join(dir, "go.mod")
	if err := os.WriteFile(goMod, []byte("module example.com/reloadtest\n\ngo 1.20\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mainGo := filepath.Join(dir, "main.go")
	if err := os.WriteFile(mainGo, []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &packages.Config{Dir: dir, Env: append(os.Environ(), "GOWORK=off")}

	// LoadMetadata error (bad GOROOT).
	badCfg := &packages.Config{Dir: dir, Env: []string{"GOROOT=" + t.TempDir()}}
	if err := reloadCgoGeneratedFiles(badCfg, &packages.Package{ID: "example.com/reloadtest", PkgPath: "example.com/reloadtest"}, "k"); err == nil {
		t.Fatal("expected LoadMetadata error")
	}

	// Missing package ID in loaded result (covers ForTest and ID mismatch + missing package).
	if err := reloadCgoGeneratedFiles(cfg, &packages.Package{
		ID:      "example.com/reloadtest [nonexistent.test]",
		PkgPath: "example.com/reloadtest",
		ForTest: "example.com/reloadtest",
	}, "k"); err == nil || !strings.Contains(err.Error(), "missing from go list") {
		t.Fatalf("expected missing from go list error, got %v", err)
	}

	// command-line-arguments path succeeds and updates CompiledGoFiles.
	claPkg := &packages.Package{
		ID:      "command-line-arguments",
		PkgPath: "command-line-arguments",
		GoFiles: []string{mainGo},
	}
	if err := reloadCgoGeneratedFiles(cfg, claPkg, "k"); err != nil {
		t.Fatalf("reloadCgoGeneratedFiles command-line-arguments failed: %v", err)
	}
	if len(claPkg.CompiledGoFiles) == 0 {
		t.Fatal("expected CompiledGoFiles to be populated")
	}
}
