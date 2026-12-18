package llvmattr_test

import (
	"os"
	"testing"

	"github.com/xgo-dev/llgo/internal/llvmattr"
	"github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llvm"
	"golang.org/x/tools/go/packages"
)

// The 32-bit runtimes include both wide channel constructors. Windows also
// provides the panic entry used by its fault handler.
func TestRuntimeAttributeModelSignatures(t *testing.T) {
	ssa.Initialize(ssa.InitAllTargets | ssa.InitAllTargetInfos | ssa.InitAllTargetMCs | ssa.InitAllAsmPrinters)
	for _, goos := range []string{"linux", "windows"} {
		t.Run(goos, func(t *testing.T) {
			testRuntimeAttributeModelSignatures(t, goos)
		})
	}
}

func testRuntimeAttributeModelSignatures(t *testing.T, goos string) {
	t.Helper()
	pkgs, err := packages.Load(&packages.Config{
		Mode: packages.LoadSyntax,
		Env:  append(os.Environ(), "GOOS="+goos, "GOARCH=386", "CGO_ENABLED=0"),
	}, ssa.PkgRuntime)
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != 1 {
		t.Fatalf("loaded %d runtime packages, want 1", len(pkgs))
	}
	if len(pkgs[0].Errors) != 0 {
		t.Fatalf("loading runtime: %v", pkgs[0].Errors)
	}
	rt := pkgs[0].Types
	for _, roots := range []bool{false, true} {
		prog := ssa.NewProgram(&ssa.Target{GOOS: goos, GOARCH: "386"})
		defer prog.Dispose()
		prog.SetRuntime(rt)
		prog.EnableGCRoots(roots)
		pkg := prog.NewPackage("p", "example.com/modeltest")
		for _, name := range llvmattr.RuntimeModelNames {
			if name == "PanicSignalAddr" && goos != "windows" {
				continue
			}
			if rt.Scope().Lookup(name) == nil {
				t.Fatalf("missing runtime declaration %s", name)
			}
			pkg.RuntimeFunc(name)
		}
		fn := pkg.Module().NamedFunction(ssa.PkgRuntime + ".NewChan64Aligned")
		if fn.IsNil() || fn.GetEnumAttributeAtIndex(0, llvm.AttributeKindID("noalias")).IsNil() {
			t.Fatal("NewChan64Aligned missing noalias")
		}
		if goos == "windows" {
			fn := pkg.Module().NamedFunction(ssa.PkgRuntime + ".PanicSignalAddr")
			if fn.IsNil() || fn.GetEnumFunctionAttribute(llvm.AttributeKindID("noreturn")).IsNil() {
				t.Fatal("PanicSignalAddr missing noreturn")
			}
		}
		if err := llvm.VerifyModule(pkg.Module(), llvm.ReturnStatusAction); err != nil {
			t.Fatalf("gcRoots=%t: %v", roots, err)
		}
	}
}
