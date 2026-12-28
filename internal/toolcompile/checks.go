package toolcompile

import (
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/token"
	gotypes "go/types"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

const (
	goMaxChanElemBytes   = 1 << 16 // Go runtime channel element limit (64 KiB)
	goMaxMapKeyElemBytes = 1 << 31 // Go compiler map key/element limit (2 GiB)
)

// stdRuntimePkgs matches Go cmd/internal/objabi.LookupPkgSpecial(pkg).Runtime
// (plus Go 1.22-1.26 runtime/internal/* paths) so -std -p <pkg> enables
// runtime-only pragmas for the exact standard runtime package set.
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

// archMaxWidth returns Go cmd/compile's MaxWidth for spec's target architecture:
//   - mips / mipsle: (1 << 31) - 1
//   - other 32-bit non-wasm targets (386, arm, ...): (1 << 32) - 1
//   - 64-bit targets and wasm: 1 << 50
func archMaxWidth(spec *target.Spec) int64 {
	if spec != nil {
		switch spec.GOARCH {
		case "mips", "mipsle":
			return (1 << 31) - 1
		case "386", "arm":
			return (1 << 32) - 1
		case "wasm", "amd64", "arm64", "loong64", "mips64", "mips64le", "ppc64", "ppc64le", "riscv64", "s390x":
			return 1 << 50
		}
		if spec.PtrSize() > 0 && spec.PtrSize() <= 4 {
			return (1 << 32) - 1
		}
	}
	return 1 << 50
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
			if !strings.HasPrefix(c.Text, "//go:") {
				continue
			}
			body := strings.TrimPrefix(c.Text, "//go:")
			if body == "" || body[0] == ' ' || body[0] == '\t' {
				continue
			}
			fields := strings.Fields(body)
			if len(fields) == 0 {
				continue
			}
			name := fields[0]
			if name == "build" {
				if c.Pos() > af.Package {
					emit(c.Pos(), "misplaced compiler directive")
				}
				continue
			}
			if !isGoFuncPragma(name, fieldtrack) {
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
			if isRuntimeOnlyGoPragma(name) && scope != directive.ScopeRuntime {
				emit(c.Pos(), fmt.Sprintf("//go:%s only allowed in runtime", name))
			}
		}
	}
	return diags
}

func isGoFuncPragma(name string, fieldtrack bool) bool {
	switch name {
	case "nointerface":
		return fieldtrack
	case "noinline", "noescape", "nosplit", "norace",
		"nowritebarrier", "nowritebarrierrec", "yeswritebarrierrec",
		"systemstack", "uintptrescapes", "uintptrkeepalive":
		return true
	}
	return false
}

func isRuntimeOnlyGoPragma(name string) bool {
	switch name {
	case "nowritebarrier", "nowritebarrierrec", "yeswritebarrierrec", "systemstack":
		return true
	}
	return false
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

type typeSizeOutcome struct {
	size int64
	ok   bool
}

// checkCompileTypeLimits enforces Go compile-time channel element size (< 64 KiB)
// and architecture-specific MaxWidth array/type bounds across declarations and
// channel/array expressions.
func checkCompileTypeLimits(
	fset *token.FileSet,
	files []*ast.File,
	info *gotypes.Info,
	sizes gotypes.Sizes,
	spec *target.Spec,
) []Diagnostic {
	if info == nil || sizes == nil {
		return nil
	}
	maxWidth := archMaxWidth(spec)
	memo := make(map[gotypes.Type]typeSizeOutcome)

	var diags []Diagnostic
	reported := make(map[token.Pos]bool)
	reportedMsg := make(map[string]bool)
	emit := func(pos token.Pos, msg string) {
		if !pos.IsValid() || reported[pos] {
			return
		}
		p := fset.Position(pos)
		mk := parseDiagnosticKey(p.Filename, p.Line, msg)
		if reportedMsg[mk] {
			return
		}
		reported[pos] = true
		reportedMsg[mk] = true
		diags = append(diags, Diagnostic{
			File:    p.Filename,
			Line:    p.Line,
			Col:     p.Column,
			Message: msg,
		})
	}

	checkType := func(pos token.Pos, t gotypes.Type) {
		if t == nil || containsTypeParam(t, nil) {
			return
		}
		switch u := gotypes.Unalias(t).Underlying().(type) {
		case *gotypes.Chan:
			res := memoTypeSize(sizes, u.Elem(), maxWidth, memo)
			if !res.ok || res.size >= goMaxChanElemBytes {
				emit(pos, "channel element type too large")
			}
		case *gotypes.Map:
			if res := memoTypeSize(sizes, u.Elem(), maxWidth, memo); !res.ok || res.size >= goMaxMapKeyElemBytes {
				emit(pos, "map element type too large")
			}
			if res := memoTypeSize(sizes, u.Key(), maxWidth, memo); !res.ok || res.size >= goMaxMapKeyElemBytes {
				emit(pos, "map key type too large")
			}
		case *gotypes.Array:
			if res := memoTypeSize(sizes, u, maxWidth, memo); !res.ok {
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
			case *ast.Field:
				if x.Type != nil {
					if tv, ok := info.Types[x.Type]; ok && tv.Type != nil {
						checkType(x.Type.Pos(), tv.Type)
					}
				}
			case *ast.ChanType:
				if tv, ok := info.Types[x]; ok && tv.Type != nil {
					checkType(x.Pos(), tv.Type)
				}
			case *ast.MapType:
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
	if len(info.Instances) > 0 {
		type instItem struct {
			pos token.Pos
			typ gotypes.Type
		}
		items := make([]instItem, 0, len(info.Instances))
		for id, inst := range info.Instances {
			if id != nil && inst.Type != nil {
				items = append(items, instItem{pos: id.Pos(), typ: inst.Type})
			}
		}
		slices.SortFunc(items, func(a, b instItem) int {
			if a.pos < b.pos {
				return -1
			}
			if a.pos > b.pos {
				return 1
			}
			return 0
		})
		for _, item := range items {
			checkType(item.pos, item.typ)
		}
	}
	return diags
}

func containsTypeParam(t gotypes.Type, seen map[gotypes.Type]bool) bool {
	if t == nil {
		return false
	}
	if seen != nil && seen[t] {
		return false
	}
	switch u := t.(type) {
	case *gotypes.TypeParam:
		return true
	case *gotypes.Alias:
		if u.TypeParams() != nil && u.TypeParams().Len() > 0 && (u.TypeArgs() == nil || u.TypeArgs().Len() == 0) {
			return true
		}
		if seen == nil {
			seen = make(map[gotypes.Type]bool)
		}
		seen[t] = true
		return containsTypeParam(gotypes.Unalias(u), seen)
	case *gotypes.Named:
		if u.TypeParams() != nil && u.TypeParams().Len() > 0 && (u.TypeArgs() == nil || u.TypeArgs().Len() == 0) {
			return true
		}
		if seen == nil {
			seen = make(map[gotypes.Type]bool)
		}
		seen[t] = true
		if ta := u.TypeArgs(); ta != nil {
			for i := range ta.Len() {
				if containsTypeParam(ta.At(i), seen) {
					return true
				}
			}
		}
		return containsTypeParam(u.Underlying(), seen)
	case *gotypes.Pointer:
		return containsTypeParam(u.Elem(), seen)
	case *gotypes.Slice:
		return containsTypeParam(u.Elem(), seen)
	case *gotypes.Array:
		return containsTypeParam(u.Elem(), seen)
	case *gotypes.Chan:
		return containsTypeParam(u.Elem(), seen)
	case *gotypes.Map:
		return containsTypeParam(u.Key(), seen) || containsTypeParam(u.Elem(), seen)
	case *gotypes.Struct:
		for i := range u.NumFields() {
			if containsTypeParam(u.Field(i).Type(), seen) {
				return true
			}
		}
		return false
	case *gotypes.Signature:
		return containsTypeParam(u.Params(), seen) || containsTypeParam(u.Results(), seen)
	case *gotypes.Tuple:
		for i := range u.Len() {
			if containsTypeParam(u.At(i).Type(), seen) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// memoTypeSize computes t's byte width using sizes.Sizeof directly (which is
// memoized and overflow-checked by *types.targetSizes) with a memoized
// fallback for overflow/boundary verification matching gc's MaxWidth arithmetic.
func memoTypeSize(
	sizes gotypes.Sizes,
	t gotypes.Type,
	maxWidth int64,
	memo map[gotypes.Type]typeSizeOutcome,
) typeSizeOutcome {
	if t == nil {
		return typeSizeOutcome{size: 0, ok: true}
	}
	if cached, ok := memo[t]; ok {
		return cached
	}
	// Mark in-progress to guard against pathological cyclic inputs.
	memo[t] = typeSizeOutcome{size: 0, ok: true}

	sz := sizes.Sizeof(t)
	if sz < 0 {
		out := typeSizeOutcome{size: -1, ok: false}
		memo[t] = out
		return out
	}

	switch u := gotypes.Unalias(t).Underlying().(type) {
	case *gotypes.Array:
		n := u.Len()
		if n <= 0 {
			out := typeSizeOutcome{size: 0, ok: true}
			memo[t] = out
			return out
		}
		elemRes := memoTypeSize(sizes, u.Elem(), maxWidth, memo)
		if !elemRes.ok {
			out := typeSizeOutcome{size: -1, ok: false}
			memo[t] = out
			return out
		}
		if elemRes.size > 0 && uint64(n) > (uint64(maxWidth)-1)/uint64(elemRes.size) {
			out := typeSizeOutcome{size: -1, ok: false}
			memo[t] = out
			return out
		}
		out := typeSizeOutcome{size: sz, ok: uint64(sz) < uint64(maxWidth)}
		memo[t] = out
		return out

	default:
		out := typeSizeOutcome{size: sz, ok: uint64(sz) < uint64(maxWidth)}
		memo[t] = out
		return out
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
