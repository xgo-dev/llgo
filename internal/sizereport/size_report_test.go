// Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
// Licensed under the Apache License, Version 2.0.

package sizereport

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const sampleReadelf = `Sections [
  Section {
    Index: 0
    Name: __text (5F)
    Segment: __TEXT (5F)
    Address: 0x1000
    Size: 0x20
  }
  Section {
    Index: 1
    Name: __data
    Segment: __DATA
    Address: 0x2000
    Size: 0x10
  }
  Section {
    Index: 2
    Name: __common
    Segment: __DATA
    Address: 0x3000
    Size: 0x8
  }
]
Symbols [
  Symbol {
    Name: _main.main
    Section: __text (0x1)
    Value: 0x1000
  }
  Symbol {
    Name: _runtime.init
    Section: __text (0x1)
    Value: 0x1010
  }
  Symbol {
    Name: _main.dataVar
    Section: __data (0x2)
    Value: 0x2000
  }
  Symbol {
    Name: _runtime.dataVar
    Section: __data (0x2)
    Value: 0x2008
  }
  Symbol {
    Name: _runtime.bssVar
    Section: __common (0x3)
    Value: 0x3000
  }
]
`

func TestValidateLevelAndFormat(t *testing.T) {
	for input, want := range map[string]string{
		"":         LevelModule,
		"module":   LevelModule,
		" MODULE ": LevelModule,
		"package":  LevelPackage,
		"Package":  LevelPackage,
		"full":     LevelFull,
		" FULL ":   LevelFull,
	} {
		got, err := ValidateLevel(input)
		if err != nil || got != want {
			t.Fatalf("ValidateLevel(%q) = %q, %v; want %q, nil", input, got, err, want)
		}
	}
	if _, err := ValidateLevel("invalid"); err == nil {
		t.Fatal("ValidateLevel accepted invalid level")
	}

	for input, want := range map[string]string{
		"":       FormatText,
		"text":   FormatText,
		" TEXT ": FormatText,
		"json":   FormatJSON,
		" JSON ": FormatJSON,
	} {
		got, err := ValidateFormat(input)
		if err != nil || got != want {
			t.Fatalf("ValidateFormat(%q) = %q, %v; want %q, nil", input, got, err, want)
		}
	}
	if _, err := ValidateFormat("yaml"); err == nil {
		t.Fatal("ValidateFormat accepted unknown format")
	}
	if err := Format(&bytes.Buffer{}, nil, FormatOptions{Format: FormatText}); err == nil {
		t.Fatal("Format accepted nil report")
	}
}

func TestAnalyzeAndFormatAPI(t *testing.T) {
	dir := t.TempDir()
	elfPath := filepath.Join(dir, "app.elf")
	if err := os.WriteFile(elfPath, elfSizeFixture(t, true), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Analyze(elfPath, Options{Level: "bogus"}); err == nil {
		t.Fatal("Analyze accepted invalid level")
	}
	pkgs := []Package{
		{Path: "pkg", Module: "example.com/app"},
		{Path: "next", Module: "example.com/dep"},
	}
	for _, tc := range []struct {
		level  string
		expect string
	}{
		{LevelFull, "pkg.(*T).Method"},
		{LevelPackage, "pkg"},
		{LevelModule, "example.com/app"},
	} {
		t.Run(tc.level, func(t *testing.T) {
			rep, err := Analyze(elfPath, Options{
				Level:     tc.level,
				Packages:  pkgs,
				Artifacts: []Artifact{{Path: elfPath, Format: "elf", Role: "deployment", Size: 123}},
				Warnings:  []string{"sample diagnostic"},
			})
			if err != nil {
				t.Fatal(err)
			}
			if rep.Level != tc.level || rep.Format != "elf" {
				t.Fatalf("unexpected report metadata: level=%q format=%q", rep.Level, rep.Format)
			}
			if mod := rep.Modules[tc.expect]; mod == nil || mod.Code != 12 {
				t.Fatalf("level %q missing owner %q: %+v", tc.level, tc.expect, rep.Modules)
			}
			var txt bytes.Buffer
			if err := Format(&txt, rep, FormatOptions{Format: FormatText}); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(txt.String(), tc.expect) || !strings.Contains(txt.String(), "sample diagnostic") {
				t.Fatalf("text output missing expected entries:\n%s", txt.String())
			}
			var js bytes.Buffer
			if err := Format(&js, rep, FormatOptions{Format: FormatJSON}); err != nil {
				t.Fatal(err)
			}
			var decoded struct {
				Version   int        `json:"version"`
				Format    string     `json:"format"`
				Level     string     `json:"level"`
				FileSize  uint64     `json:"file_size"`
				Artifacts []Artifact `json:"artifacts"`
				Warnings  []string   `json:"warnings"`
				Total     struct {
					Code  uint64 `json:"code"`
					Flash uint64 `json:"flash"`
					RAM   uint64 `json:"ram"`
				} `json:"total"`
			}
			if err := json.Unmarshal(js.Bytes(), &decoded); err != nil {
				t.Fatalf("invalid JSON: %v\n%s", err, js.String())
			}
			if decoded.Version != 1 || decoded.Format != "elf" || decoded.Level != tc.level ||
				decoded.Total.Code != 32 || decoded.Total.Flash != 48 || decoded.Total.RAM != 24 ||
				len(decoded.Artifacts) != 1 || len(decoded.Warnings) != 1 {
				t.Fatalf("unexpected JSON payload: %+v", decoded)
			}
		})
	}
}

func TestParseReadelfOutput(t *testing.T) {
	parsed, err := parseReadelfOutput(strings.NewReader(sampleReadelf))
	if err != nil {
		t.Fatalf("parseReadelfOutput: %v", err)
	}
	report := buildSizeReport("fake.bin", parsed, nil, "")
	if report == nil {
		t.Fatal("expected report")
	}
	modules := report.Modules
	if len(modules) == 0 {
		t.Fatal("expected modules in report")
	}
	mainMod, ok := modules["main"]
	if !ok {
		t.Fatalf("expected main module, got %v", modules)
	}
	if mainMod.Code != 0x10 {
		t.Fatalf("unexpected main code size: %d", mainMod.Code)
	}
	if mainMod.Data != 0x8 {
		t.Fatalf("unexpected main data size: %d", mainMod.Data)
	}
	runtimeMod := modules["runtime"]
	if runtimeMod.Code != 0x10 {
		t.Fatalf("unexpected runtime code size: %d", runtimeMod.Code)
	}
	if runtimeMod.Data != 0x8 {
		t.Fatalf("unexpected runtime data size: %d", runtimeMod.Data)
	}
	if runtimeMod.BSS != 0x8 {
		t.Fatalf("unexpected runtime bss size: %d", runtimeMod.BSS)
	}
	if report.Total.Flash() != 0x10+0x10+0x8+0x8 {
		t.Fatalf("unexpected flash total: %d", report.Total.Flash())
	}
	if report.Total.RAM() != 0x8+0x8+0x8 {
		t.Fatalf("unexpected ram total: %d", report.Total.RAM())
	}
}

func TestBuildSizeReportSkipsSameAddressDuplicates(t *testing.T) {
	data := &readelfData{
		sections: map[int]*sectionInfo{
			1: {
				Index:   1,
				Name:    "__text",
				Address: 0x1000,
				Size:    0x20,
				Kind:    sectionText,
			},
		},
		symbols: map[int][]symbolInfo{
			1: {
				{Name: "_module.first", SectionIndex: 1, Address: 0x1000},
				{Name: "_module.alias", SectionIndex: 1, Address: 0x1000},
				{Name: "_module.second", SectionIndex: 1, Address: 0x1010},
			},
		},
	}
	report := buildSizeReport("fake.bin", data, nil, "")
	if report == nil {
		t.Fatal("expected report")
	}
	mod := report.Modules["module"]
	if mod == nil {
		t.Fatalf("module bucket missing: %v", report.Modules)
	}
	if want := uint64(0x20); mod.Code != want {
		t.Fatalf("module code size = %d, want %d", mod.Code, want)
	}
	if want := uint64(0x20); report.Total.Code != want {
		t.Fatalf("total code size = %d, want %d", report.Total.Code, want)
	}
}

func TestParseReadelfRealBinary(t *testing.T) {
	path := os.Getenv("LLGO_SIZE_REPORT_BIN")
	if path == "" {
		return
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		t.Fatalf("abs path: %v", err)
	}
	cmd := exec.Command("llvm-readelf", "--all", absPath)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("llvm-readelf failed: %v", err)
	}
	parsed, err := parseReadelfOutput(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("parseReadelfOutput(real): %v", err)
	}
	if len(parsed.sections) == 0 {
		t.Fatal("expected sections in real binary")
	}
	report := buildSizeReport(absPath, parsed, nil, "")
	if len(report.Modules) == 0 {
		t.Fatalf("expected modules for %s", path)
	}
}

func TestNameResolver(t *testing.T) {
	pkgs := []Package{
		{Path: "github.com/foo/bar", Module: "github.com/foo"},
		{Path: "github.com/foo/bar.v2", Module: "github.com/foo/v2"},
	}
	symbol := "_github.com/foo/bar.Type.method"
	if got := newNameResolver(LevelPackage, pkgs).resolve(symbol); got != "github.com/foo/bar" {
		t.Fatalf("package level want github.com/foo/bar, got %q", got)
	}
	if got := newNameResolver(LevelModule, pkgs).resolve(symbol); got != "github.com/foo" {
		t.Fatalf("module level want github.com/foo, got %q", got)
	}
	v2Sym := "_github.com/foo/bar.v2.Run"
	if got := newNameResolver(LevelPackage, pkgs).resolve(v2Sym); got != "github.com/foo/bar.v2" {
		t.Fatalf("longest package prefix want github.com/foo/bar.v2, got %q", got)
	}
	if got := newNameResolver(LevelModule, pkgs).resolve(v2Sym); got != "github.com/foo/v2" {
		t.Fatalf("longest module prefix want github.com/foo/v2, got %q", got)
	}
	full := newNameResolver(LevelFull, pkgs).resolve(symbol)
	if full != symbol {
		t.Fatalf("full level unexpected: %q", full)
	}
	if got := newNameResolver(LevelPackage, nil).resolve("_llgo_helper.foo"); got != "llgo_helper" {
		t.Fatalf("unmatched symbol grouping failed: %q", got)
	}
	generic := "_slices.SortFunc[[]io/fs.DirEntry,io/fs.DirEntry]"
	if got := newNameResolver(LevelModule, nil).resolve(generic); got != "slices" {
		t.Fatalf("module level generic want slices, got %q", got)
	}
}

func TestModuleNameFromSymbolSpecialBrackets(t *testing.T) {
	cases := []struct {
		sym  string
		want string
	}{
		{"_slices.SortFunc[[]io/fs.DirEntry,io/fs.DirEntry]", "slices"},
		{"_slices.pdqsortCmpFunc[io/fs.DirEntry]", "slices"},
		{"_slices.choosePivotCmpFunc[io/fs.DirEntry]", "slices"},
		{"[]_llgo_float64", "llgo_float64"},
		{"[200]_llgo_int8", "llgo_int8"},
		{"*[]_llgo_Pointer", "llgo_Pointer"},
		{"", "(anonymous)"}, {"_", "_"}, {". ", "."},
		{"main.main@VERSION", "main"}, {"plain", "plain"},
	}
	for _, tc := range cases {
		if got := moduleNameFromSymbol(tc.sym); got != tc.want {
			t.Fatalf("%q => %q, want %q", tc.sym, got, tc.want)
		}
	}
}

func TestNameResolverNormalizationAndCache(t *testing.T) {
	pkgs := []Package{{}, {Path: "main"}}
	for _, level := range []string{" PACKAGE ", " MODULE ", ""} {
		r := newNameResolver(level, pkgs)
		for i := 0; i < 2; i++ {
			for symbol, want := range map[string]string{
				"_main.main@VERSION": "main", "_foreign.call suffix": "foreign", "": "(anonymous)",
			} {
				if got := r.resolve(symbol); got != want {
					t.Fatalf("level %q symbol %q = %q, want %q", level, symbol, got, want)
				}
			}
		}
	}
	if got := newNameResolver(LevelFull, nil).resolve(""); got != "(anonymous)" {
		t.Fatalf("unnamed full symbol = %q", got)
	}
}

func TestBuildSizeReportIgnoresDollarDedup(t *testing.T) {
	data := &readelfData{
		sections: map[int]*sectionInfo{
			1: {Index: 1, Name: "__text", Address: 0x1000, Size: 0x20, Kind: sectionText},
		},
		symbols: map[int][]symbolInfo{
			1: {
				{Name: "$x", Address: 0x1000},
				{Name: "runtime.main", Address: 0x1000},
				{Name: "$d", Address: 0x1010},
				{Name: "main.main", Address: 0x1010},
				{Name: "other.sym", Address: 0x1018},
			},
		},
	}
	report := buildSizeReport("bin", data, nil, LevelModule)
	if report == nil {
		t.Fatal("expected report")
	}
	if got := report.Modules["runtime"]; got == nil || got.Code != 0x10 {
		t.Fatalf("runtime should get 0x10 bytes, got %v", got)
	}
	if got := report.Modules["main"]; got == nil || got.Code != 0x8 {
		t.Fatalf("main should get 0x8 bytes, got %v", got)
	}
	if _, ok := report.Modules["$x"]; ok {
		t.Fatalf("$x should be ignored when other aliases exist")
	}
}
