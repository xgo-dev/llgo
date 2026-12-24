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

func buildFixesTestPkg(t *testing.T, spec *target.Spec, pkgPath, src string) *goir.Package {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixes.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	fd := directive.ParseFile(fset, file, spec.GOOS, spec.GOARCH, directive.ScopeUser)
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	tpkg, err := (&types.Config{Target: spec, GoVersion: "go1.24", Scope: directive.ScopeUser}).Check(
		fset, pkgPath, []*ast.File{file}, []*directive.FileDirectives{fd}, info,
	)
	if err != nil {
		t.Fatalf("types.Check: %v", err)
	}
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage: %v", err)
	}
	return pkg
}

func TestGoIRCompilerFixesTypeAssertI2ISummaryAndMapIterLayout(t *testing.T) {
	src := `package fixes

type Writer interface {
	Write(p []byte) (int, error)
}
type StringWriter interface {
	WriteString(s string) (int, error)
}
type FullWriter interface {
	Writer
	StringWriter
}

type Buf struct{}

func (b *Buf) Write(p []byte) (int, error)       { return len(p), nil }
func (b *Buf) WriteString(s string) (int, error) { return len(s), nil }

func AssertDirect(a any) int {
	return a.(int)
}

func ConvertI2I(fw FullWriter) Writer {
	return fw
}

func BoxBufAsWriter(b *Buf) Writer {
	return b
}

func RangeMap(m map[int]int) int {
	sum := 0
	for k, v := range m {
		sum += k + v
	}
	return sum
}
`
	for _, tc := range []struct {
		goos, goarch string
		wantIterSz   int64
		wantStartOff int64
	}{
		{"linux", "amd64", 104, 96},
		{"linux", "386", 72, 64},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve: %v", err)
			}
			pkg := buildFixesTestPkg(t, spec, "example.com/fixes", src)

			// 1. Non-comma-ok x.(int) emits 1-result OpTypeAssert (delegating panic to runtime.panicAssert).
			fnAssert := pkg.Func("example.com/fixes.AssertDirect")
			if !fnAssert.IsDefined() {
				t.Fatal("missing AssertDirect")
			}
			var foundTA, foundPanic bool
			for bi := range fnAssert.NumBlocks() {
				b := fnAssert.BlockAt(bi)
				for vi := range b.NumValues() {
					v := b.Value(vi)
					if v.Op() == goir.OpTypeAssert {
						foundTA = true
						// Tuple must have 1 data result + 1 mem token (total 2 elems, NOT 3).
						if v.Type().NumTupleElems() != 2 {
							t.Fatalf("non-comma-ok OpTypeAssert tuple elems = %d, want 2 (1 data + 1 mem)", v.Type().NumTupleElems())
						}
					}
					if v.Op() == goir.OpPanic {
						foundPanic = true
					}
				}
			}
			if !foundTA || foundPanic {
				t.Fatalf("AssertDirect expected 1-result OpTypeAssert without raw OpPanic: foundTA=%v foundPanic=%v", foundTA, foundPanic)
			}

			// 2. Superset -> subset interface conversion (FullWriter -> Writer) marks UsesDynamicIfaceAssert.
			sum := pkg.Summary()
			convSum, ok := sum.Func("example.com/fixes.ConvertI2I")
			if !ok || !convSum.UsesDynamicIfaceAssert {
				t.Fatalf("ConvertI2I expected UsesDynamicIfaceAssert == true, got %+v", convSum)
			}

			// 3. Boxing *Buf into Writer MUST record ALL methods of *Buf (including WriteString) in BoxedImpls.
			var hasWrite, hasWriteString bool
			for _, bi := range sum.BoxedImpls {
				if bi.ConcreteMethod == "(*example.com/fixes.Buf).Write" {
					hasWrite = true
				}
				if bi.ConcreteMethod == "(*example.com/fixes.Buf).WriteString" {
					hasWriteString = true
				}
			}
			if !hasWrite || !hasWriteString {
				t.Fatalf("BoxedImpls missing full method set for boxed *Buf (Write=%v WriteString=%v): %+v",
					hasWrite, hasWriteString, sum.BoxedImpls)
			}

			// 4. for range map emits explicit OpAlloc of target-exact maps.Iter+started struct as OpMapIterInit arg[1].
			fnRange := pkg.Func("example.com/fixes.RangeMap")
			var foundIterInit bool
			for bi := range fnRange.NumBlocks() {
				b := fnRange.BlockAt(bi)
				for vi := range b.NumValues() {
					v := b.Value(vi)
					if v.Op() != goir.OpMapIterInit {
						continue
					}
					foundIterInit = true
					if v.NumArgs() != 2 {
						t.Fatalf("OpMapIterInit args = %d, want 2 (map, iterBufPtr)", v.NumArgs())
					}
					iterPtrT := v.Arg(1).Type()
					if iterPtrT.Kind() != goir.TypePointer || iterPtrT.Elem().Kind() != goir.TypeStruct {
						t.Fatalf("OpMapIterInit arg[1] type = %s, want *struct", iterPtrT)
					}
					bufT := iterPtrT.Elem()
					if bufT.Size() != tc.wantIterSz {
						t.Fatalf("mapIterBuf size = %d, want %d", bufT.Size(), tc.wantIterSz)
					}
					if !bufT.HasPointers() {
						t.Fatal("mapIterBuf must report HasPointers() == true")
					}
					lastF := bufT.Field(bufT.NumFields() - 1)
					if lastF.Name != "started" || lastF.Offset != tc.wantStartOff {
						t.Fatalf("mapIterBuf last field = (%q @ %d), want (started @ %d)", lastF.Name, lastF.Offset, tc.wantStartOff)
					}
				}
			}
			if !foundIterInit {
				t.Fatal("RangeMap missing OpMapIterInit")
			}
		})
	}
}
