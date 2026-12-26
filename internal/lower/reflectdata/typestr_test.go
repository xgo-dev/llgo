package reflectdata

import (
	"encoding/binary"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
)

func TestDeclaredPkgNameOverridesPathFallback(t *testing.T) {
	pkgNames := map[string]string{
		"github.com/xgo-dev/llgo/test/go":            "gotest",
		"github.com/xgo-dev/llgo/test/go/typeargpkg": "other",
		"example.com/cmd/mytool":                     "main",
		"gopkg.in/yaml.v3":                           "yamlv3",
	}

	cases := []struct {
		name     string
		fullName string
		pkgNames map[string]string
		want     string
	}{
		{
			name:     "declared package name differs from dir",
			fullName: "github.com/xgo-dev/llgo/test/go.Item",
			pkgNames: pkgNames,
			want:     "gotest.Item",
		},
		{
			name:     "generic outer uses declared name and inner keeps full import path",
			fullName: "github.com/xgo-dev/llgo/test/go.genericReflectFuture[github.com/xgo-dev/llgo/test/go.genericReflectTuple[error]]",
			pkgNames: pkgNames,
			want:     "gotest.genericReflectFuture[github.com/xgo-dev/llgo/test/go.genericReflectTuple[error]]",
		},
		{
			name:     "generic cross-package type arg keeps full import path",
			fullName: "github.com/xgo-dev/llgo/test/go.genericReflectFuture[github.com/xgo-dev/llgo/test/go/typeargpkg.Item]",
			pkgNames: pkgNames,
			want:     "gotest.genericReflectFuture[github.com/xgo-dev/llgo/test/go/typeargpkg.Item]",
		},
		{
			name:     "generic pointer type arg keeps full import path",
			fullName: "github.com/xgo-dev/llgo/test/go.genericReflectFuture[*github.com/xgo-dev/llgo/test/go.genericReflectTuple[error]]",
			pkgNames: pkgNames,
			want:     "gotest.genericReflectFuture[*github.com/xgo-dev/llgo/test/go.genericReflectTuple[error]]",
		},
		{
			name:     "cross-package named type directly uses declared package name",
			fullName: "github.com/xgo-dev/llgo/test/go/typeargpkg.Item",
			pkgNames: pkgNames,
			want:     "other.Item",
		},
		{
			name:     "main package under cmd directory uses main qualifier",
			fullName: "example.com/cmd/mytool.App",
			pkgNames: pkgNames,
			want:     "main.App",
		},
		{
			name:     "dot-versioned package respects declared package name",
			fullName: "gopkg.in/yaml.v3.Node",
			pkgNames: pkgNames,
			want:     "yamlv3.Node",
		},
		{
			name:     "method-local type uses declared package name",
			fullName: "(*github.com/xgo-dev/llgo/test/go.Holder).Run.localState#2",
			pkgNames: pkgNames,
			want:     "gotest.localState",
		},
		{
			name:     "fallback to shortPkgName when pkgNames is nil",
			fullName: "example.com/handlers/v2.Server",
			pkgNames: nil,
			want:     "handlers.Server",
		},
		{
			name:     "predeclared error has no qualifier",
			fullName: "error",
			pkgNames: pkgNames,
			want:     "error",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatNamedTypeStr(tc.fullName, tc.pkgNames); got != tc.want {
				t.Fatalf("formatNamedTypeStr(%q) = %q, want %q", tc.fullName, got, tc.want)
			}
		})
	}
}

func TestLowerUsesDeclaredPkgNamesInABITypeStr(t *testing.T) {
	const (
		goTestPath = "github.com/xgo-dev/llgo/test/go"
		weirdPath  = "github.com/xgo-dev/llgo/test/go/weird"
	)

	pkg := goir.NewPackage(goTestPath, 8, 8)
	pkg.SetPkgName(goTestPath, "gotest")
	pkg.SetPkgName(weirdPath, "other")

	itemT := pkg.AddStructType(weirdPath+".Item", nil)
	nestedGenT := pkg.AddStructType(
		goTestPath+".genericReflectFuture["+goTestPath+".genericReflectTuple[error]]",
		nil,
	)
	crossGenT := pkg.AddStructType(
		goTestPath+".genericReflectFuture["+weirdPath+".Item]",
		nil,
	)
	ptrGenT := pkg.AddStructType(
		goTestPath+".genericReflectFuture[*"+goTestPath+".genericReflectTuple[error]]",
		nil,
	)
	embStructT := pkg.AddStructType("", []goir.FieldDesc{
		{Name: "Item", PkgPath: weirdPath, TypeID: itemT, Embedded: true},
	})
	zeroFnT := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	unexpIfaceT := pkg.AddInterfaceType("", []goir.MethodDesc{
		{Name: "secret", PkgPath: goTestPath, SigID: zeroFnT},
	})
	fnT := pkg.AddFuncType([]goir.TypeID{itemT}, []goir.TypeID{nestedGenT}, directive.CallConvGo, false)
	pkg.Freeze()

	cgu := lir.NewCGU(goTestPath, 8)
	if err := Lower(pkg, cgu, Options{GoVersion: "go1.27"}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	readStr := func(tid goir.TypeID) string {
		t.Helper()
		sym := TypeSymbol(goTestPath, pkg.Type(tid))
		for i := range cgu.Globals {
			g := &cgu.Globals[i]
			if g.Sym != sym {
				continue
			}
			off := int32(binary.LittleEndian.Uint32(g.Data[40:44]))
			p := int(off) + 1
			var n, shift int
			for {
				b := g.Data[p]
				p++
				n |= int(b&0x7f) << shift
				if b&0x80 == 0 {
					break
				}
				shift += 7
			}
			return string(g.Data[p : p+n])
		}
		t.Fatalf("missing type descriptor global %q", sym)
		return ""
	}

	checks := []struct {
		tid  goir.TypeID
		want string
	}{
		{itemT, "other.Item"},
		{nestedGenT, "gotest.genericReflectFuture[github.com/xgo-dev/llgo/test/go.genericReflectTuple[error]]"},
		{crossGenT, "gotest.genericReflectFuture[github.com/xgo-dev/llgo/test/go/weird.Item]"},
		{ptrGenT, "gotest.genericReflectFuture[*github.com/xgo-dev/llgo/test/go.genericReflectTuple[error]]"},
		{embStructT, "struct { other.Item }"},
		{unexpIfaceT, "interface { gotest.secret() }"},
		{fnT, "func(other.Item) gotest.genericReflectFuture[github.com/xgo-dev/llgo/test/go.genericReflectTuple[error]]"},
	}
	for _, tc := range checks {
		if got := readStr(tc.tid); got != tc.want {
			t.Fatalf("abi.Type.Str = %q, want %q", got, tc.want)
		}
	}
}
