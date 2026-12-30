package goir_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func TestUnsafeMultiResultAndDataBuiltins(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	const src = `package unsafepair

import "unsafe"

type MyInt int
type MyInt8 int8
type MyUint8 uint8
type MyPtr *byte
type MySlice []byte

func addPair() (unsafe.Pointer, int)     { return nil, 0 }
func addNamedPair() (unsafe.Pointer, MyInt8) { return nil, -1 }
func addUnsignedPair() (unsafe.Pointer, MyUint8) { return nil, 255 }
func slicePair() (*byte, int)            { var b [4]byte; return &b[0], 4 }
func sliceNamedPair() (MyPtr, MyInt)     { var b [4]byte; return MyPtr(&b[0]), 2 }
func stringPair() (*byte, int)           { var b [4]byte; return &b[0], 4 }
func sliceOne() MySlice                  { return make(MySlice, 2) }
func stringOne() string                  { return "ok" }

func UseAdd() unsafe.Pointer          { return unsafe.Add(addPair()) }
func UseAddNamed() unsafe.Pointer     { return unsafe.Add(addNamedPair()) }
func UseAddUnsigned() unsafe.Pointer  { return unsafe.Add(addUnsignedPair()) }
func UseSlice() []byte                { return unsafe.Slice(slicePair()) }
func UseSliceNamed() []byte           { return unsafe.Slice(sliceNamedPair()) }
func UseString() string               { return unsafe.String(stringPair()) }
func UseStringNamed() string          { return unsafe.String(sliceNamedPair()) }
func UseSliceDataChained() *byte      { return unsafe.SliceData(unsafe.Slice(slicePair())) }
func UseStringDataChained() *byte     { return unsafe.StringData(unsafe.String(stringPair())) }
func UseSliceDataNamed() *byte        { return unsafe.SliceData(sliceOne()) }
func UseStringDataCall() *byte        { return unsafe.StringData(stringOne()) }

func addGen[N ~int | ~int8 | ~uint8](fn func() (unsafe.Pointer, N)) unsafe.Pointer {
	return unsafe.Add(fn())
}

func sliceGen[T any, N ~int | ~int8](fn func() (*T, N)) []T {
	return unsafe.Slice(fn())
}

func stringGen[N ~int | ~int8](fn func() (*byte, N)) string {
	return unsafe.String(fn())
}

func sliceDataGen[S ~[]E, E any](fn func() S) *E {
	return unsafe.SliceData(fn())
}

func UseGenerics() (unsafe.Pointer, []byte, string, *byte) {
	return addGen(addNamedPair), sliceGen(slicePair), stringGen(stringPair), sliceDataGen(sliceOne)
}
`
	tpkg, fset, files, info := checkPkgWithFiles(t, spec, "go1.24", "example.com/unsafepair", map[string]string{
		"unsafepair.go": src,
	}, nil)
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		GOOS:         "linux",
		GOARCH:       "amd64",
		GoWordSize:   8,
		PhysAddrSize: 8,
	}, tpkg, fset, files, info)
	if err != nil {
		t.Fatalf("BuildPackage unsafepair: %v", err)
	}
	if err := pkg.Verify(); err != nil {
		t.Fatalf("pkg.Verify unsafepair: %v", err)
	}

	checks := []struct {
		sym string
		op  goir.Op
		int string
	}{
		{"example.com/unsafepair.UseAdd", goir.OpPtrAdd, ""},
		{"example.com/unsafepair.UseAddNamed", goir.OpPtrAdd, ""},
		{"example.com/unsafepair.UseAddUnsigned", goir.OpPtrAdd, ""},
		{"example.com/unsafepair.UseSlice", goir.OpIntrinsic, "unsafe.Slice"},
		{"example.com/unsafepair.UseSliceNamed", goir.OpIntrinsic, "unsafe.Slice"},
		{"example.com/unsafepair.UseString", goir.OpIntrinsic, "unsafe.String"},
		{"example.com/unsafepair.UseStringNamed", goir.OpIntrinsic, "unsafe.String"},
		{"example.com/unsafepair.UseSliceDataChained", goir.OpSlicePtr, ""},
		{"example.com/unsafepair.UseStringDataChained", goir.OpStringPtr, ""},
		{"example.com/unsafepair.UseSliceDataNamed", goir.OpSlicePtr, ""},
		{"example.com/unsafepair.UseStringDataCall", goir.OpStringPtr, ""},
	}
	for _, tc := range checks {
		fn := pkg.Func(tc.sym)
		if !fn.Valid() {
			t.Fatalf("missing function %s", tc.sym)
		}
		found := false
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op() == tc.op && (tc.int == "" || v.SymName() == tc.int) {
					found = true
				}
			}
		}
		if !found {
			t.Fatalf("%s missing expected op %v (%q)\n%s", tc.sym, tc.op, tc.int, fn.String())
		}
	}
}

func TestDuplicateExternalLinknameGlobalDedup(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	const src = `package linkdup

import _ "unsafe"

//go:linkname scalarA C.llgo_test_shared_scalar
var scalarA int32

//llgo:link scalarB C.llgo_test_shared_scalar
var scalarB int32

func ReadBoth() int32 {
	return scalarA + scalarB
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "linkdup.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	fd := directive.ParseFile(fset, file, spec.GOOS, spec.GOARCH, directive.ScopeUser)
	info := &gotypes.Info{
		Types:        make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:    make(map[*ast.Ident]gotypes.Instance),
		Defs:         make(map[*ast.Ident]gotypes.Object),
		Uses:         make(map[*ast.Ident]gotypes.Object),
		Implicits:    make(map[ast.Node]gotypes.Object),
		Selections:   make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:       make(map[ast.Node]*gotypes.Scope),
		FileVersions: make(map[*ast.File]string),
	}
	tpkg, err := (&types.Config{
		Target:    spec,
		GoVersion: "go1.24",
		Scope:     directive.ScopeUser,
	}).Check(fset, "example.com/linkdup", []*ast.File{file}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("typecheck linkdup: %v", err)
	}
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   8,
		PhysAddrSize: 8,
	}, tpkg, fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("BuildPackage linkdup: %v", err)
	}
	if err := pkg.Verify(); err != nil {
		t.Fatalf("pkg.Verify linkdup: %v", err)
	}
	count := 0
	for i := range pkg.NumGlobals() {
		g := pkg.Global(i)
		if g.Sym == "llgo_test_shared_scalar" {
			if !g.External {
				t.Fatal("llgo_test_shared_scalar must remain External")
			}
			count++
		}
	}
	if count != 1 {
		t.Fatalf("llgo_test_shared_scalar emitted %d times, want 1", count)
	}
}
