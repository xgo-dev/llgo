package dag

import (
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/directive"
)

const (
	goMaxChanElemBytes = 1 << 16 // Go runtime channel element limit (64 KiB)
)

// checkImportPaths validates -nolocalimports, absolute import paths, and
// non-canonical import paths prior to typechecking.
func checkImportPaths(fset *token.FileSet, files []*ast.File, noLocalImports bool) []ToolCompileDiagnostic {
	var diags []ToolCompileDiagnostic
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
				diags = append(diags, ToolCompileDiagnostic{
					File:    pos.Filename,
					Line:    pos.Line,
					Col:     pos.Column,
					Message: fmt.Sprintf("local import %q in non-local package", pVal),
				})
			case strings.HasPrefix(pVal, "/") || filepath.IsAbs(pVal):
				diags = append(diags, ToolCompileDiagnostic{
					File:    pos.Filename,
					Line:    pos.Line,
					Col:     pos.Column,
					Message: "import path cannot be absolute path",
				})
			case !isRelativeImportPath(pVal) && !strings.ContainsAny(pVal, "\\"):
				cleaned := path.Clean(pVal)
				if cleaned != pVal && cleaned != "." && cleaned != "" {
					diags = append(diags, ToolCompileDiagnostic{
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
// go/types (//go:embed version & import "embed", //go:noescape on bodyless
// funcs only, and //go:uintptrkeepalive requiring //go:nosplit).
func checkCompileDirectives(
	fset *token.FileSet,
	files []*ast.File,
	dirs []*directive.FileDirectives,
	lang string,
) []ToolCompileDiagnostic {
	var diags []ToolCompileDiagnostic
	embedTooOld := langBefore(lang, 16)

	for i, af := range files {
		var fd *directive.FileDirectives
		if i < len(dirs) {
			fd = dirs[i]
		}
		hasEmbedImport := fileImportsPath(af, "embed")

		if fd != nil {
			for _, d := range fd.All() {
				switch d.Kind {
				case directive.KindGoEmbed:
					pos := fset.Position(d.Pos)
					if embedTooOld {
						diags = append(diags, ToolCompileDiagnostic{
							File:    pos.Filename,
							Line:    pos.Line,
							Col:     pos.Column,
							Message: "go:embed requires go1.16 or later",
						})
					} else if !hasEmbedImport {
						diags = append(diags, ToolCompileDiagnostic{
							File:    pos.Filename,
							Line:    pos.Line,
							Col:     pos.Column,
							Message: `go:embed only allowed in Go files that import "embed"`,
						})
					}
				case directive.KindGoNoEscape:
					if fn, ok := d.Target.(*ast.FuncDecl); ok && fn.Body != nil {
						pos := fset.Position(fn.Pos())
						diags = append(diags, ToolCompileDiagnostic{
							File:    pos.Filename,
							Line:    pos.Line,
							Col:     pos.Column,
							Message: "can only use //go:noescape with external func implementations",
						})
					}
				}
			}
		}

		for _, decl := range af.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Doc == nil {
				continue
			}
			hasKeepAlive := false
			hasNoSplit := false
			for _, c := range fn.Doc.List {
				switch strings.TrimSpace(c.Text) {
				case "//go:uintptrkeepalive":
					hasKeepAlive = true
				case "//go:nosplit":
					hasNoSplit = true
				}
			}
			if hasKeepAlive && !hasNoSplit {
				pos := fset.Position(fn.Pos())
				diags = append(diags, ToolCompileDiagnostic{
					File:    pos.Filename,
					Line:    pos.Line,
					Col:     pos.Column,
					Message: "go:uintptrkeepalive requires go:nosplit",
				})
			}
		}
	}
	return diags
}

// checkCompileTypeLimits enforces Go compile-time channel element size (< 64 KiB)
// and array address-space size bounds across declarations and make(chan ...) calls.
func checkCompileTypeLimits(
	fset *token.FileSet,
	files []*ast.File,
	info *gotypes.Info,
	sizes gotypes.Sizes,
	ptrSize int64,
) []ToolCompileDiagnostic {
	if info == nil || sizes == nil {
		return nil
	}
	maxAddrBytes := int64(1) << 48
	if ptrSize <= 4 {
		maxAddrBytes = (int64(1) << 31) - 1
	}

	var diags []ToolCompileDiagnostic
	reported := make(map[token.Pos]bool)
	emit := func(pos token.Pos, msg string) {
		if !pos.IsValid() || reported[pos] {
			return
		}
		reported[pos] = true
		p := fset.Position(pos)
		diags = append(diags, ToolCompileDiagnostic{
			File:    p.Filename,
			Line:    p.Line,
			Col:     p.Column,
			Message: msg,
		})
	}

	checkType := func(pos token.Pos, t gotypes.Type) {
		if t == nil {
			return
		}
		switch u := gotypes.Unalias(t).Underlying().(type) {
		case *gotypes.Chan:
			if elemSz, ok := safeTypeSize(sizes, u.Elem(), maxAddrBytes); !ok || elemSz >= goMaxChanElemBytes {
				emit(pos, "channel element type too large")
			}
		case *gotypes.Array:
			if _, ok := safeTypeSize(sizes, u, maxAddrBytes); !ok {
				emit(pos, "type larger than address space")
			}
		}
	}

	for _, af := range files {
		ast.Inspect(af, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.ValueSpec:
				for _, name := range x.Names {
					if obj := info.Defs[name]; obj != nil {
						checkType(x.Pos(), obj.Type())
					}
				}
			case *ast.TypeSpec:
				if obj := info.Defs[x.Name]; obj != nil {
					checkType(x.Pos(), obj.Type())
				}
			case *ast.ChanType:
				if tv, ok := info.Types[x]; ok && tv.Type != nil {
					checkType(x.Pos(), tv.Type)
				}
			case *ast.ArrayType:
				if x.Len != nil {
					if tv, ok := info.Types[x]; ok && tv.Type != nil {
						checkType(x.Pos(), tv.Type)
					}
				}
			}
			return true
		})
	}
	return diags
}

func safeTypeSize(sizes gotypes.Sizes, t gotypes.Type, maxBytes int64) (int64, bool) {
	if t == nil {
		return 0, true
	}
	switch u := gotypes.Unalias(t).Underlying().(type) {
	case *gotypes.Array:
		n := u.Len()
		if n <= 0 {
			return 0, true
		}
		elemSz, ok := safeTypeSize(sizes, u.Elem(), maxBytes)
		if !ok {
			return 0, false
		}
		if elemSz > 0 && n > maxBytes/elemSz {
			return 0, false
		}
		return n * elemSz, true
	case *gotypes.Struct:
		for i := range u.NumFields() {
			if _, ok := safeTypeSize(sizes, u.Field(i).Type(), maxBytes); !ok {
				return 0, false
			}
		}
		sz := sizes.Sizeof(u)
		if sz < 0 || sz > maxBytes {
			return 0, false
		}
		return sz, true
	default:
		sz := sizes.Sizeof(t)
		if sz < 0 || sz > maxBytes {
			return 0, false
		}
		return sz, true
	}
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
		if fv == "" || fv == defaultVer {
			continue
		}
		if tf := fset.File(af.Pos()); tf != nil {
			out[tf.Name()] = fv
		}
	}
	return out
}
