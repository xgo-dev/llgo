// Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
// Licensed under the Apache License, Version 2.0.

package sizereport

import (
	"debug/macho"
	"os"
	"path/filepath"
	"testing"
)

func TestCoroGenericAndMetadataClassifiers(t *testing.T) {
	coroCases := []struct {
		sym      string
		wantBase string
		wantRole string
		wantOK   bool
	}{
		{"main.Worker$resume", "main.Worker", "resume", true},
		{"main.Worker$sb$resume", "main.Worker", "single-body-resume", true},
		{"main.Worker$c2$sb$resume", "main.Worker", "single-body-resume", true},
		{"main.Worker$resumeUnwind", "main.Worker", "resume-unwind", true},
		{"main.Worker$deferUnwind$resume", "main.Worker", "defer-unwind-resume", true},
		{"(*net/http.Request).write$resume", "(*net/http.Request).write", "resume", true},
		{"main.Worker", "", "", false},
	}
	for _, tc := range coroCases {
		base, role, ok := CoroBaseSymbol(tc.sym)
		if ok != tc.wantOK || base != tc.wantBase || role != tc.wantRole {
			t.Errorf("CoroBaseSymbol(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.sym, base, role, ok, tc.wantBase, tc.wantRole, tc.wantOK)
		}
	}

	if !IsCoroRuntimeHelper("__llgo.coro.ensureFrame") || !IsCoroRuntimeHelper("runtime.coroAlloc") || IsCoroRuntimeHelper("main.foo") {
		t.Fatal("unexpected IsCoroRuntimeHelper classification")
	}

	genCases := []struct {
		sym      string
		wantBase string
		wantArgs string
		wantOK   bool
	}{
		{"slices.SortFunc[[]io/fs.DirEntry,io/fs.DirEntry]", "slices.SortFunc[...]", "[]io/fs.DirEntry,io/fs.DirEntry", true},
		{"(*example.com/app.Box[int]).Get", "(*example.com/app.Box[...]).Get", "int", true},
		{"(*example.com/app.Box[map[string]int]).Get$sb$resume", "(*example.com/app.Box[...]).Get", "map[string]int", true},
		{"[]_llgo_float64", "", "", false},
		{"rtti.type.[16]net/http.Header", "", "", false},
		{"main.regular", "", "", false},
	}
	for _, tc := range genCases {
		base, args, ok := GenericBaseSymbol(tc.sym)
		if ok != tc.wantOK || base != tc.wantBase || args != tc.wantArgs {
			t.Errorf("GenericBaseSymbol(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.sym, base, args, ok, tc.wantBase, tc.wantArgs, tc.wantOK)
		}
	}

	pkgs := []Package{{Path: "net/http", Module: "std"}}
	res := newNameResolver(LevelPackage, pkgs)
	if got := res.resolve("(*net/http.Request).write"); got != "net/http" {
		t.Fatalf("resolve method receiver = %q, want net/http", got)
	}
	if got := res.resolveModule("(*net/http.Request).write"); got != "std" {
		t.Fatalf("resolveModule method receiver = %q, want std", got)
	}
}

func TestAnalyzeDetailsMachOELFAndSummaries(t *testing.T) {
	// Mach-O __llgo_pcln sections in __TEXT must classify as rodata/pcln.
	for _, name := range []string{"__llgo_pcln", "__llgo_pcln_data", "__llgo_pcln_str"} {
		sec := &macho.Section{SectionHeader: macho.SectionHeader{Name: name, Seg: "__TEXT"}}
		if got := machoSectionKind(sec); got != sectionROData {
			t.Fatalf("machoSectionKind(%s) = %v, want sectionROData", name, got)
		}
		if cat := classifySectionCategory(name, "__TEXT", sectionROData, false); cat != CatPCLN {
			t.Fatalf("classifySectionCategory(%s) = %q, want %q", name, cat, CatPCLN)
		}
	}

	dir := t.TempDir()
	machoPath := filepath.Join(dir, "app.macho")
	if err := os.WriteFile(machoPath, machoSizeFixture(t, true), 0o600); err != nil {
		t.Fatal(err)
	}
	pkgs := []Package{{Path: "example.com/app/pkg", Module: "example.com/app"}}
	mrep, err := Analyze(machoPath, Options{Level: LevelPackage, Packages: pkgs, IncludeDetails: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(mrep.Sections) < 4 || len(mrep.Symbols) == 0 {
		t.Fatalf("expected Mach-O sections and symbols, got secs=%d syms=%d", len(mrep.Sections), len(mrep.Symbols))
	}
	meta := SummarizeMetadata(mrep)
	if meta.DWARFBytes != 64 {
		t.Fatalf("expected 64 DWARF bytes in Mach-O fixture, got %+v", meta)
	}

	elfPath := filepath.Join(dir, "app.elf")
	if err := os.WriteFile(elfPath, elfSizeFixture(t, true), 0o600); err != nil {
		t.Fatal(err)
	}
	erep, err := Analyze(elfPath, Options{Level: LevelPackage, Packages: []Package{{Path: "pkg", Module: "example.com/app"}}, IncludeDetails: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(erep.Sections) == 0 || len(erep.Symbols) == 0 {
		t.Fatalf("expected ELF sections and symbols, got secs=%d syms=%d", len(erep.Sections), len(erep.Symbols))
	}

	// Verify generic grouping & coroutine summary aggregation.
	syms := []Symbol{
		{Name: "main.Box[int].Run", Package: "main", Section: "__text", Category: CatText, Size: 200},
		{Name: "main.Box[string].Run", Package: "main", Section: "__text", Category: CatText, Size: 250},
		{Name: "main.Box[string].Run$sb$resume", Package: "main", Section: "__text", Category: CatText, Size: 100},
		{Name: "__llgo.coro.ensureFrame", Package: "__llgo", Section: "__text", Category: CatText, Size: 80},
		{Name: "rtti.type.main.Box", Package: "rtti-type", Section: "__const", Category: CatROData, Size: 128},
	}
	groups := GroupGenerics(syms)
	if len(groups) != 1 || groups[0].Base != "main.Box[...].Run" || groups[0].Count != 2 || groups[0].TotalSize != 550 {
		t.Fatalf("unexpected generic groups: %+v", groups)
	}
	coro := SummarizeCoro(syms)
	if coro.SplitFuncCount != 1 || coro.SingleBodyBytes != 100 || coro.HelperBytes != 80 || coro.Functions[0].BaseBytes != 250 {
		t.Fatalf("unexpected coro summary: %+v", coro)
	}
	smeta := SummarizeMetadata(&Report{Symbols: syms})
	if smeta.RTTITypeBytes != 128 || smeta.RTTISymbolBytes != 128 {
		t.Fatalf("unexpected metadata summary: %+v", smeta)
	}
}

func TestRTTIPerPackageAttribution(t *testing.T) {
	pkgs := []Package{
		{Path: "example.com/app", Module: "example.com/mod"},
		{Path: "main", Module: "example.com/mod"},
	}
	res := NewSymbolResolver(pkgs)
	cases := []struct {
		sym      string
		wantPkg  string
		wantMod  string
		wantKind string
	}{
		{"rtti.type.example.com/app.Box", "example.com/app", "example.com/mod", "rtti-type"},
		{"rtti.type.*example.com/app.Box", "example.com/app", "example.com/mod", "rtti-type"},
		{"rtti.thunk.(*example.com/app.Box).Get", "example.com/app", "example.com/mod", "rtti-helper"},
		{"rtti.promoted.example.com/app.Wrap.Catch", "example.com/app", "example.com/mod", "rtti-helper"},
		{"rtti.eq.main.Pair", "main", "example.com/mod", "rtti-helper"},
		{"itab.*example.com/app.Box,io.Reader", "example.com/app", "example.com/mod", "itab"},
		{"rtti.gcdata.0102", "(rtti)", "(rtti)", "rtti-gc"},
		{"rtti.llgo.noscan.16", "(rtti)", "(rtti)", "rtti-gc"},
		{"rtti.type.int", "(rtti)", "(rtti)", "rtti-type"},
	}
	acc := newSymAccumulator(newNameResolver(LevelPackage, pkgs))
	for _, tc := range cases {
		if got := res.ResolvePackage(tc.sym); got != tc.wantPkg {
			t.Errorf("ResolvePackage(%q) = %q, want %q", tc.sym, got, tc.wantPkg)
		}
		if got := res.ResolveModule(tc.sym); got != tc.wantMod {
			t.Errorf("ResolveModule(%q) = %q, want %q", tc.sym, got, tc.wantMod)
		}
		if kind, ok := MetadataKind(tc.sym); !ok || kind != tc.wantKind {
			t.Errorf("MetadataKind(%q) = (%q, %v), want (%q, true)", tc.sym, kind, ok, tc.wantKind)
		}
		acc.add(tc.sym, "__const", CatROData, 64)
	}
	syms := acc.sorted()
	if len(syms) != len(cases) {
		t.Fatalf("accumulated %d symbols, want %d", len(syms), len(cases))
	}
	meta := SummarizeMetadata(&Report{Symbols: syms})
	if meta.RTTISymbolBytes != uint64(len(cases)*64) || meta.RTTIItabBytes != 64 || meta.RTTIGCBytes != 128 {
		t.Fatalf("unexpected RTTI metadata totals: %+v", meta)
	}
}
