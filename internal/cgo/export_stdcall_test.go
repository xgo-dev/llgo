package cgo

import (
	"context"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestExportHeaderStdcallConvention(t *testing.T) {
	src := `package wincgo

import "C"

//export WinAdd
//llgo:stdcall
func WinAdd(a, b C.int) C.int { return a + b }

//export CAdd
func CAdd(a, b C.int) C.int { return a + b }
`
	spec, err := target.Resolve("windows", "386", "")
	if err != nil {
		t.Fatalf("resolve windows/386: %v", err)
	}
	fset, files, sources := parsePackageForTest(t, spec, map[string]string{"win.go": src})
	res, err := Process(context.Background(), files, Options{
		PkgPath: "example.com/wincgo",
		Target:  spec,
		Fset:    fset,
		Sources: sources,
	})
	if err != nil {
		t.Fatalf("Process failed: %v", err)
	}
	assertNoErrors(t, res.Diagnostics)
	if res.ExportHeader == nil {
		t.Fatal("expected generated _cgo_export.h")
	}
	hdr := string(res.ExportHeader.Content)
	if !strings.Contains(hdr, "extern int __stdcall WinAdd(int a, int b);") {
		t.Fatalf("expected __stdcall declaration for WinAdd in _cgo_export.h:\n%s", hdr)
	}
	if !strings.Contains(hdr, "extern int CAdd(int a, int b);") {
		t.Fatalf("expected standard cdecl declaration for CAdd in _cgo_export.h:\n%s", hdr)
	}
}
