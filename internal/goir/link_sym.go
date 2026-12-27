package goir

import (
	gotypes "go/types"
	"strings"

	"github.com/xgo-dev/llgo/directive"
)

func canonicalLinkTargetForFunc(origin directive.LinkOrigin, sym string, fn *gotypes.Func) string {
	var curPkg string
	if fn.Pkg() != nil {
		curPkg = fn.Pkg().Path()
	}
	sig, _ := fn.Type().(*gotypes.Signature)
	return canonicalLinkTargetSym(origin, sym, curPkg, sig != nil && sig.Params().Len() > 0)
}

// canonicalLinkTargetSym translates cross-package Go gc-style //go:linkname
// method targets (e.g. `reflect.Value.abiType` -> `(reflect.Value).abiType`,
// `reflect.(*rtype).Align` -> `(*reflect.rtype).Align`) into LLGo's canonical
// method symbol format produced by canonicalFuncSym.
//
// Same-package method linkname stubs (e.g. GOROOT reflect/badlinkname.go push
// markers such as `reflect.(*Value).pointer`), non-Go origins (C, stdcall,
// llvm, llgo), 0-parameter functions, versioned package path segments (e.g.
// `gopkg.in/yaml.v3.Unmarshal`), and already-canonical symbols are returned
// unchanged.
func canonicalLinkTargetSym(origin directive.LinkOrigin, sym, curPkg string, hasParams bool) string {
	if origin != directive.LinkOriginGo || !hasParams || sym == "" || strings.HasPrefix(sym, "(") {
		return sym
	}
	slash := strings.LastIndexByte(sym, '/')
	dirPrefix := sym[:slash+1]
	tail := sym[slash+1:]

	// Pointer-receiver gc form: <pkg>.(*<Type>).<Method> -> (*<dir><pkg>.<Type>).<Method>
	if idx := strings.Index(tail, ".(*"); idx > 0 {
		pkgSeg := tail[:idx]
		targetPkg := dirPrefix + pkgSeg
		if targetPkg == curPkg {
			return sym
		}
		rest := tail[idx+3:]
		if typeName, methodName, ok := strings.Cut(rest, ")."); ok &&
			typeName != "" && methodName != "" &&
			!strings.ContainsAny(pkgSeg, ".() ") &&
			!strings.ContainsAny(methodName, ".() ") {
			return "(*" + targetPkg + "." + typeName + ")." + methodName
		}
		return sym
	}

	// Value-receiver gc form: <pkg>.<Type>.<Method> -> (<dir><pkg>.<Type>).<Method>
	// Reject empty segments (e.g. `pkg..inittask`), versioned package path
	// segments (e.g. `gopkg.in/yaml.v3.Unmarshal`), and parenthesized forms.
	if strings.Contains(tail, "..") || strings.ContainsAny(tail, "() ") {
		return sym
	}
	parts := strings.Split(tail, ".")
	if len(parts) == 3 && parts[0] != "" && parts[1] != "" && parts[2] != "" && !isVersionSegment(parts[1]) {
		targetPkg := dirPrefix + parts[0]
		if targetPkg == curPkg {
			return sym
		}
		return "(" + targetPkg + "." + parts[1] + ")." + parts[2]
	}
	return sym
}

func isVersionSegment(s string) bool {
	if len(s) < 2 || s[0] != 'v' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
