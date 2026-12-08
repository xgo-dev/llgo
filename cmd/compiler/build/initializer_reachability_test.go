package build

import (
	"github.com/xgo-dev/llgo/types"
	"go/token"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/ssa"
)

func TestInitializerReachability(t *testing.T) {
	const runtimeAPI = `package runtime
func SetFinalizer(any, any) {}
func AddCleanup[T, S any](*T, func(S), S) {}
`
	for _, tc := range []struct {
		name, body, want string
		opaque, external bool
	}{
		{name: "plain finalizer", body: "runtime.SetFinalizer(ptr, observe)", want: "observe"},
		{name: "already reachable callback", body: "observe(ptr); runtime.SetFinalizer(ptr, observe)", want: "observe"},
		{name: "closure registers another callback", body: "captured := new(int); runtime.SetFinalizer(ptr, func(*int) { runtime.SetFinalizer(captured, observe) })", want: "observe"},
		{name: "typed cleanup", body: "runtime.AddCleanup(ptr, observe, ptr)", want: "observe"},
		{name: "converted function", body: "runtime.SetFinalizer(ptr, callback(observe))", want: "observe"},
		{name: "callback converted from named interface", body: "var fn marker = callback(observe); runtime.SetFinalizer(ptr, fn)", want: "observe"},
		{name: "exported registration", external: true, opaque: true},
		{name: "clear finalizer", body: "runtime.SetFinalizer(ptr, nil)"},
		{name: "dynamic callback", body: "runtime.SetFinalizer(ptr, stored)", opaque: true},
		{name: "indirect registration", body: "register := runtime.SetFinalizer; invoke(register)", opaque: true},
		{name: "bodyless callback", body: "runtime.SetFinalizer(ptr, foreign)", opaque: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prog := ssa.NewProgram(token.NewFileSet(), ssa.SanityCheckFunctions|ssa.InstantiateGenerics)
			imports := make(codecInitTestImporter)
			runtimePkg := checkFormatTestPackage(t, prog.Fset, "runtime", runtimeAPI, types.Config{})
			prog.CreatePackage(runtimePkg.Types, runtimePkg.Syntax, runtimePkg.TypesInfo, true)
			imports["runtime"] = runtimePkg.Types
			pkg := checkFormatTestPackage(t, prog.Fset, "main", `package main
import "runtime"
var ptr = new(int)
type marker interface { Mark() }
type callback func(*int)
func (callback) Mark() {}
func observe(*int) {}
func foreign(*int)
func invoke(register func(any, any)) { register(ptr, observe) }
var stored any = observe
func main() { `+tc.body+` }
`, types.Config{Importer: imports, DisableUnusedImportCheck: true})
			root := prog.CreatePackage(pkg.Types, pkg.Syntax, pkg.TypesInfo, true)
			prog.Build()
			roots := []*ssa.Function{root.Func("main")}
			if tc.external {
				roots = append(roots, prog.Package(runtimePkg.Types).Func("SetFinalizer"))
			}
			result, expandedRoots := initializerReachability(roots, true)
			if tc.opaque {
				if result != nil {
					t.Fatal("unknown callback target allowed initializer omission")
				}
				return
			}
			if result == nil {
				t.Fatal("known callback target rejected")
			}
			if tc.want != "" {
				callback := root.Func(tc.want)
				if _, ok := result.Reachable[callback]; !ok || !slices.Contains(expandedRoots, callback) ||
					!hasCallPath(result.CallGraph, expandedRoots, callback, nil) {
					t.Fatalf("callback %s is missing from the reachability proof", tc.want)
				}
			}
		})
	}
}
