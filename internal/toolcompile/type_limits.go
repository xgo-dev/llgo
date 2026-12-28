package toolcompile

import (
	"go/ast"
	"go/token"
	gotypes "go/types"
	"strings"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

const (
	goMaxChanElemBytes   = 1 << 16 // Go runtime channel element limit (64 KiB)
	goMaxMapKeyElemBytes = 1 << 31 // Go compiler map key/element limit (2 GiB)
)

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

type typeSizeOutcome struct {
	size int64
	ok   bool
}

// checkCompileTypeLimits enforces Go compile-time channel element size (< 64 KiB),
// map key/element size (< 2 GiB), and architecture-specific MaxWidth array/type
// bounds across reachable non-generic code and reachable concrete generic
// instantiations (including nested component types and generic function bodies).
func checkCompileTypeLimits(
	fset *token.FileSet,
	files []*ast.File,
	tpkg *types.Package,
	info *gotypes.Info,
	sizes gotypes.Sizes,
	spec *target.Spec,
	fallbackImp gotypes.Importer,
) []Diagnostic {
	if info == nil || sizes == nil {
		return nil
	}
	maxWidth := archMaxWidth(spec)
	memo := make(map[gotypes.Type]typeSizeOutcome)

	var diags []Diagnostic
	reportedMsg := make(map[string]bool)
	emit := func(pos token.Pos, msg string) {
		if !pos.IsValid() {
			return
		}
		p := fset.Position(pos)
		mk := parseDiagnosticKey(p.Filename, p.Line, msg)
		if reportedMsg[mk] {
			return
		}
		reportedMsg[mk] = true
		diags = append(diags, Diagnostic{
			File:    p.Filename,
			Line:    p.Line,
			Col:     p.Column,
			Message: msg,
		})
	}

	checkLeaf := func(pos token.Pos, u gotypes.Type) {
		switch x := u.(type) {
		case *gotypes.Chan:
			res := memoTypeSize(sizes, x.Elem(), maxWidth, memo)
			if !res.ok || res.size >= goMaxChanElemBytes {
				emit(pos, "channel element type too large")
			}
		case *gotypes.Map:
			if res := memoTypeSize(sizes, x.Elem(), maxWidth, memo); !res.ok || res.size >= goMaxMapKeyElemBytes {
				emit(pos, "map element type too large")
			}
			if res := memoTypeSize(sizes, x.Key(), maxWidth, memo); !res.ok || res.size >= goMaxMapKeyElemBytes {
				emit(pos, "map key type too large")
			}
		case *gotypes.Array:
			if res := memoTypeSize(sizes, x, maxWidth, memo); !res.ok {
				emit(pos, "type larger than address space")
			}
		}
	}

	var walker *genericReachWalker
	checkShallow := func(pos token.Pos, t gotypes.Type, subst map[*gotypes.TypeParam]gotypes.Type) {
		if t == nil {
			return
		}
		t = substituteType(walker.ctxt, t, subst, nil)
		if t == nil || containsTypeParam(t, nil) {
			return
		}
		checkLeaf(pos, gotypes.Unalias(t).Underlying())
	}

	var checkDeep func(pos token.Pos, t gotypes.Type, visited map[gotypes.Type]bool)
	checkDeep = func(pos token.Pos, t gotypes.Type, visited map[gotypes.Type]bool) {
		if t == nil || containsTypeParam(t, nil) {
			return
		}
		u := gotypes.Unalias(t)
		if visited[u] {
			return
		}
		visited[u] = true
		checkLeaf(pos, u)
		switch x := u.(type) {
		case *gotypes.Named:
			if x.TypeArgs() != nil && x.TypeArgs().Len() > 0 {
				checkDeep(pos, x.Underlying(), visited)
				for i := range x.NumMethods() {
					checkDeep(pos, x.Method(i).Type(), visited)
				}
			}
		case *gotypes.Pointer:
			checkDeep(pos, x.Elem(), visited)
		case *gotypes.Slice:
			checkDeep(pos, x.Elem(), visited)
		case *gotypes.Array:
			checkDeep(pos, x.Elem(), visited)
		case *gotypes.Chan:
			checkDeep(pos, x.Elem(), visited)
		case *gotypes.Map:
			checkDeep(pos, x.Key(), visited)
			checkDeep(pos, x.Elem(), visited)
		case *gotypes.Struct:
			for i := range x.NumFields() {
				checkDeep(pos, x.Field(i).Type(), visited)
			}
		case *gotypes.Signature:
			checkDeep(pos, x.Params(), visited)
			checkDeep(pos, x.Results(), visited)
		case *gotypes.Tuple:
			for i := range x.Len() {
				checkDeep(pos, x.At(i).Type(), visited)
			}
		case *gotypes.Interface:
			for i := range x.NumMethods() {
				checkDeep(pos, x.Method(i).Type(), visited)
			}
			for i := range x.NumEmbeddeds() {
				checkDeep(pos, x.EmbeddedType(i), visited)
			}
		case *gotypes.Union:
			for i := range x.Len() {
				checkDeep(pos, x.Term(i).Type(), visited)
			}
		}
	}

	pkgMayContainLimits := func(gp *types.GenericPackage) bool {
		if gp == nil {
			return false
		}
		for _, gf := range gp.Files {
			if strings.Contains(gf.Source, "chan") || strings.Contains(gf.Source, "map[") {
				return true
			}
		}
		return false
	}

	walker = makeGenericReachWalker(fset, files, tpkg, info, fallbackImp, pkgMayContainLimits,
		func(n ast.Node, curInfo *gotypes.Info, subst map[*gotypes.TypeParam]gotypes.Type, reportPos token.Pos, isLocal bool) {
			switch x := n.(type) {
			case *ast.ValueSpec:
				for _, name := range x.Names {
					if obj := curInfo.Defs[name]; obj != nil {
						checkShallow(reportPos, obj.Type(), subst)
					}
				}
			case *ast.TypeSpec:
				if obj := curInfo.Defs[x.Name]; obj != nil {
					checkShallow(reportPos, obj.Type(), subst)
				}
			case *ast.Field:
				if x.Type != nil {
					if tv, ok := curInfo.Types[x.Type]; ok && tv.Type != nil {
						pos := reportPos
						if isLocal {
							pos = x.Type.Pos()
						}
						checkShallow(pos, tv.Type, subst)
					}
				}
			case *ast.ChanType:
				if tv, ok := curInfo.Types[x]; ok && tv.Type != nil {
					checkShallow(reportPos, tv.Type, subst)
				}
			case *ast.MapType:
				if tv, ok := curInfo.Types[x]; ok && tv.Type != nil {
					checkShallow(reportPos, tv.Type, subst)
				}
			case *ast.ArrayType:
				if x.Len != nil {
					if tv, ok := curInfo.Types[x]; ok && tv.Type != nil {
						checkShallow(reportPos, tv.Type, subst)
					}
				}
			case *ast.Ident:
				if inst, ok := curInfo.Instances[x]; ok && inst.Type != nil {
					sub := substituteType(walker.ctxt, inst.Type, subst, nil)
					checkDeep(reportPos, sub, make(map[gotypes.Type]bool))
				}
			}
		},
	)
	walker.run()
	return diags
}

func containsTypeParam(t gotypes.Type, seen map[gotypes.Type]bool) bool {
	if t == nil || seen[t] {
		return false
	}
	switch t.(type) {
	case *gotypes.Basic:
		return false
	case *gotypes.TypeParam:
		return true
	}
	if seen == nil {
		seen = make(map[gotypes.Type]bool)
	}
	seen[t] = true
	switch u := t.(type) {
	case *gotypes.Alias:
		if u.TypeParams() != nil && u.TypeParams().Len() > 0 && (u.TypeArgs() == nil || u.TypeArgs().Len() == 0) {
			return true
		}
		return containsTypeParam(gotypes.Unalias(u), seen)
	case *gotypes.Named:
		if u.TypeParams() != nil && u.TypeParams().Len() > 0 && (u.TypeArgs() == nil || u.TypeArgs().Len() == 0) {
			return true
		}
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
	case *gotypes.Signature:
		return containsTypeParam(u.Params(), seen) || containsTypeParam(u.Results(), seen)
	case *gotypes.Tuple:
		for i := range u.Len() {
			if containsTypeParam(u.At(i).Type(), seen) {
				return true
			}
		}
	case *gotypes.Interface:
		for i := range u.NumMethods() {
			if containsTypeParam(u.Method(i).Type(), seen) {
				return true
			}
		}
		for i := range u.NumEmbeddeds() {
			if containsTypeParam(u.EmbeddedType(i), seen) {
				return true
			}
		}
	case *gotypes.Union:
		for i := range u.Len() {
			if containsTypeParam(u.Term(i).Type(), seen) {
				return true
			}
		}
	}
	return false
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
