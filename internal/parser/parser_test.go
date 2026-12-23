package parser

import (
	"crypto/sha256"
	"go/token"
	"os"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/directive"
)

func TestParseFileInMemoryAndFlagOnlyCgo(t *testing.T) {
	src := []byte(`package demo

// #cgo LDFLAGS: -lm
// #cgo noescape sqrt
// #cgo nocallback sqrt
import "C"

//go:linkname Sqrt C.sqrt
func Sqrt(x float64) float64
`)
	fset := token.NewFileSet()
	pf, err := ParseFile(fset, "demo.go", src, "linux", "amd64", directive.ScopeUser)
	if err != nil {
		t.Fatalf("ParseFile failed: %v", err)
	}
	if pf.Filename != "demo.go" {
		t.Fatalf("Filename = %q, want demo.go", pf.Filename)
	}
	if want := sha256.Sum256(src); pf.ContentSHA != want {
		t.Fatalf("ContentSHA = %x, want %x", pf.ContentSHA, want)
	}
	if pf.AST == nil || pf.AST.Name.Name != "demo" {
		t.Fatalf("unexpected AST: %v", pf.AST)
	}
	if !pf.HasCgo() || !pf.IsFlagOnlyCgo() {
		t.Fatalf("expected HasCgo=true, IsFlagOnlyCgo=true, got HasCgo=%v IsFlagOnly=%v", pf.HasCgo(), pf.IsFlagOnlyCgo())
	}
	if len(pf.Diagnostics()) != 0 {
		t.Fatalf("unexpected diagnostics: %v", pf.Diagnostics())
	}
	if len(pf.Directives.All()) != 1 || pf.Directives.All()[0].LinkTarget != "sqrt" {
		t.Fatalf("unexpected directives: %+v", pf.Directives.All())
	}
}

func TestParseFileFromDiskAndRealCgo(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cgo.go")
	src := []byte(`package cgo

// #include <math.h>
import "C"

func Root(x float64) float64 { return float64(C.sqrt(C.double(x))) }
`)
	if err := os.WriteFile(path, src, 0o644); err != nil {
		t.Fatalf("write temp file: %v", err)
	}

	pf, err := ParseFile(nil, path, nil, "darwin", "arm64", directive.ScopeUser)
	if err != nil {
		t.Fatalf("ParseFile from disk failed: %v", err)
	}
	if want := sha256.Sum256(src); pf.ContentSHA != want {
		t.Fatalf("ContentSHA mismatch")
	}
	if !pf.HasCgo() || pf.IsFlagOnlyCgo() {
		t.Fatalf("expected HasCgo=true, IsFlagOnlyCgo=false; got HasCgo=%v IsFlagOnly=%v", pf.HasCgo(), pf.IsFlagOnlyCgo())
	}
}

func TestParseFileScopeErrorsAndNilSafety(t *testing.T) {
	var nilPF *ParsedFile
	if nilPF.HasCgo() || nilPF.IsFlagOnlyCgo() || nilPF.Diagnostics() != nil {
		t.Fatal("nil *ParsedFile methods must be safe")
	}

	src := []byte(`package p

//llgointernal:tls
var curM uintptr
`)
	pfUser, err := ParseFile(token.NewFileSet(), "p.go", src, "linux", "amd64", directive.ScopeUser)
	if err != nil {
		t.Fatalf("unexpected syntax error: %v", err)
	}
	if len(pfUser.Diagnostics()) == 0 || pfUser.Diagnostics()[0].Code != "LLGO0103" {
		t.Fatalf("expected LLGO0103 diagnostic in ScopeUser, got %+v", pfUser.Diagnostics())
	}

	pfRT, err := ParseFile(token.NewFileSet(), "p.go", src, "linux", "amd64", directive.ScopeRuntime)
	if err != nil {
		t.Fatalf("unexpected syntax error: %v", err)
	}
	if len(pfRT.Diagnostics()) != 0 {
		t.Fatalf("ScopeRuntime expected 0 diagnostics, got %+v", pfRT.Diagnostics())
	}

	// Syntax error must return non-nil error.
	if _, err := ParseFile(token.NewFileSet(), "bad.go", []byte("package bad\nfunc ({"), "linux", "amd64", directive.ScopeUser); err == nil {
		t.Fatal("expected syntax error for invalid Go source")
	}
}
