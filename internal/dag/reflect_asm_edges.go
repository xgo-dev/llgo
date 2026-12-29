package dag

import (
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
)

// attachReflectAsmStubEdges scopes reflect's asm trampoline targets
// (callReflect / callMethod / moveMakeFuncArgPtrs / rtReflectMakeFuncCall) to
// the actual reflect API entrypoints that can construct MakeFunc or flagMethod
// values, rather than package-wide AsmRefs or Value.Pointer()'s read-only
// methodValueCallCodePtr() address comparison.
func attachReflectAsmStubEdges(rawSum *goir.RawSummary) {
	if rawSum == nil || rawSum.Reach == nil {
		return
	}
	hasMakeFunc, hasMethodVal := false, false
	for i := range rawSum.Funcs {
		fs := &rawSum.Funcs[i]
		switch fs.Sym {
		case "reflect.makeFuncStub", "reflect.MakeFunc":
			hasMakeFunc = true
			fs.DirectCalls = appendUniqueSorted(fs.DirectCalls, "reflect.callReflect", "reflect.moveMakeFuncArgPtrs", "runtime.rtReflectMakeFuncCall")
		case "(reflect.Value).Method", "(*reflect.Value).Method",
			"(reflect.Value).MethodByName", "(*reflect.Value).MethodByName",
			"(reflect.Value).Methods", "(*reflect.Value).Methods":
			hasMethodVal = true
			fs.DirectCalls = appendUniqueSorted(fs.DirectCalls, "reflect.callMethod", "reflect.moveMakeFuncArgPtrs", "runtime.rtReflectMakeFuncCall")
		}
	}
	if !hasMakeFunc && !hasMethodVal {
		return
	}
	filtered := rawSum.Reach.AsmRefs[:0]
	for _, sym := range rawSum.Reach.AsmRefs {
		if (hasMakeFunc && sym == "reflect.callReflect") ||
			(hasMethodVal && sym == "reflect.callMethod") ||
			(hasMakeFunc && hasMethodVal && (sym == "reflect.moveMakeFuncArgPtrs" || sym == "runtime.rtReflectMakeFuncCall")) {
			continue
		}
		filtered = append(filtered, sym)
	}
	rawSum.Reach.AsmRefs = filtered
}

func appendUniqueSorted(dst []string, add ...string) []string {
	for _, s := range add {
		if !slices.Contains(dst, s) {
			dst = append(dst, s)
		}
	}
	slices.Sort(dst)
	return dst
}
