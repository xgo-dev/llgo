package compiler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestCompilePackageEffectiveInputs(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	c := &Local{}
	dep := &CompileRequest{
		PkgPath: "example.com/dep", Target: spec, GoVersion: "1.24",
		Files:      []SourceFile{{Name: "dep.go", Data: []byte("package dep\nconst Value = 41\n")}},
		ExportOnly: true,
	}
	exp, err := c.CompilePackage(t.Context(), dep)
	if err != nil {
		t.Fatal(err)
	}
	if len(exp.ExportData) == 0 || exp.Package != nil {
		t.Fatal("export-only compile should emit L1 data and stop before GoIR")
	}
	dep.ExportOnly = false
	full, err := c.CompilePackage(t.Context(), dep)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(full.ExportData, exp.ExportData) || full.ExportHash != exp.ExportHash {
		t.Fatal("export-only compile and full compile produced different L1 data")
	}
	req := &CompileRequest{
		PkgPath: "example.com/use", Target: spec, HasAsm: true,
		DepExports: map[string][]byte{dep.PkgPath: exp.ExportData},
		Files: []SourceFile{
			{Name: "use.go", Data: []byte("package use\nfunc Value() int { return add(base, 1) }\n")},
			{Name: "gen.go", Data: []byte("package use\nimport \"example.com/dep\"\nconst base = dep.Value\nfunc add(a, b int) int\n")},
		},
	}
	out, err := c.CompilePackage(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Package.Func("example.com/use.Value").IsDefined() || out.Package.Summary() == nil {
		t.Fatal("missing function or package summary")
	}
	if sig := out.AsmSigs["example.com/use.add"]; len(sig.Params) != 2 || len(sig.Results) != 1 {
		t.Fatalf("assembly signature = %+v", sig)
	}
}

func TestCompilePackageEmbeddedData(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	c := &Local{}
	exp, err := c.CompilePackage(t.Context(), &CompileRequest{
		PkgPath: "embed", Target: spec, ExportOnly: true,
		Files: []SourceFile{{Name: "embed.go", Data: []byte("package embed\n")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	data := []byte{0, 0xff, 1}
	req := &CompileRequest{
		PkgPath: "p", Target: spec,
		DepExports: map[string][]byte{"embed": exp.ExportData},
		Embeds:     map[string][]byte{"asset.bin": data},
		Files:      []SourceFile{{Name: "p.go", Data: []byte("package p\nimport _ \"embed\"\n//go:embed asset.bin\nvar Data []byte\n")}},
	}
	out, err := c.CompilePackage(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if out.Package.NumEmbeds() != 1 || out.Package.Embed(0).SHA256() != sha256.Sum256(data) {
		t.Fatal("GoIR did not retain the supplied embed input")
	}
}

func TestCompilePackageDiagnostics(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	// A zero-length overlay may arrive as nil in a subprocess. Never reopen
	// a file to obtain source that was absent from the request.
	name := filepath.Join(t.TempDir(), "orig.go")
	if err := os.WriteFile(name, []byte("package p\n"), 0600); err != nil {
		t.Fatal(err)
	}
	c := &Local{}
	req := &CompileRequest{PkgPath: "p", Target: spec, Files: []SourceFile{{Name: name}}}
	for _, tc := range []struct {
		src  string
		line int
	}{
		{"", 1},
		{"package p\nfunc (\n", 2},
		{"package p\nvar _ int = true\n", 2},
	} {
		req.Files[0].Data = nil
		if tc.src != "" {
			req.Files[0].Data = []byte(tc.src)
		}
		out, err := c.CompilePackage(t.Context(), req)
		if err == nil || out == nil || len(out.Diagnostics) == 0 || out.Package != nil || len(out.ExportData) != 0 {
			t.Fatalf("source %q, got %+v, %v", tc.src, out, err)
		}
		if d := out.Diagnostics[0]; !d.IsError() || d.Span.File != name || d.Span.Line != tc.line || d.Span.Col == 0 {
			t.Fatalf("source %q, diagnostic = %v", tc.src, d)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.CompilePackage(ctx, req); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled compile returned %v", err)
	}
}
