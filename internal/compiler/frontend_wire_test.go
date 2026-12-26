package compiler

import (
	"bytes"
	"fmt"
	"reflect"
	"testing"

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
