package compiler

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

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
	cacheDir := t.TempDir()
	be, err := llvm.New(llvm.Config{ExtraArgs: []string{"-fno-ident"}, TempDir: t.TempDir(), CacheDir: cacheDir})
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()
	if got := be.ActionConfig().CacheDir; got != cacheDir {
		t.Fatalf("compiler cache directory = %q, want %q", got, cacheDir)
	}
	if be.ClangPath() != "" {
		// The child's ambient toolchain must not override the driver.
		t.Setenv("LLGO_CLANG", filepath.Join(t.TempDir(), "missing-clang"))
	}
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
	// A successful lookup can legitimately have no available body.
	req.Bodies.Load = func(string) (*goir.Package, error) { return nil, nil }
	var noBody []byte
	for _, client := range []Compiler{local, child} {
		result, err := client.GenerateCode(ctx, req)
		if err != nil {
			t.Fatalf("%T: absent body: %v", client, err)
		}
		data, err := lir.EncodeCGU(result.CGU)
		if err != nil || len(data) == 0 || (noBody != nil && !bytes.Equal(noBody, data)) || result.MidStart.IsZero() {
			t.Fatalf("%T: inconsistent lowering without body: %v", client, err)
		}
		noBody = data
	}
	emit := &CodegenRequest{Emit: &EmitRequest{
		Config: be.ActionConfig(), CGU: cold.CGU,
		BackendID: be.ID(), Fingerprint: be.Fingerprint(),
		Options: backend.Options{Target: req.Options.Target, EmitIR: true},
	}}
	localIR, err := local.GenerateCode(ctx, emit)
	if err != nil {
		t.Fatal(err)
	}
	childIR, err := child.GenerateCode(ctx, emit)
	if err != nil || childIR.Output.IR == "" || childIR.Output.IR != localIR.Output.IR {
		t.Fatalf("LLVM IR mismatch: %v", err)
	}
	if _, err := new(Local).GenerateCode(ctx, emit); err == nil || !strings.Contains(err.Error(), "missing backend") {
		t.Fatalf("unconfigured backend: %v", err)
	}
	emit.Emit.Fingerprint[0] ^= 1
	req.Bodies.Load = func(string) (*goir.Package, error) { return nil, errors.New("missing test body") }
	for _, client := range []Compiler{local, child} {
		if _, err := client.GenerateCode(ctx, emit); err == nil || !strings.Contains(err.Error(), "backend mismatch") ||
			!strings.Contains(err.Error(), fmt.Sprintf("%x", be.Fingerprint())) ||
			!strings.Contains(err.Error(), fmt.Sprintf("%x", emit.Emit.Fingerprint)) {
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
	start := time.Now()
	retry, err := child.GenerateCode(WithExecStats(ctx, &stats), req)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("retry after failed body lookup: %v", err)
	}
	raw, err := lir.EncodeCGU(retry.CGU)
	if err != nil || !bytes.Equal(raw, want) {
		t.Fatalf("retry changed LIR: %v", err)
	}
	// A fast Start can finish within one clock tick. Its measured time
	// must fit within the retry, even when both readings are identical.
	spawn := time.Duration(stats.SpawnNanos.Load())
	if calls := stats.Processes.Load(); calls != 1 || spawn < 0 || spawn > elapsed {
		t.Fatalf("retry started %d processes in %v, want one within %v", calls, spawn, elapsed)
	}
	sent, received := stats.BytesSent.Load(), stats.BytesReceived.Load()
	if sent < int64(len(partial)) || received < int64(len(want)) {
		t.Fatalf("retry sent %d bytes and received %d, want at least %d and %d", sent, received, len(partial), len(want))
	}
}

func TestCodegenSharedEncodings(t *testing.T) {
	req, lib := codegenFixture(t)
	req.FactsEncoding = NewFactsEncoding(req.Facts)
	// Concurrent lowerings and the recorder must all use the same bytes.
	var wg sync.WaitGroup
	var facts, imports [8][]byte
	for i := range facts {
		wg.Go(func() {
			data, err := req.EncodedFacts()
			if err != nil {
				t.Error(err)
				return
			}
			facts[i] = data
			imports[i], err = lib.EncodedImport()
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for i := range facts {
		if len(facts[i]) == 0 || len(imports[i]) == 0 || &facts[i][0] != &facts[0][0] || &imports[i][0] != &imports[0][0] {
			t.Fatalf("request %d repeated the encoding", i)
		}
	}
	// A compact snapshot and a complete package can have the same path.
	raw, err := goir.EncodeExportedBodies(lib, map[string]bool{"dep.Double": true})
	if err != nil {
		t.Fatal(err)
	}
	warm, err := goir.DecodeExportedBodies(raw)
	if err != nil {
		t.Fatal(err)
	}
	compact, err := warm.EncodedImport()
	if err != nil || bytes.Equal(compact, imports[0]) {
		t.Fatalf("wrong view: %v", err)
	}
	// Reusing a request struct for a different entry must not reuse its plan.
	req.Facts = &ipa.ProgramFacts{}
	changed, err := req.EncodedFacts()
	if err != nil || bytes.Equal(changed, facts[0]) {
		t.Fatalf("stale plan: %v", err)
	}
}
