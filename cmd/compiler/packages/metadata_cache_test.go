// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package packages

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMetadataGraphRoundTripAndPreloadedLLGoFilesZeroLoadMetadata(t *testing.T) {
	dir := t.TempDir()
	depDir := filepath.Join(dir, "dep")
	patchDir := filepath.Join(dir, "patchdep")
	for _, d := range []string{depDir, patchDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mainGo := filepath.Join(dir, "main.go")
	depGo := filepath.Join(depDir, "dep.go")
	patchDepGo := filepath.Join(patchDir, "patchdep.go")
	patchFile := filepath.Join(dir, "patch.go")
	if err := os.WriteFile(mainGo, []byte("package main\nimport \"example.org/dep\"\nfunc main(){ _ = dep.Val }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(depGo, []byte("package dep\nconst Val = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(patchDepGo, []byte("package patchdep\nconst Extra = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	patchSrc := []byte("package main\nimport \"example.org/patchdep\"\nvar _ = patchdep.Extra\n")

	depPkg := &Package{
		ID:              "example.org/dep",
		Name:            "dep",
		PkgPath:         "example.org/dep",
		Dir:             depDir,
		GoFiles:         []string{depGo},
		CompiledGoFiles: []string{depGo},
		IgnoredFiles:    []string{filepath.Join(depDir, "ignored.go")},
		EmbedPatterns:   []string{filepath.Join(depDir, "data/*/*.txt")},
		Imports:         map[string]*Package{},
	}
	patchDepPkg := &Package{
		ID:              "example.org/patchdep",
		Name:            "patchdep",
		PkgPath:         "example.org/patchdep",
		Dir:             patchDir,
		GoFiles:         []string{patchDepGo},
		CompiledGoFiles: []string{patchDepGo},
		Imports:         map[string]*Package{},
	}
	mainPkg := &Package{
		ID:              "example.org/app",
		Name:            "main",
		PkgPath:         "example.org/app",
		Dir:             dir,
		GoFiles:         []string{mainGo},
		CompiledGoFiles: []string{mainGo},
		Imports:         map[string]*Package{"example.org/dep": depPkg},
	}

	raw, err := MarshalMetadataGraph([]*Package{mainPkg}, nil)
	if err != nil {
		t.Fatalf("MarshalMetadataGraph: %v", err)
	}
	decoded, err := UnmarshalMetadataGraph(raw)
	if err != nil {
		t.Fatalf("UnmarshalMetadataGraph: %v", err)
	}
	if len(decoded) != 1 || decoded[0].ID != "example.org/app" || decoded[0].Imports["example.org/dep"] == nil {
		t.Fatalf("decoded graph mismatch: %+v", decoded)
	}
	if got := decoded[0].Imports["example.org/dep"].IgnoredFiles; len(got) != 1 || filepath.Base(got[0]) != "ignored.go" {
		t.Fatalf("IgnoredFiles lost: %v", got)
	}

	// Verify LoadExWithPreloadedMetadataAndExtra resolves LLGoFiles patch import
	// purely from preloaded packages without calling LoadMetadata (invalid GOROOT
	// would fail immediately if LoadMetadata were invoked).
	dedup := NewDeduper()
	dedup.SetLLGoFiles(map[string][]string{"example.org/app": {patchFile}})
	cfg := &Config{
		Mode: NeedName | NeedFiles | NeedCompiledGoFiles | NeedImports | NeedTypes | NeedSyntax,
		Dir:  dir,
		Env:  []string{"GOROOT=" + t.TempDir()},
	}
	loaded, err := LoadExWithPreloadedMetadataAndExtra(dedup, nil, cfg, "", map[string][]byte{patchFile: patchSrc}, decoded, []*Package{patchDepPkg})
	if err != nil {
		t.Fatalf("LoadExWithPreloadedMetadataAndExtra unexpectedly fell back to LoadMetadata: %v", err)
	}
	if loaded[0].Imports["example.org/patchdep"] == nil {
		t.Fatal("expected patchdep import to be attached from preloaded extra packages")
	}
}
