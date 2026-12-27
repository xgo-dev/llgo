package midway_test

import (
	"go/ast"
	gobuild "go/build"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/midway"
)

func TestSymImplementationWidth(t *testing.T) {
	cases := []struct {
		sym  string
		want int
	}{
		{"demo.Kernel__llgo_simd0", 0},
		{"demo.Kernel__llgo_simd128", 128},
		{"demo.Kernel__llgo_simd256", 256},
		{"demo.Kernel__llgo_simd512", 512},
		{"(demo.Block__llgo_simd256).Sum", 256},
		{"(*demo.Block__llgo_simd512).Apply", 512},
		{"demo.Generic__llgo_simd128[int]", 128},
		{"demo.Plain", 0},
		{"demo.Fake__llgo_simd1280", 0},
	}
	for _, tc := range cases {
		if got := midway.SymImplementationWidth(tc.sym); got != tc.want {
			t.Errorf("SymImplementationWidth(%q) = %d, want %d", tc.sym, got, tc.want)
		}
	}
}

func TestRewriteGorootSIMDPackage(t *testing.T) {
	simdDir := filepath.Join(runtime.GOROOT(), "src", "simd")
	if _, err := os.Stat(filepath.Join(simdDir, "simd_stubs.go")); err != nil {
		t.Skipf("host GOROOT lacks src/simd/simd_stubs.go (requires Go 1.27+): %v", err)
	}

	for _, tc := range []struct {
		goos   string
		goarch string
		widths []string
	}{
		{"linux", "amd64", []string{"__llgo_simd0", "__llgo_simd128", "__llgo_simd256", "__llgo_simd512"}},
		{"linux", "arm64", []string{"__llgo_simd0", "__llgo_simd128"}},
		{"wasip1", "wasm", []string{"__llgo_simd0", "__llgo_simd128"}},
	} {
		t.Run(tc.goos+"/"+tc.goarch, func(t *testing.T) {
			ctx := gobuild.Default
			ctx.GOOS = tc.goos
			ctx.GOARCH = tc.goarch
			ctx.GOROOT = runtime.GOROOT()
			ctx.CgoEnabled = false
			ctx.BuildTags = []string{"goexperiment.simd"}

			bpkg, err := ctx.ImportDir(simdDir, 0)
			if err != nil {
				t.Fatalf("ImportDir(simd, %s/%s): %v", tc.goos, tc.goarch, err)
			}

			fset := token.NewFileSet()
			files := make([]*ast.File, 0, len(bpkg.GoFiles))
			origStubCount := 0
			for _, name := range bpkg.GoFiles {
				f, err := parser.ParseFile(fset, filepath.Join(simdDir, name), nil, parser.ParseComments)
				if err != nil {
					t.Fatalf("parse %s: %v", name, err)
				}
				if name == "simd_stubs.go" {
					for _, d := range f.Decls {
						if fd, ok := d.(*ast.FuncDecl); ok && fd.Body == nil {
							origStubCount++
						}
					}
				}
				files = append(files, f)
			}
			if origStubCount == 0 {
				t.Fatal("expected bodyless declarations in simd_stubs.go")
			}

			// Minimal stub importer sufficient to type-check package simd's AST.
			bridgePkg := gotypes.NewPackage("simd/internal/bridge", "bridge")
			zs := gotypes.NewTypeName(0, bridgePkg, "ZeroSized", nil)
			gotypes.NewNamed(zs, gotypes.NewStruct(nil, nil), nil)
			bridgePkg.Scope().Insert(zs)

			archPkg := gotypes.NewPackage("simd/archsimd", "archsimd")
			addVecType := func(pkg *gotypes.Package, name string) {
				tn := gotypes.NewTypeName(0, pkg, name, nil)
				gotypes.NewNamed(tn, gotypes.NewStruct(nil, nil), nil)
				pkg.Scope().Insert(tn)
			}
			for _, base := range []string{"Int8", "Int16", "Int32", "Int64", "Uint8", "Uint16", "Uint32", "Uint64", "Float32", "Float64", "Mask8", "Mask16", "Mask32", "Mask64"} {
				bits := 32
				switch {
				case strings.HasSuffix(base, "8"):
					bits = 8
				case strings.HasSuffix(base, "16"):
					bits = 16
				case strings.HasSuffix(base, "64"):
					bits = 64
				}
				for _, w := range []int{128, 256, 512} {
					name := base + "x" + itoa(w/bits)
					addVecType(archPkg, name)
					addVecType(bridgePkg, name)
				}
			}
			bridgePkg.MarkComplete()
			archPkg.MarkComplete()

			// Check only simd_types.go + simd_stubs.go + tofrom_<arch>.go with our
			// lightweight stub importer to verify Rewrite produces zero bodyless stubs
			// and generates all width variants cleanly.
			var coreFiles []*ast.File
			for i, name := range bpkg.GoFiles {
				if name == "simd_types.go" || name == "simd_stubs.go" || strings.HasPrefix(name, "tofrom_") {
					coreFiles = append(coreFiles, files[i])
				}
			}
			info := &gotypes.Info{
				Types:      make(map[ast.Expr]gotypes.TypeAndValue),
				Instances:  make(map[*ast.Ident]gotypes.Instance),
				Defs:       make(map[*ast.Ident]gotypes.Object),
				Uses:       make(map[*ast.Ident]gotypes.Object),
				Implicits:  make(map[ast.Node]gotypes.Object),
				Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
				Scopes:     make(map[ast.Node]*gotypes.Scope),
			}
			tpkg := gotypes.NewPackage("simd", "simd")
			conf := gotypes.Config{
				Importer: mapImporter{
					"simd/internal/bridge": bridgePkg,
					"simd/archsimd":        archPkg,
				},
			}
			if err := gotypes.NewChecker(&conf, fset, tpkg, info).Files(coreFiles); err != nil {
				t.Fatalf("typecheck simd core (%s/%s): %v", tc.goos, tc.goarch, err)
			}

			changed, _, err := midway.Rewrite(fset, tpkg, info, coreFiles, tc.goarch)
			if err != nil {
				t.Fatalf("midway.Rewrite(simd, %s): %v", tc.goarch, err)
			}
			if !changed {
				t.Fatalf("midway.Rewrite(simd, %s) reported changed=false", tc.goarch)
			}

			remainingBodyless := 0
			variantDecls := make(map[string]int)
			for _, f := range coreFiles {
				for _, d := range f.Decls {
					fd, ok := d.(*ast.FuncDecl)
					if !ok {
						continue
					}
					if fd.Body == nil {
						remainingBodyless++
					}
					for _, w := range tc.widths {
						if strings.HasSuffix(fd.Name.Name, w) {
							variantDecls[w]++
						}
					}
				}
			}
			if remainingBodyless != 0 {
				t.Fatalf("%s/%s: %d bodyless decls still remain after Midway rewrite", tc.goos, tc.goarch, remainingBodyless)
			}
			for _, w := range tc.widths {
				if variantDecls[w] == 0 {
					t.Errorf("%s/%s: expected specialized FromArch variants with suffix %s, got 0", tc.goos, tc.goarch, w)
				}
			}
		})
	}
}

func TestRewriteRejectsSIMDGlobalLinkBindings(t *testing.T) {
	simdPkg := makeMockSIMDPkg()
	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "go_linkname",
			src:  "package p\nimport \"simd\"\n//go:linkname g other.g\nvar g simd.Int32s\n",
			want: "cannot specialize go:linkname binding for SIMD-dependent global g",
		},
		{
			name: "llgo_link",
			src:  "package p\nimport \"simd\"\n//llgo:link g C.g\nvar g simd.Int32s\n",
			want: "cannot specialize llgo:link binding for SIMD-dependent global g",
		},
		{
			name: "export",
			src:  "package p\nimport \"simd\"\n//export g\nvar g simd.Int32s\n",
			want: "cannot specialize export binding for SIMD-dependent global g",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, "p.go", tc.src, parser.ParseComments)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			info := &gotypes.Info{
				Types:      make(map[ast.Expr]gotypes.TypeAndValue),
				Instances:  make(map[*ast.Ident]gotypes.Instance),
				Defs:       make(map[*ast.Ident]gotypes.Object),
				Uses:       make(map[*ast.Ident]gotypes.Object),
				Implicits:  make(map[ast.Node]gotypes.Object),
				Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
				Scopes:     make(map[ast.Node]*gotypes.Scope),
			}
			tpkg := gotypes.NewPackage("example.com/p", "p")
			conf := gotypes.Config{Importer: mapImporter{"simd": simdPkg}}
			if err := gotypes.NewChecker(&conf, fset, tpkg, info).Files([]*ast.File{f}); err != nil {
				t.Fatalf("typecheck: %v", err)
			}
			_, _, err = midway.Rewrite(fset, tpkg, info, []*ast.File{f}, "amd64")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Rewrite err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func makeMockSIMDPkg() *gotypes.Package {
	pkg := gotypes.NewPackage("simd", "simd")
	tn := gotypes.NewTypeName(0, pkg, "Int32s", nil)
	gotypes.NewNamed(tn, gotypes.NewStruct(nil, nil), nil)
	pkg.Scope().Insert(tn)
	pkg.MarkComplete()
	return pkg
}

type mapImporter map[string]*gotypes.Package

func (m mapImporter) Import(path string) (*gotypes.Package, error) {
	if p, ok := m[path]; ok {
		return p, nil
	}
	return nil, os.ErrNotExist
}

func itoa(n int) string {
	switch n {
	case 2:
		return "2"
	case 4:
		return "4"
	case 8:
		return "8"
	case 16:
		return "16"
	case 32:
		return "32"
	case 64:
		return "64"
	default:
		return ""
	}
}
