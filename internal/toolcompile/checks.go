package toolcompile

import (
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/token"
	gotypes "go/types"
	"path"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/directive"
)

// stdRuntimePkgs matches Go cmd/internal/objabi.LookupPkgSpecial(pkg).Runtime
// (plus Go 1.22-1.26 runtime/internal/* and internal/runtime/syscall paths)
// so -std -p <pkg> enables runtime-only pragmas for the exact standard runtime
// package set.
var stdRuntimePkgs = map[string]bool{
	"runtime":                          true,
	"internal/runtime/atomic":          true,
	"internal/runtime/cgroup":          true,
	"internal/runtime/exithook":        true,
	"internal/runtime/gc":              true,
	"internal/runtime/gc/scan":         true,
	"internal/runtime/maps":            true,
	"internal/runtime/math":            true,
	"internal/runtime/sys":             true,
	"internal/runtime/syscall":         true,
	"internal/runtime/syscall/linux":   true,
	"internal/runtime/syscall/windows": true,
	"runtime/internal/atomic":          true,
	"runtime/internal/math":            true,
	"runtime/internal/sys":             true,
	"runtime/internal/syscall":         true,
	"internal/abi":                     true,
	"internal/bytealg":                 true,
	"internal/byteorder":               true,
	"internal/chacha8rand":             true,
	"internal/coverage/rtcov":          true,
	"internal/cpu":                     true,
	"internal/goarch":                  true,
	"internal/godebugs":                true,
	"internal/goexperiment":            true,
	"internal/goos":                    true,
	"internal/profilerecord":           true,
	"internal/strconv":                 true,
	"internal/stringslite":             true,
}

func isStdRuntimePkg(pkgPath string) bool {
	return stdRuntimePkgs[pkgPath]
}

// checkImportPaths validates -nolocalimports, absolute import paths, and
// non-canonical import paths prior to typechecking.
func checkImportPaths(fset *token.FileSet, files []*ast.File, noLocalImports bool) []Diagnostic {
	var diags []Diagnostic
	for _, af := range files {
		for _, imp := range af.Imports {
			if imp.Path == nil {
				continue
			}
			pVal, err := strconv.Unquote(imp.Path.Value)
			if err != nil || pVal == "" {
				continue
			}
			pos := fset.Position(imp.Path.Pos())
			switch {
			case noLocalImports && isRelativeImportPath(pVal):
				diags = append(diags, Diagnostic{
					File:    pos.Filename,
					Line:    pos.Line,
					Col:     pos.Column,
					Message: fmt.Sprintf("local import %q in non-local package", pVal),
				})
			case strings.HasPrefix(pVal, "/"):
				diags = append(diags, Diagnostic{
					File:    pos.Filename,
					Line:    pos.Line,
					Col:     pos.Column,
					Message: "import path cannot be absolute path",
				})
			case !isRelativeImportPath(pVal) && !strings.ContainsAny(pVal, "\\:"):
				cleaned := path.Clean(pVal)
				if cleaned != pVal && cleaned != "." && cleaned != "" {
					diags = append(diags, Diagnostic{
						File:    pos.Filename,
						Line:    pos.Line,
						Col:     pos.Column,
						Message: fmt.Sprintf("non-canonical import path %q (should be %q)", pVal, cleaned),
					})
				}
			}
		}
	}
	return diags
}

// checkCompileDirectives enforces Go cmd/compile directive constraints beyond
// go/types: misplaced compiler directives, runtime-only pragmas, //go:embed
// version & import "embed", //go:noescape on bodyless funcs only, and
// //go:uintptrkeepalive requiring //go:nosplit on bodied funcs not marked
// //go:uintptrescapes.
func checkCompileDirectives(
	fset *token.FileSet,
	files []*ast.File,
	fileSrcs [][]byte,
	dirs []*directive.FileDirectives,
	lang string,
	scope directive.PackageScope,
	fieldtrack bool,
) []Diagnostic {
	var diags []Diagnostic
	embedTooOld := langBefore(lang, 16)

	for i, af := range files {
		if af == nil {
			continue
		}
		var src []byte
		if i < len(fileSrcs) {
			src = fileSrcs[i]
		}
		diags = append(diags, checkFileGoPragmaPlacement(fset, af, src, scope, fieldtrack)...)

		var fd *directive.FileDirectives
		if i < len(dirs) {
			fd = dirs[i]
		}
		if fd == nil {
			continue
		}
		hasEmbedImport := fileImportsPath(af, "embed")

		for _, d := range fd.All() {
			switch d.Kind {
			case directive.KindGoEmbed:
				pos := fset.Position(d.Pos)
				if embedTooOld {
					diags = append(diags, Diagnostic{
						File:    pos.Filename,
						Line:    pos.Line,
						Col:     pos.Column,
						Message: "go:embed requires go1.16 or later",
					})
				} else if !hasEmbedImport {
					diags = append(diags, Diagnostic{
						File:    pos.Filename,
						Line:    pos.Line,
						Col:     pos.Column,
						Message: `go:embed only allowed in Go files that import "embed"`,
					})
				}
			case directive.KindGoNoEscape:
				if fn, ok := d.Target.(*ast.FuncDecl); ok && fn.Body != nil {
					pos := fset.Position(fn.Pos())
					diags = append(diags, Diagnostic{
						File:    pos.Filename,
						Line:    pos.Line,
						Col:     pos.Column,
						Message: "can only use //go:noescape with external func implementations",
					})
				}
			case directive.KindGoUintptrKeepAlive:
				fn, ok := d.Target.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				hasNoSplit := false
				hasUintptrEscapes := false
				for _, nd := range fd.ForNode(fn) {
					switch nd.Kind {
					case directive.KindGoNoSplit:
						hasNoSplit = true
					case directive.KindGoUintptrEscapes:
						hasUintptrEscapes = true
					}
				}
				if !hasNoSplit && !hasUintptrEscapes {
					pos := fset.Position(fn.Pos())
					diags = append(diags, Diagnostic{
						File:    pos.Filename,
						Line:    pos.Line,
						Col:     pos.Column,
						Message: "go:uintptrkeepalive requires go:nosplit",
					})
				}
			}
		}
	}
	return diags
}

func checkFileGoPragmaPlacement(
	fset *token.FileSet,
	af *ast.File,
	src []byte,
	scope directive.PackageScope,
	fieldtrack bool,
) []Diagnostic {
	if fset == nil || af == nil {
		return nil
	}
	tf := fset.File(af.Pos())
	var diags []Diagnostic
	emit := func(pos token.Pos, msg string) {
		p := fset.Position(pos)
		diags = append(diags, Diagnostic{
			File:    p.Filename,
			Line:    p.Line,
			Col:     p.Column,
			Message: msg,
		})
	}

	for _, cg := range af.Comments {
		for _, c := range cg.List {
			name, ok := directive.ParseGoCommentDirective(c.Text)
			if !ok {
				continue
			}
			if name == "build" {
				if c.Pos() > af.Package {
					emit(c.Pos(), "misplaced compiler directive")
				}
				continue
			}
			if !directive.IsGoFuncPragma(name, fieldtrack) {
				continue
			}
			// Must be on a line by itself (only leading whitespace).
			if tf != nil && len(src) > 0 && !isBlankBeforeOnLine(src, tf.Offset(c.Pos())) {
				emit(c.Pos(), "misplaced compiler directive")
				continue
			}
			// Must appear after package clause, outside any declaration body,
			// and precede a top-level function declaration.
			if c.Pos() < af.Package || !precedesTopLevelFunc(af, c.Pos()) {
				emit(c.Pos(), "misplaced compiler directive")
				continue
			}
			if directive.IsRuntimeOnlyGoPragma(name) && scope != directive.ScopeRuntime {
				emit(c.Pos(), fmt.Sprintf("//go:%s only allowed in runtime", name))
			}
		}
	}
	return diags
}

func precedesTopLevelFunc(af *ast.File, pos token.Pos) bool {
	for _, decl := range af.Decls {
		if pos >= decl.Pos() && pos <= decl.End() {
			return false
		}
		if decl.Pos() > pos {
			_, isFunc := decl.(*ast.FuncDecl)
			return isFunc
		}
	}
	return false
}

func fileImportsPath(f *ast.File, target string) bool {
	if f == nil {
		return false
	}
	for _, imp := range f.Imports {
		if imp.Path == nil {
			continue
		}
		if p, err := strconv.Unquote(imp.Path.Value); err == nil && p == target {
			return true
		}
	}
	return false
}

func langBefore(lang string, minorCutoff int) bool {
	minor, ok := parseGoMinorVersion(lang)
	return ok && minor < minorCutoff
}

func parseGoMinorVersion(v string) (int, bool) {
	s := strings.TrimSpace(v)
	s = strings.TrimPrefix(s, "go")
	if s == "" {
		return 0, false
	}
	majorStr, rest, ok := strings.Cut(s, ".")
	if !ok {
		return 0, false
	}
	major, err := strconv.Atoi(majorStr)
	if err != nil || major != 1 {
		return 0, false
	}
	minorStr, _, _ := strings.Cut(rest, ".")
	minor, err := strconv.Atoi(minorStr)
	if err != nil {
		return 0, false
	}
	return minor, true
}

func annotateLangVersionDiagnostic(
	msg string,
	filePath string,
	explicitLang string,
	fileBuildVer map[string]string,
) string {
	if !strings.Contains(msg, "requires go1.") ||
		strings.Contains(msg, "(-lang was set") ||
		strings.Contains(msg, "file declares //go:build") {
		return msg
	}
	if fv := fileBuildVer[filePath]; fv != "" {
		return fmt.Sprintf("%s (file declares //go:build %s)", msg, fv)
	}
	if explicitLang != "" {
		norm := explicitLang
		if !strings.HasPrefix(norm, "go") {
			norm = "go" + norm
		}
		return fmt.Sprintf("%s (-lang was set to %s; check go.mod)", msg, norm)
	}
	return msg
}

func collectFileBuildVersions(fset *token.FileSet, files []*ast.File, info *gotypes.Info, defaultVer string) map[string]string {
	out := make(map[string]string)
	if info == nil {
		return out
	}
	for _, af := range files {
		if af == nil {
			continue
		}
		fv := info.FileVersions[af]
		if fv == "" {
			continue
		}
		explicitBV := explicitFileBuildGoVersion(af)
		if fv == defaultVer && explicitBV != fv {
			continue
		}
		if tf := fset.File(af.Pos()); tf != nil {
			out[tf.Name()] = fv
		}
	}
	return out
}

func explicitFileBuildGoVersion(af *ast.File) string {
	if af == nil {
		return ""
	}
	for _, cg := range af.Comments {
		if cg.Pos() >= af.Package {
			break
		}
		for _, c := range cg.List {
			if constraint.IsGoBuild(c.Text) {
				if expr, err := constraint.Parse(c.Text); err == nil {
					if v := constraint.GoVersion(expr); v != "" {
						return v
					}
				}
			}
		}
	}
	return ""
}
