package types

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"go/version"
	"strings"
)

// prependFileGoVersion attaches a canonical //go:build go1.xx header to a
// synthesized generic source file whenever its effective Go language version
// differs from the package's GoVersion (preserving per-file version overrides
// across L1 ExportData without changing the wire format).
func prependFileGoVersion(src, fileVer, pkgGoVer string) string {
	fileLang := version.Lang(fileVer)
	if fileLang == "" {
		return src
	}
	if fileLang == version.Lang(pkgGoVer) {
		return src
	}
	return "//go:build " + fileLang + "\n\n" + src
}

// maxPackageFileLang returns the highest valid Go language version recorded in
// info.FileVersions across files (e.g. "go1.18" when a go 1.17 module includes
// a //go:build go1.18 generic file).
func maxPackageFileLang(files []*ast.File, info *gotypes.Info) string {
	if info == nil || len(info.FileVersions) == 0 {
		return ""
	}
	best := ""
	for _, f := range files {
		if lang := version.Lang(info.FileVersions[f]); lang != "" {
			if best == "" || version.Compare(lang, best) > 0 {
				best = lang
			}
		}
	}
	return best
}

// stubFileGoVersion selects the effective Go version for a synthesized
// bodyless declaration file (containing only vars/types/consts/prototypes and
// no function bodies) so synthesized generic types (e.g. `var cached Box[int]`
// extracted from a go 1.17 file) type-check cleanly without altering the Go
// version of any file that carries real generic function bodies.
func stubFileGoVersion(fileVer, maxFileLang string) string {
	lang := version.Lang(fileVer)
	if maxFileLang != "" && (lang == "" || version.Compare(maxFileLang, lang) > 0) {
		return maxFileLang
	}
	if lang != "" && version.Compare(lang, "go1.21") < 0 {
		return "go1.21"
	}
	return lang
}

func formatCanonicalAST(f *ast.File) (string, bool) {
	var rawBuf bytes.Buffer
	if err := format.Node(&rawBuf, token.NewFileSet(), f); err != nil {
		return "", false
	}
	// Re-parse without comments and re-format to guarantee canonical,
	// comment-free, position-independent output for deterministic L1 hashing.
	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, "g.go", rawBuf.Bytes(), 0)
	if err != nil {
		return "", false
	}
	parsed.Comments = nil
	var canonBuf bytes.Buffer
	if err := format.Node(&canonBuf, fset, parsed); err != nil {
		return "", false
	}
	return strings.TrimSpace(canonBuf.String()) + "\n", true
}

// hasUnexportedExternalType reports whether t mentions any unexported named
// or alias type declared outside rawPkg (which cannot be spelled by name in a
// synthesized `var x <Type>` declaration).
func hasUnexportedExternalType(t gotypes.Type, rawPkg *gotypes.Package, seen map[gotypes.Type]bool) bool {
	if t == nil || seen[t] {
		return false
	}
	seen[t] = true
	switch x := t.(type) {
	case *gotypes.Named:
		if obj := x.Obj(); obj != nil && obj.Pkg() != nil && obj.Pkg() != rawPkg && !obj.Exported() {
			return true
		}
		for i := range x.TypeArgs().Len() {
			if hasUnexportedExternalType(x.TypeArgs().At(i), rawPkg, seen) {
				return true
			}
		}
	case *gotypes.Alias:
		if obj := x.Obj(); obj != nil && obj.Pkg() != nil && obj.Pkg() != rawPkg && !obj.Exported() {
			return true
		}
		for i := range x.TypeArgs().Len() {
			if hasUnexportedExternalType(x.TypeArgs().At(i), rawPkg, seen) {
				return true
			}
		}
		return hasUnexportedExternalType(x.Rhs(), rawPkg, seen)
	case *gotypes.Pointer:
		return hasUnexportedExternalType(x.Elem(), rawPkg, seen)
	case *gotypes.Slice:
		return hasUnexportedExternalType(x.Elem(), rawPkg, seen)
	case *gotypes.Array:
		return hasUnexportedExternalType(x.Elem(), rawPkg, seen)
	case *gotypes.Map:
		return hasUnexportedExternalType(x.Key(), rawPkg, seen) || hasUnexportedExternalType(x.Elem(), rawPkg, seen)
	case *gotypes.Chan:
		return hasUnexportedExternalType(x.Elem(), rawPkg, seen)
	case *gotypes.Struct:
		for i := range x.NumFields() {
			if hasUnexportedExternalType(x.Field(i).Type(), rawPkg, seen) {
				return true
			}
		}
	case *gotypes.Interface:
		for i := range x.NumExplicitMethods() {
			if hasUnexportedExternalType(x.ExplicitMethod(i).Type(), rawPkg, seen) {
				return true
			}
		}
		for i := range x.NumEmbeddeds() {
			if hasUnexportedExternalType(x.EmbeddedType(i), rawPkg, seen) {
				return true
			}
		}
	case *gotypes.Signature:
		if x.Recv() != nil && hasUnexportedExternalType(x.Recv().Type(), rawPkg, seen) {
			return true
		}
		for i := range x.Params().Len() {
			if hasUnexportedExternalType(x.Params().At(i).Type(), rawPkg, seen) {
				return true
			}
		}
		for i := range x.Results().Len() {
			if hasUnexportedExternalType(x.Results().At(i).Type(), rawPkg, seen) {
				return true
			}
		}
	}
	return false
}
