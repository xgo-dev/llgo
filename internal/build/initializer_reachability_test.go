package build

import (
	"go/token"
	"go/types"
	"testing"

	"golang.org/x/tools/go/ssa"
)

func TestInitializerReachability(t *testing.T) {
	const runtimeAPI = `package runtime
func SetFinalizer(any, any) {}
func AddCleanup[T, S any](*T, func(S), S) {}
`
	for _, tc := range []struct {
		name, body, want string
		opaque           bool
	}{
		{name: "plain finalizer", body: "runtime.SetFinalizer(ptr, observe)", want: "observe"},
		{name: "closure registers another callback", body: "runtime.SetFinalizer(ptr, func(*int) { runtime.SetFinalizer(ptr, observe) })", want: "observe"},
		{name: "typed cleanup", body: "runtime.AddCleanup(ptr, observe, ptr)", want: "observe"},
		{name: "converted function", body: "runtime.SetFinalizer(ptr, callback(observe))", want: "observe"},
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
type callback func(*int)
func observe(*int) {}
func foreign(*int)
func invoke(register func(any, any)) { register(ptr, observe) }
var stored any = observe
func main() { `+tc.body+` }
`, types.Config{Importer: imports, DisableUnusedImportCheck: true})
			root := prog.CreatePackage(pkg.Types, pkg.Syntax, pkg.TypesInfo, true)
			prog.Build()
			result := initializerReachability([]*ssa.Function{root.Func("main")})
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
				if _, ok := result.Reachable[root.Func(tc.want)]; !ok {
					t.Fatalf("callback %s is unreachable", tc.want)
				}
			}
		})
	}
}
