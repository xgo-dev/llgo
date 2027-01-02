package compiler

import (
	"bytes"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/target"
)

func TestCompilePackageParity(t *testing.T) {
	spec, err := target.Resolve("linux", "386", "")
	if err != nil {
		t.Fatal(err)
	}
	child := subprocess(t)
	local := new(Local)
	req := &CompileRequest{PkgPath: "dep", Target: spec, ExportOnly: true, Files: []SourceFile{{Name: "virtual.go", Data: []byte("package dep\nconst X = 41\n")}}}
	a, err := local.CompilePackage(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	b, err := child.CompilePackage(t.Context(), req)
	if err != nil || b.Package != nil || !bytes.Equal(a.ExportData, b.ExportData) {
		t.Fatalf("export-only mismatch: %v", err)
	}
	req = &CompileRequest{PkgPath: "p", Target: spec, HasAsm: true, DepExports: map[string][]byte{"dep": b.ExportData}, Files: []SourceFile{{Name: "p.go"}}}
	for _, src := range []string{"package p\nimport \"dep\"\nfunc Value() int { return add(dep.X,1) }\nfunc add(a,b int) int\n", "package p\nvar _ int = true\n", "package p\nfunc (\n"} {
		req.Files[0].Data = []byte(src)
		a, ea := local.CompilePackage(t.Context(), req)
		b, eb := child.CompilePackage(t.Context(), req)
		if a == nil || b == nil || fmt.Sprint(ea) != fmt.Sprint(eb) {
			t.Fatalf("local %v / child %v", ea, eb)
		}
		if a.Start.IsZero() || b.Start.IsZero() {
			t.Fatal("missing compiler start time")
		}
		a.Start, b.Start = time.Time{}, time.Time{}
		a.ParseTypeTime, b.ParseTypeTime = 0, 0
		a.GoIRTime, b.GoIRTime = 0, 0
		if !reflect.DeepEqual(a.CompileOutput, b.CompileOutput) {
			t.Fatalf("metadata mismatch: %+v / %+v", a.CompileOutput, b.CompileOutput)
		}
		if ea != nil {
			if len(a.Diagnostics) == 0 || b.Package != nil {
				t.Fatalf("missing diagnostics or partial IR: %v", eb)
			}
			continue
		}
		x, err := goir.EncodePackage(a.Package)
		if err != nil {
			t.Fatal(err)
		}
		y, err := goir.EncodePackage(b.Package)
		if err != nil || !bytes.Equal(x, y) || b.Package.WordSize() != 4 {
			t.Fatalf("GoIR or target mismatch: %v", err)
		}
	}
}

func TestCompilePackageGoIROptions(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	req := &CompileRequest{
		PkgPath: "p", Target: spec, TrimPath: "/checkout=>example.com/p",
		Files: []SourceFile{{Name: "/checkout/p.go", Data: []byte("package p\nfunc Value(a, b int) int { return a*b + a - b }\n")}},
	}
	for _, c := range []Compiler{new(Local), subprocess(t)} {
		for _, limit := range []int32{1, 80} {
			req.MaxInlineCost = limit
			out, err := c.CompilePackage(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			f := out.Package.Func("p.Value")
			if file, _, _ := f.ResolveLoc(f.Loc()); file != "example.com/p/p.go" {
				t.Fatalf("%T: untrimmed source path %q", c, file)
			}
			if sum, ok := out.Package.Summary().Func("p.Value"); !ok || sum.InlineCandidate != (limit == 80) {
				t.Fatalf("%T: summary for p.Value with cost limit %d: %+v", c, limit, sum)
			}
		}
	}
}

func TestCompilePackageMidway(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	simd, err := new(Local).CompilePackage(t.Context(), &CompileRequest{
		PkgPath: "simd", Target: spec, ExportOnly: true,
		Files: []SourceFile{{Name: "simd.go", Data: []byte("package simd\ntype Int32s struct{}\n")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := &CompileRequest{
		PkgPath: "p", Target: spec, DepExports: map[string][]byte{"simd": simd.ExportData},
		Files: []SourceFile{{Name: "p.go", Data: []byte("package p\nimport \"simd\"\n//go:linkname g other.g\nvar g simd.Int32s\n")}},
	}
	for _, c := range []Compiler{new(Local), subprocess(t)} {
		if _, err := c.CompilePackage(t.Context(), req); err == nil || !strings.Contains(err.Error(), "cannot specialize go:linkname binding for SIMD-dependent global g") {
			t.Fatalf("%T: expected midway validation, got %v", c, err)
		}
	}
}

func TestCompilePackageFinalizeTarget(t *testing.T) {
	// Finalization of wasm32 gives 64-bit Go words and 32-bit addresses.
	// Keep spare capacity to catch an append to the caller's backing array.
	tags := []string{"wasm", "untouched"}
	spec := &target.Spec{GOOS: "js", GOARCH: "wasm", GC: "bdwgc", BuildTags: tags[:1]}
	req := &CompileRequest{
		PkgPath: "p", Target: spec, Scope: directive.ScopeStdPatch,
		Files: []SourceFile{{Name: "p.go", Data: []byte("package p\n//go:cgo_ldflag\t\"-lm\"\nvar X int\n")}},
	}
	for _, c := range []Compiler{new(Local), subprocess(t)} {
		out, err := c.CompilePackage(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		if w, a := out.Package.WordSize(), out.Package.AddrSize(); w != 8 || a != 4 {
			t.Fatalf("%T: wasm widths = %d/%d, want 8/4", c, w, a)
		}
		if spec.WordSize() != 0 || tags[1] != "untouched" {
			t.Fatalf("%T: modified shared target", c)
		}
		if !out.HasCgoLDFlag {
			t.Fatalf("%T: lost linker flag directive", c)
		}
	}
}

// The driver supplies lazy graph exports and may add generated CGo imports.
// Both local and subprocess compiles should load ONLY direct and transitively
// type-referenced dependencies, never unrelated packages in the module graph.
func TestCompilePackageLazyExports(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	local := new(Local)
	exportSrc := func(path, src string, deps map[string][]byte) []byte {
		t.Helper()
		out, err := local.CompilePackage(t.Context(), &CompileRequest{
			PkgPath: path, Target: spec, ExportOnly: true, DepExports: deps,
			Files: []SourceFile{{Name: path + ".go", Data: []byte(src)}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return out.ExportData
	}
	subExp := exportSrc("sub", "package sub\ntype T int\n", nil)
	depExp := exportSrc("dep", "package dep\nimport \"sub\"\nconst X = 1\nfunc Make() sub.T { return 1 }\n", map[string][]byte{"sub": subExp})
	genExp := exportSrc("generated", "package generated\nconst X = 1\n", nil)
	unusedExp := exportSrc("unused", "package unused\nconst X = 1\n", nil)

	req := &CompileRequest{
		PkgPath: "p", Target: spec,
		DepExports: map[string][]byte{"generated": genExp},
		Files:      []SourceFile{{Name: "p.go", Data: []byte("package p\nimport (\"dep\"; \"generated\")\n//go:norace\nfunc X() int { return dep.X+generated.X+int(dep.Make()) }\n")}},
	}
	all := map[string][]byte{"dep": depExp, "sub": subExp, "unused": unusedExp}
	var reads []string
	req.SetDepExportLookup([]string{"dep", "sub", "unused"}, func(path string) ([]byte, bool) {
		reads = append(reads, path)
		data, ok := all[path]
		return data, ok
	})
	a, err := local.CompilePackage(t.Context(), req)
	if err != nil || !reflect.DeepEqual(reads, []string{"dep", "sub"}) {
		t.Fatalf("local lookup %v: %v", reads, err)
	}
	reads = nil
	child := subprocess(t)
	b, err := child.CompilePackage(t.Context(), req)
	if err != nil || !reflect.DeepEqual(reads, []string{"dep", "sub"}) {
		t.Fatalf("subprocess lookup %v: %v", reads, err)
	}
	if len(req.DepExports) != 1 || a.ExportHash != b.ExportHash || !a.Package.Func("p.X").IsNoRace() || !b.Package.Func("p.X").IsNoRace() {
		t.Fatal("frontend modified its inputs, changed exports, or dropped //go:norace")
	}

	// Explicit packagefile lists can contain the entire build graph. Growing
	// an unused export should cost only the control frames for lazy reads.
	explicit := &CompileRequest{
		PkgPath: req.PkgPath, Target: spec, Files: req.Files,
		DepExports: map[string][]byte{"dep": depExp, "sub": subExp, "generated": genExp, "unused": unusedExp},
	}
	sent := func() int64 {
		t.Helper()
		var stats ExecStats
		out, err := child.CompilePackage(WithExecStats(t.Context(), &stats), explicit)
		if err != nil || out.ExportHash != a.ExportHash || len(explicit.DepExports) != 4 {
			t.Fatalf("explicit dependency mismatch: %v", err)
		}
		return stats.BytesSent.Load()
	}
	small := sent()
	explicit.DepExports["unused"] = exportSrc("unused", "package unused\nconst X = \""+strings.Repeat("x", 256<<10)+"\"\n", nil)
	// Allow one small request/response frame per actual dependency.
	if large := sent(); large > small+1024 {
		t.Fatalf("unused export increased IPC from %d to %d bytes", small, large)
	}

	// Explicit exports take priority over both lookup and direct file access.
	// Combining the lists must not mutate the caller's sorted slice.
	paths := []string{"dep", "unused", "spare"}
	explicit.SetDepExportLookup(paths[:2], func(path string) ([]byte, bool) {
		t.Fatalf("lookup for shadowed or unused export %q", path)
		return nil, false
	})
	explicit.SetDepExportFileLookup(func(path string) (ExportFileRef, bool) {
		t.Fatalf("file lookup for shadowed export %q", path)
		return ExportFileRef{}, false
	})
	sent()
	if !reflect.DeepEqual(paths, []string{"dep", "unused", "spare"}) {
		t.Fatalf("mutated dependency paths: %v", paths)
	}

	// Empty packagefiles are present but malformed, not missing.
	explicit.DepExports["generated"] = nil
	_, want := local.CompilePackage(t.Context(), explicit)
	_, got := child.CompilePackage(t.Context(), explicit)
	if want == nil || got == nil || want.Error() != got.Error() {
		t.Fatalf("empty explicit export: local %v, exec %v", want, got)
	}
}
