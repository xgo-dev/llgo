package plan9asm

import (
	"fmt"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/target"
)

func isWasmBytealgIndexByteFile(pkgPath string, spec *target.Spec, funcSyms []string) bool {
	if pkgPath != "internal/bytealg" || spec == nil || spec.GOARCH != "wasm" {
		return false
	}
	return slices.Contains(funcSyms, "internal/bytealg.IndexByte") ||
		slices.Contains(funcSyms, "internal/bytealg.IndexByteString")
}

// emitWasmBytealgIndexByteIR lowers internal/bytealg/indexbyte_wasm.s directly
// to Go-ABI wrappers calling runtime.indexByte (matching lower_calls.go's
// direct call lowering), avoiding p9ir translation errors on Go's hand-written
// emscripten memchr<> helper in indexbyte_wasm.s.
func emitWasmBytealgIndexByteIR(triple string, spec *target.Spec, funcSyms []string) string {
	wordTy := "i64"
	if effectiveWordSize(spec) == 4 {
		wordTy = "i32"
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "target triple = %q\n\n", triple)
	fmt.Fprintf(&sb, "declare %s @\"runtime.indexByte\"(ptr, %s, i8) nounwind\n", wordTy, wordTy)
	if slices.Contains(funcSyms, "internal/bytealg.IndexByte") {
		fmt.Fprintf(&sb, "\ndefine %s @\"internal/bytealg.IndexByte\"({ ptr, %s, %s } %%b, i8 %%c) nounwind {\n", wordTy, wordTy, wordTy)
		fmt.Fprintf(&sb, "entry:\n")
		fmt.Fprintf(&sb, "  %%p = extractvalue { ptr, %s, %s } %%b, 0\n", wordTy, wordTy)
		fmt.Fprintf(&sb, "  %%n = extractvalue { ptr, %s, %s } %%b, 1\n", wordTy, wordTy)
		fmt.Fprintf(&sb, "  %%r = tail call %s @\"runtime.indexByte\"(ptr %%p, %s %%n, i8 %%c) nounwind\n", wordTy, wordTy)
		fmt.Fprintf(&sb, "  ret %s %%r\n", wordTy)
		sb.WriteString("}\n")
	}
	if slices.Contains(funcSyms, "internal/bytealg.IndexByteString") {
		fmt.Fprintf(&sb, "\ndefine %s @\"internal/bytealg.IndexByteString\"({ ptr, %s } %%s, i8 %%c) nounwind {\n", wordTy, wordTy)
		fmt.Fprintf(&sb, "entry:\n")
		fmt.Fprintf(&sb, "  %%p = extractvalue { ptr, %s } %%s, 0\n", wordTy)
		fmt.Fprintf(&sb, "  %%n = extractvalue { ptr, %s } %%s, 1\n", wordTy)
		fmt.Fprintf(&sb, "  %%r = tail call %s @\"runtime.indexByte\"(ptr %%p, %s %%n, i8 %%c) nounwind\n", wordTy, wordTy)
		fmt.Fprintf(&sb, "  ret %s %%r\n", wordTy)
		sb.WriteString("}\n")
	}
	return sb.String()
}
