package build

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/packages"
)

// This tests only the source address role. Frame/body legality is independently
// enforced by the existing native backend in signature discovery and codegen.
func TestPlan9AsmAddressOnlyNativeEntrySourceRole(t *testing.T) {
	files := nativeAddressFixtureFiles(t)
	fset := token.NewFileSet()
	syntax, err := parser.ParseFile(fset, "main.go", files["main.go"], parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	source := plan9AsmSource{path: "entry.s", source: []byte(files["entry.s"])}
	for _, path := range []string{"example.com/first", "example.com/second"} {
		config := types.Config{Sizes: types.SizesFor("gc", "amd64")}
		typed, err := config.Check(path, fset, []*ast.File{syntax}, nil)
		if err != nil {
			t.Fatal(err)
		}
		pkg := &packages.Package{Types: typed, Syntax: []*ast.File{syntax}}
		var object string
		for _, goos := range []string{"linux", "darwin", "windows"} {
			t.Run(path+"/"+goos, func(t *testing.T) {
				ctx := &context{buildConf: &Config{Goos: goos, Goarch: "amd64"}}
				plan, err := planNativeAsmComponents(ctx, pkg, []plan9AsmSource{source})
				if err != nil {
					t.Fatal(err)
				}
				if goos == "windows" {
					if len(plan.files) != 0 {
						t.Fatalf("unsupported target acquired a native address role: %v", plan.files)
					}
					return
				}
				opts := plan.files[source.path]
				if opts.GOOS != goos || len(opts.CodeEntries) != 1 || opts.CodeEntries["rawEntry"] == "" {
					t.Fatalf("exact uintptr DATA role missing for %s: %+v", goos, opts)
				}
				if object != "" && opts.CodeEntries["rawEntry"] != object {
					t.Fatal("source binding identity changed across targets")
				}
				object = opts.CodeEntries["rawEntry"]
				again, err := planNativeAsmComponents(ctx, pkg, []plan9AsmSource{source})
				if err != nil || again.files[source.path].CodeEntries["rawEntry"] != object {
					t.Fatalf("source binding identity is unstable: %v, %v", again, err)
				}
				for _, assembly := range []string{
					strings.ReplaceAll(files["entry.s"], "·entry(SB)", "entry(SB)"),
					strings.ReplaceAll(files["entry.s"], "·entry(SB)", "other·entry(SB)"),
					files["entry.s"] + "\nDATA ·entry(SB)/8, $rawEntry(SB)\n",
				} {
					plan, err := planNativeAsmComponents(ctx, pkg, []plan9AsmSource{{path: source.path, source: []byte(assembly)}})
					if err != nil || len(plan.files) != 0 {
						t.Fatalf("ambiguous or nonlocal DATA must have no native owner: %v, %v", plan, err)
					}
				}
				duplicate := files["entry.s"] + "\nGLOBL ·entry(SB), RODATA|NOPTR, $8\n"
				if _, err := planNativeAsmComponents(ctx, pkg, []plan9AsmSource{{path: source.path, source: []byte(duplicate)}}); err == nil || !strings.Contains(err.Error(), "native DATA owner ·entry is duplicated") {
					t.Fatalf("duplicate GLOBL diagnostic: %v", err)
				}
			})
		}
		names = append(names, object)
	}
	if names[0] == names[1] {
		t.Fatal("unrelated packages share a native entry identity")
	}
}

// Source directives can rename a global or intentionally collide with the
// generated carrier name. Both cases must remain declaration-driven failures.
func TestPlan9AsmAddressOnlyNativeEntryAliasRoles(t *testing.T) {
	base := nativeAddressFixtureFiles(t)
	ctx, apkg := nativeAddressFixturePackage(t, base, "linux", "amd64", "x86_64-unknown-linux-gnu")
	sources := []plan9AsmSource{{path: "entry.s", source: []byte(base["entry.s"])}}
	plan, err := planNativeAsmComponents(ctx, apkg.Package, sources)
	if err != nil {
		t.Fatal(err)
	}
	object := plan.files["entry.s"].CodeEntries["rawEntry"]
	if object == "" {
		t.Fatal("positive source role missing")
	}
	for _, row := range []struct{ name, directive, wantError string }{
		{"LLGo alias", "//llgo:link entry example.com/other.entry", "native DATA does not own uninitialized Go variable entry"},
		{"spaced LLGo alias", "// llgo:link entry example.com/other.entry", "native DATA does not own uninitialized Go variable entry"},
		{"normalized Go alias", "//go: linkname entry example.com/other.entry", "native DATA does not own uninitialized Go variable entry"},
		{"Go symbol collision", "//go:linkname shadow " + object + "\nfunc shadow()", "native code object collides with source alias"},
		{"native import collision", "//go:cgo_import_dynamic imported " + object, "native code object collides with source alias"},
	} {
		t.Run(row.name, func(t *testing.T) {
			source := strings.Replace(base["main.go"], "var entry uintptr", row.directive+"\nvar entry uintptr", 1)
			if strings.Contains(row.directive, "go:linkname") {
				source = strings.Replace(source, "package main\n", "package main\nimport _ \"unsafe\"\n", 1)
			}
			files := map[string]string{"go.mod": base["go.mod"], "main.go": source, "entry.s": base["entry.s"]}
			ctx, apkg := nativeAddressFixturePackage(t, files, "linux", "amd64", "x86_64-unknown-linux-gnu")
			if _, err := planNativeAsmComponents(ctx, apkg.Package, sources); err == nil || !strings.Contains(err.Error(), row.wantError) {
				t.Fatalf("source alias/collision error = %v, want %q", err, row.wantError)
			}
		})
	}
}
