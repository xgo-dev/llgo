package dag

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/goir"
)

// The dependency's named type is exported through a second package. Both
// actions must preserve type identity without reopening either package.
func TestToolPackageTransitiveExports(t *testing.T) {
	dir := t.TempDir()
	write := func(name, src string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(src), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	var imports string
	cfg := write("importcfg", "")
	compile := func(name, emit, src string) ([]byte, []byte) {
		t.Helper()
		in := write(name+".go", src)
		out := filepath.Join(dir, name+"."+emit)
		res, err := ToolCompile(t.Context(), ToolCompileOptions{
			PkgPath: "example.com/" + name, Files: []string{in}, ImportCfg: cfg,
			Emit: emit, OutputPath: out,
		})
		if err != nil || res.Failed || len(res.ExportData) == 0 {
			t.Fatalf("compile %s %s: %+v, %v", emit, name, res, err)
		}
		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(in); err != nil {
			t.Fatal(err)
		}
		if emit == "export" {
			if !bytes.Equal(data, res.ExportData) {
				t.Fatalf("%s: published export differs from compiler result", name)
			}
			imports += "packagefile example.com/" + name + "=" + out + "\n"
			write("importcfg", imports)
		}
		return data, res.ExportData
	}
	compile("base", "export", "package base\ntype ID uint64\n")
	compile("alias", "export", "package alias\nimport \"example.com/base\"\ntype Key = base.ID\n")
	const src = "package use\nimport (\"example.com/alias\"; \"example.com/base\")\nfunc From(k alias.Key) base.ID { return k }\n"
	snapshot, want := compile("use", "package", src)
	if p, err := goir.DecodePackage(snapshot); err != nil || !p.Func("example.com/use.From").IsDefined() {
		t.Fatalf("missing function using exported alias: %v", err)
	}
	if got, _ := compile("use", "export", src); !bytes.Equal(got, want) {
		t.Fatal("package and export actions disagree on the L1 API")
	}
}

func TestToolPackageRejectedInputsPreserveOutput(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "p.go")
	dst := filepath.Join(dir, "p.llpkg")
	missing := filepath.Join(dir, "missing")
	cfg := filepath.Join(dir, "importcfg")
	if err := os.WriteFile(src, []byte("package p\nconst Value = 1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("prior build"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, config, want string
		change             func(*ToolCompileOptions)
	}{
		{"unknown output", "", "unsupported -emit", func(o *ToolCompileOptions) { o.Emit = "object" }},
		{"missing package identity", "", "requires -p", func(o *ToolCompileOptions) { o.PkgPath = "" }},
		{"implicit search", "", "explicit -importcfg", func(o *ToolCompileOptions) { o.IncludeDirs = []string{dir} }},
		{"unsupported diagnostics", "", "-complete", func(o *ToolCompileOptions) { o.Complete = true }},
		{"missing config", "", "parse -importcfg", func(o *ToolCompileOptions) { o.ImportCfg = missing }},
		{"missing source", "", "read " + missing, func(o *ToolCompileOptions) { o.Files = []string{missing} }},
		{"unavailable compiler", "", "start compile", func(o *ToolCompileOptions) { o.Compiler = &compiler.Exec{Path: missing} }},
		{"remapped import", "importmap x=y", "importmap", nil},
		{"local import", "packagefile ./x=" + src, "local import", nil},
		{"missing export", "packagefile x=" + missing, "read packagefile for x", nil},
		{"source as export", "packagefile x=" + src, "LLGo L1 export", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := ToolCompileOptions{Files: []string{src}, PkgPath: "p", Emit: "package", OutputPath: dst, NoLocalImports: true}
			if tc.config != "" {
				if err := os.WriteFile(cfg, []byte(tc.config+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
				o.ImportCfg = cfg
			}
			if tc.change != nil {
				tc.change(&o)
			}
			if _, err := ToolCompile(t.Context(), o); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
			if data, err := os.ReadFile(dst); err != nil || string(data) != "prior build" {
				t.Fatalf("previous output changed: %q, %v", data, err)
			}
		})
	}
}

func TestToolPackageExportStopsAtFirstError(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "bad.go")
	out := filepath.Join(dir, "bad.exp")
	if err := os.WriteFile(src, []byte("package bad\nvar A = missingA\nvar B = missingB\n"), 0600); err != nil {
		t.Fatal(err)
	}
	res, err := ToolCompile(t.Context(), ToolCompileOptions{
		Files: []string{src}, PkgPath: "bad", Emit: "export", OutputPath: out, HaltOnErr: true,
	})
	if err != nil || !res.Failed || len(res.Diagnostics) != 1 || len(res.ExportData) != 0 {
		t.Fatalf("unexpected diagnostics or export: %+v, %v", res, err)
	}
	d := res.Diagnostics[0]
	if d.File != src || d.Line != 2 || d.Col != 9 || !strings.Contains(d.Message, "missingA") {
		t.Fatalf("wrong first error: %+v", d)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("unexpected export on failure: %v", err)
	}
}
