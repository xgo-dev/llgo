package toolcompile

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/compiler"
)

type cancelAfterCompile struct {
	compiler.Local
	cancel context.CancelFunc
}

func (c *cancelAfterCompile) CompilePackage(ctx context.Context, req *compiler.CompileRequest) (*compiler.CompileResult, error) {
	out, err := c.Local.CompilePackage(ctx, req)
	c.cancel()
	return out, err
}

func TestToolPackageExplicitInputsAndCancellation(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "p.go")
	path := filepath.Join(dir, "p.llpkg")
	if err := os.WriteFile(src, []byte("package p\nconst Example = \"//go:embed a\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opts := Options{
		Files: []string{src}, PkgPath: "p", Emit: "package", OutputPath: path,
		Compiler: &cancelAfterCompile{cancel: cancel},
	}
	if _, err := Compile(ctx, opts); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation before publication, got %v", err)
	}
	opts.Compiler = nil
	for _, space := range []string{" ", "\t"} {
		if err := os.WriteFile(src, []byte("package p\n//go:embed"+space+"a\nvar A string\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Compile(t.Context(), opts); err == nil || !strings.Contains(err.Error(), "//go:embed") {
			t.Fatalf("expected an explicit error for unsupported embed input, got %v", err)
		}
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected package output after failure: %v", err)
	}
}

type uncheckedCompiler struct{ compiler.Local }

func (c *uncheckedCompiler) CompilePackage(ctx context.Context, req *compiler.CompileRequest) (*compiler.CompileResult, error) {
	// Simulate an implementation that silently drops tool-specific checks.
	unchecked := *req
	unchecked.ToolChecks = nil
	return c.Local.CompilePackage(ctx, &unchecked)
}

func TestToolPackageRejectsUncheckedResult(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "p.go")
	if err := os.WriteFile(src, []byte("package p\nconst X = 1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, emit := range []string{"package", "export"} {
		opts := Options{Files: []string{src}, PkgPath: "p", Emit: emit, OutputPath: filepath.Join(dir, emit), Compiler: &uncheckedCompiler{}}
		if _, err := Compile(t.Context(), opts); err == nil || !strings.Contains(err.Error(), "did not confirm tool checks") {
			t.Fatalf("%s: expected missing check confirmation, got %v", emit, err)
		}
		if _, err := os.Stat(opts.OutputPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: unexpected output: %v", emit, err)
		}
	}
}
