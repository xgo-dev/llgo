package build

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/packages"
	llvm "github.com/xgo-dev/llvm"
	extplan9asm "github.com/xgo-dev/plan9asm"
)

// foreignNativeImports is shared by compilation and signature discovery. Its
// input has already been preprocessed under the selected package/target.
func foreignNativeImports(ctx *context, pkg *packages.Package, src []byte) (map[string]string, bool, error) {
	if !extplan9asm.SupportsNativeTarget(ctx.buildConf.Goos, ctx.buildConf.Goarch) {
		return nil, false, nil
	}
	_, decls := collectGoCgoPragmas(pkg.Syntax)
	if len(decls) == 0 {
		return nil, false, nil
	}
	funcs := extplan9asm.ForeignNativeFunctions(src, ctx.buildConf.Goarch)
	if len(funcs) == 0 {
		return nil, false, nil
	}
	imports := make(map[string]string)
	for _, d := range decls {
		if prev, ok := imports[d.local]; ok && prev != d.alias {
			return nil, true, fmt.Errorf("conflicting dynamic import %s", d.local)
		}
		imports[d.local] = d.alias
	}
	return imports, true, nil
}

// A source-proven byte alias observes the actual code symbol, not a byte-sized
// DATA definition. Keep the Go reference but let the native object own storage.
func externalizeNativeCodeAliases(goMod, nativeMod llvm.Module, plan *nativeAsmPlan) error {
	for _, object := range plan.aliases {
		if nativeMod.NamedFunction(object).IsNil() {
			continue
		}
		global := goMod.NamedGlobal(object)
		if global.IsNil() || global.IsDeclaration() {
			continue
		}
		if global.IsThreadLocal() || global.GlobalValueType().TypeKind() != llvm.IntegerTypeKind || global.GlobalValueType().IntTypeWidth() != 8 || !global.Initializer().IsNull() {
			return fmt.Errorf("native code alias %s conflicts with Go storage", object)
		}
		global.SetInitializer(llvm.Value{})
		global.SetLinkage(llvm.ExternalLinkage)
		global.SetGlobalConstant(false)
	}
	return nil
}
