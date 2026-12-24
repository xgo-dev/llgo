package overlay_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

// TestLLGoMapRTypeLayoutMatchesReflectdata verifies that llgoRType (iface.go)
// and llgoMapRType (freestanding.go) match internal/reflectdata's exact byte
// layout (rttiHdrT = 8*ws+16, mapRttiT = 10*ws+16 with Key@8*ws+16 and
// Elem@9*ws+16) on both 32-bit and 64-bit targets.
func TestLLGoMapRTypeLayoutMatchesReflectdata(t *testing.T) {
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:       &target.Spec{GOOS: "wasip1", GOARCH: "wasm"},
		GoMinor:      27,
		Freestanding: true,
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	var ifaceSrc, fsSrc []byte
	for _, sf := range ps.Sources {
		switch sf.Name {
		case "iface.go":
			ifaceSrc = sf.Src
		case "freestanding.go":
			fsSrc = sf.Src
		}
	}
	if len(ifaceSrc) == 0 || len(fsSrc) == 0 {
		t.Fatal("missing iface.go or freestanding.go in freestanding overlay")
	}

	extractTypes := func(fset *token.FileSet, name string, src []byte, want map[string]bool) []ast.Decl {
		file, perr := parser.ParseFile(fset, name, src, 0)
		if perr != nil {
			t.Fatalf("parse %s: %v", name, perr)
		}
		var out []ast.Decl
		for _, d := range file.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, sp := range gd.Specs {
				ts, ok := sp.(*ast.TypeSpec)
				if ok && want[ts.Name.Name] {
					out = append(out, &ast.GenDecl{Tok: token.TYPE, Specs: []ast.Spec{ts}})
				}
			}
		}
		return out
	}

	fset := token.NewFileSet()
	decls := []ast.Decl{
		&ast.GenDecl{
			Tok: token.IMPORT,
			Specs: []ast.Spec{
				&ast.ImportSpec{Path: &ast.BasicLit{Kind: token.STRING, Value: `"unsafe"`}},
			},
		},
	}
	decls = append(decls, extractTypes(fset, "iface.go", ifaceSrc, map[string]bool{"llgoRType": true})...)
	decls = append(decls, extractTypes(fset, "freestanding.go", fsSrc, map[string]bool{"llgoMapRType": true})...)
	trimmed := &ast.File{
		Name:  ast.NewIdent("runtime"),
		Decls: decls,
	}

	for _, ws := range []int64{4, 8} {
		sizes := &gotypes.StdSizes{WordSize: ws, MaxAlign: ws}
		conf := gotypes.Config{
			Sizes:    sizes,
			Importer: mapImporter{"unsafe": gotypes.Unsafe},
		}
		pkg, cerr := conf.Check("runtime", fset, []*ast.File{trimmed}, nil)
		if cerr != nil {
			t.Fatalf("check llgoRType/llgoMapRType (ws=%d): %v", ws, cerr)
		}

		hdrT := pkg.Scope().Lookup("llgoRType").Type().Underlying().(*gotypes.Struct)
		wantHdrSz := 8*ws + 16
		if got := sizes.Sizeof(hdrT); got != wantHdrSz {
			t.Fatalf("ws=%d: sizeof(llgoRType) = %d, want %d", ws, got, wantHdrSz)
		}

		mapT := pkg.Scope().Lookup("llgoMapRType").Type().Underlying().(*gotypes.Struct)
		wantMapSz := 10*ws + 16
		if got := sizes.Sizeof(mapT); got != wantMapSz {
			t.Fatalf("ws=%d: sizeof(llgoMapRType) = %d, want %d", ws, got, wantMapSz)
		}
		fields := make([]*gotypes.Var, mapT.NumFields())
		for i := range fields {
			fields[i] = mapT.Field(i)
		}
		offs := sizes.Offsetsof(fields)
		if offs[1] != wantHdrSz || offs[2] != wantHdrSz+ws {
			t.Fatalf("ws=%d: llgoMapRType key/elem offsets = (%d, %d), want (%d, %d)",
				ws, offs[1], offs[2], wantHdrSz, wantHdrSz+ws)
		}
	}
}

// TestCompatMapHashUsesWyHashAndNoFNV1a ensures Go 1.24, 1.25, 1.26, 1.27, and
// freestanding overlays include hash.go, never regress to byte-at-a-time
// fnv1aHash, and wire memhash/memhash32/memhash64/strhash through wyHash on
// Go 1.24-1.26 and freestanding targets.
func TestCompatMapHashUsesWyHashAndNoFNV1a(t *testing.T) {
	cases := []struct {
		goos, goarch string
		minor        int
		freestanding bool
		compatFile   string
	}{
		{"linux", "amd64", 24, false, "compat_map_go124.go"},
		{"linux", "386", 25, false, "compat_map_go124.go"},
		{"darwin", "arm64", 26, false, "compat_map_go126.go"},
		{"wasip1", "wasm", 27, true, "freestanding.go"},
		{"js", "wasm", 24, true, "freestanding.go"},
	}
	for _, tc := range cases {
		ps, err := overlay.Resolve("runtime", overlay.Config{
			Target:       &target.Spec{GOOS: tc.goos, GOARCH: tc.goarch},
			GoMinor:      tc.minor,
			Freestanding: tc.freestanding,
		})
		if err != nil {
			t.Fatalf("Resolve(%s/%s go1.%d): %v", tc.goos, tc.goarch, tc.minor, err)
		}
		var sawHashGo, sawCompat bool
		for _, sf := range ps.Sources {
			src := string(sf.Src)
			if strings.Contains(src, "fnv1aHash") {
				t.Fatalf("%s/%s go1.%d: %s still references fnv1aHash", tc.goos, tc.goarch, tc.minor, sf.Name)
			}
			if sf.Name == "hash.go" {
				sawHashGo = true
				for _, sym := range []string{"func wyHash(", "func wyHash32(", "func wyHash64("} {
					if !strings.Contains(src, sym) {
						t.Fatalf("hash.go missing %q", sym)
					}
				}
			}
			if sf.Name == tc.compatFile {
				sawCompat = true
				for _, call := range []string{"wyHash(", "wyHash32(", "wyHash64("} {
					if !strings.Contains(src, call) {
						t.Fatalf("%s missing %q", sf.Name, call)
					}
				}
			}
		}
		if !sawHashGo || !sawCompat {
			t.Fatalf("%s/%s go1.%d: sawHashGo=%v sawCompat=%v", tc.goos, tc.goarch, tc.minor, sawHashGo, sawCompat)
		}
	}
}

func TestPluginUnixOtherAllNonDarwinUnixTargets(t *testing.T) {
	for _, goos := range []string{"linux", "freebsd", "openbsd", "netbsd", "dragonfly", "android", "aix", "illumos", "solaris", "hurd"} {
		ps, err := overlay.Resolve("plugin", overlay.Config{
			Target:  &target.Spec{GOOS: goos, GOARCH: "amd64"},
			GoMinor: 27,
		})
		if err != nil {
			t.Fatalf("Resolve(plugin, %s): %v", goos, err)
		}
		var names []string
		for _, sf := range ps.Sources {
			names = append(names, sf.Name)
		}
		if !slices.Contains(names, "plugin_unix_other.go") || slices.Contains(names, "plugin_darwin.go") {
			t.Fatalf("goos=%s: got plugin files %v, want plugin_unix_other.go without plugin_darwin.go", goos, names)
		}
	}
}
