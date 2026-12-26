package compiler

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

func codegenFixture(t *testing.T) (*CodegenRequest, *goir.Package) {
	t.Helper()
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	c := new(Local)
	build := func(path, src string, deps map[string][]byte) *CompileResult {
		t.Helper()
		res, err := c.CompilePackage(t.Context(), &CompileRequest{PkgPath: path, Target: spec, GoVersion: "go1.24", Files: []SourceFile{{Name: path + ".go", Data: []byte(src)}}, DepExports: deps})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	lib := build("dep", "package dep\nfunc Double(x int)int{return x+x}\n//go:noinline\nfunc Slow(x int) int { return 7*x }\n", nil)
	main := build("main", "package main\nimport \"dep\"\nfunc main(){println(dep.Double(21))}\n", map[string][]byte{"dep": lib.ExportData})
	plan, err := c.AnalyzeProgram(t.Context(), &AnalyzeRequest{Options: ipa.PlanOptions{EntryID: "main"}, Summaries: []*goir.RawSummary{lib.Package.Summary(), main.Package.Summary()}})
	if err != nil {
		t.Fatal(err)
	}
	return &CodegenRequest{Package: main.Package, Facts: plan.Facts, Options: LowerOptions{Target: spec, GoVersion: "go1.24", DebugInfo: true}, Bodies: &BodySource{Paths: []string{"dep"}, Load: func(path string) (*goir.Package, error) { return lib.Package, nil }}}, lib.Package
}

func TestGenerateCodeParity(t *testing.T) {
	ctx := t.Context()
	child := subprocess(t)
	req, lib := codegenFixture(t)
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()
	local := &Local{Backend: be}
	cold, err := local.GenerateCode(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	want, err := lir.EncodeCGU(cold.CGU)
	if err != nil {
		t.Fatal(err)
	}
	partial, err := goir.EncodeExportedBodies(lib, map[string]bool{"dep.Double": true})
	if err != nil {
		t.Fatal(err)
	}
	warm, err := goir.DecodeExportedBodies(partial)
	if err != nil {
		t.Fatal(err)
	}
	for _, pkg := range []*goir.Package{lib, warm} {
		loads := 0
		req.Bodies.Load = func(path string) (*goir.Package, error) {
			loads++
			if path != "dep" {
				t.Fatalf("unexpected lookup %q", path)
			}
			return pkg, nil
		}
		got, err := child.GenerateCode(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		data, err := lir.EncodeCGU(got.CGU)
		if err != nil || !bytes.Equal(want, data) || loads != 1 {
			t.Fatalf("different LIR after %d lookups: %v", loads, err)
		}
	}
	emit := &CodegenRequest{Emit: &EmitRequest{CGU: cold.CGU, BackendID: be.ID(), Fingerprint: be.Fingerprint(), Options: backend.Options{Target: req.Options.Target, EmitIR: true}}}
	localIR, err := local.GenerateCode(ctx, emit)
	if err != nil {
		t.Fatal(err)
	}
	childIR, err := child.GenerateCode(ctx, emit)
	if err != nil || childIR.Output.IR == "" || childIR.Output.IR != localIR.Output.IR {
		t.Fatalf("LLVM IR mismatch: %v", err)
	}
	emit.Emit.Fingerprint[0] ^= 1
	req.Bodies.Load = func(string) (*goir.Package, error) { return nil, errors.New("missing test body") }
	for _, client := range []Compiler{local, child} {
		if _, err := client.GenerateCode(ctx, emit); err == nil || !strings.Contains(err.Error(), "backend mismatch") {
			t.Fatalf("backend error: %v", err)
		}
		if _, err := client.GenerateCode(ctx, req); err == nil || !strings.Contains(err.Error(), "missing test body") {
			t.Fatalf("lookup error: %v", err)
		}
	}

	// A failed exchange must not poison a retry. Account for the new
	// process and both directions, including the imported body response.
	req.Bodies.Load = func(string) (*goir.Package, error) { return warm, nil }
	var stats ExecStats
	retry, err := child.GenerateCode(WithExecStats(ctx, &stats), req)
	if err != nil {
		t.Fatalf("retry after failed body lookup: %v", err)
	}
	raw, err := lir.EncodeCGU(retry.CGU)
	if err != nil || !bytes.Equal(raw, want) {
		t.Fatalf("retry changed LIR: %v", err)
	}
	if stats.Processes.Load() != 1 || stats.BytesSent.Load() < int64(len(partial)) || stats.BytesReceived.Load() < int64(len(want)) {
		t.Fatalf("unexpected retry statistics: %d processes, %d sent, %d received", stats.Processes.Load(), stats.BytesSent.Load(), stats.BytesReceived.Load())
	}
}
