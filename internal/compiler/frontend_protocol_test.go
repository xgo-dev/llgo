package compiler

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/target"
)

func TestServeCompileABIAndDiagnostics(t *testing.T) {
	serve := func(req *CompileRequest) frontendReply {
		t.Helper()
		var in, out bytes.Buffer
		if err := send(gob.NewEncoder(&in), "compile", req); err != nil {
			t.Fatal(err)
		}
		if err := Serve(t.Context(), &in, &out, nil); err != nil {
			t.Fatal(err)
		}
		reply, err := receive(gob.NewDecoder(&out))
		if err != nil {
			t.Fatal(err)
		}
		if reply.Ref.Kind != "compile.result" {
			t.Fatalf("unexpected response %q", reply.Ref.Kind)
		}
		var res frontendReply
		if err := reply.decode(&res); err != nil {
			t.Fatal(err)
		}
		return res
	}
	// The derived target info isn't serialized. This ABI distinguishes the
	// physical pointer width from both the Go word width and host pointer size.
	spec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	req := &CompileRequest{PkgPath: "p", Target: spec, Files: []SourceFile{
		{Name: "p.go", Data: []byte("package p\nfunc Deref(p *int) int { return *p }")},
	}}
	full := serve(req)
	if full.Failure != "" || len(full.Output.ExportData) == 0 {
		t.Fatalf("compile did not return exports: %s", full.Failure)
	}
	pkg, err := goir.DecodePackage(full.Package)
	if err != nil {
		t.Fatal(err)
	}
	if pkg.AddrSize() != 4 || pkg.WordSize() != 8 {
		t.Fatalf("wasm pointer/word size = %d/%d, want 4/8", pkg.AddrSize(), pkg.WordSize())
	}

	// A parse failure in a later file must not discard earlier directives.
	req.Files = []SourceFile{
		{Name: "first.go", Data: []byte("package p\n//llgointernal:tls\nvar secret int\n")},
		{Name: "second.go", Data: []byte("package p\nfunc (\n")},
	}
	bad := serve(req)
	ds := bad.Output.Diagnostics
	if bad.Failure == "" || len(bad.Package) != 0 || len(bad.Output.ExportData) != 0 ||
		len(ds) < 2 || ds[0].Span.File != "first.go" || ds[0].Span.Line != 2 || ds[1].Span.File != "second.go" {
		t.Fatalf("failed compile returned partial output or lost diagnostics: %+v", bad)
	}
}

func TestCompilePackagePreflight(t *testing.T) {
	child := &Exec{Path: filepath.Join(t.TempDir(), "missing-compiler")}
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	req := &CompileRequest{PkgPath: "p", Target: spec}
	_, localErr := new(Local).CompilePackage(t.Context(), req)
	_, childErr := child.CompilePackage(t.Context(), req)
	if localErr == nil || childErr == nil || childErr.Error() != localErr.Error() {
		t.Fatalf("missing source validation: local=%v exec=%v", localErr, childErr)
	}
	req.Files = []SourceFile{{Name: "p.go", Data: []byte("package p\n")}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if out, err := child.CompilePackage(ctx, req); !errors.Is(err, context.Canceled) || out != nil {
		t.Fatalf("canceled compile: got %+v, %v", out, err)
	}
	if out, err := child.CompilePackage(t.Context(), req); (!errors.Is(err, os.ErrNotExist) && !errors.Is(err, exec.ErrNotFound)) || out != nil {
		t.Fatalf("missing executable: got %+v, %v", out, err)
	}
}
