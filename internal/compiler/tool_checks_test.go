package compiler

import (
	"bytes"

	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestCompilePackageToolChecksRequired(t *testing.T) {
	req := &CompileRequest{
		PkgPath: "p", Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"},
		Files:      []SourceFile{{Name: "p.go", Data: []byte("package p\n//go:noescape\nfunc Bad() {}\n")}},
		ToolChecks: &ToolCheckOptions{},
	}
	// A worker started without the tool's checker must fail even when all
	// optional flags are false. No export or package may escape the worker.
	var in, out bytes.Buffer
	if err := send(&in, "compile", req); err != nil {
		t.Fatal(err)
	}
	if err := Serve(t.Context(), &in, &out, nil); err != nil {
		t.Fatal(err)
	}
	msg, err := receive(&out)
	if err != nil {
		t.Fatal(err)
	}
	var reply frontendReply
	if err := msg.decode(&reply); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reply.Failure, "tool checks are unavailable") || len(reply.Output.ExportData) != 0 || len(reply.Package) != 0 {
		t.Fatalf("worker without checker accepted tool request: %q", reply.Failure)
	}
	// The separate compile executable installs the same checker as llgo.
	child := subprocess(t)
	res, err := child.CompilePackage(t.Context(), req)
	if err == nil || res == nil || len(res.Diagnostics) == 0 || !strings.Contains(res.Diagnostics[0].Message, "//go:noescape") || res.Package != nil || len(res.ExportData) != 0 {
		t.Fatalf("worker should reject invalid noescape: %+v, %v", res, err)
	}
}
