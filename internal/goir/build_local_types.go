package goir

import (
	"go/token"
	gotypes "go/types"
	"strconv"
	"strings"
)

func embeddedFieldMatchesTypeName(f *gotypes.Var) bool {
	ft := gotypes.Unalias(f.Type())
	if ptr, ok := ft.(*gotypes.Pointer); ok {
		ft = gotypes.Unalias(ptr.Elem())
	}
	named, ok := ft.(*gotypes.Named)
	if !ok || named.Obj() == nil || named.Obj().Name() != f.Name() {
		return false
	}
	if token.IsExported(f.Name()) {
		return true
	}
	return named.Obj().Pkg() != nil && f.Pkg() != nil && named.Obj().Pkg().Path() == f.Pkg().Path()
}

const localTypeVargenSep = "\u00b7"

type localSubstKey struct {
	obj         *gotypes.TypeName
	substKey    string
	explicitKey string
}

// splitLocalVargenSuffix splits a trailing middle-dot numeric suffix
// ("\u00b7<digits>") outside generic "[...]" brackets.
func splitLocalVargenSuffix(s string) (base, suffix string) {
	idx := strings.LastIndex(s, localTypeVargenSep)
	if idx <= 0 {
		return s, ""
	}
	rest := s[idx+len(localTypeVargenSep):]
	if len(rest) == 0 || strings.IndexByte(rest, ']') >= 0 {
		return s, ""
	}
	for i := range len(rest) {
		if rest[i] < '0' || rest[i] > '9' {
			return s, ""
		}
	}
	return s[:idx], s[idx:]
}

// formatLocalTypeName formats a function-scoped defined type's canonical name
// following Go's unified IR naming convention:
//
//	<pkgPath>.<Name>[<implicitArgs>;<explicitArgs>]\u00b7<gen>
func formatLocalTypeName(pkgPath, name string, implicitArgs, explicitArgs []string, gen int) string {
	var sb strings.Builder
	if pkgPath != "" {
		sb.WriteString(pkgPath)
		sb.WriteByte('.')
	}
	sb.WriteString(name)
	if len(implicitArgs) > 0 || len(explicitArgs) > 0 {
		sb.WriteByte('[')
		for i, a := range implicitArgs {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(a)
		}
		if len(implicitArgs) > 0 && len(explicitArgs) > 0 {
			sb.WriteByte(';')
		}
		for i, a := range explicitArgs {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(a)
		}
		sb.WriteByte(']')
	}
	if gen > 0 {
		sb.WriteString(localTypeVargenSep)
		sb.WriteString(strconv.Itoa(gen))
	}
	return sb.String()
}

func isTypeNameInScope(obj *gotypes.TypeName, scope *gotypes.Scope) bool {
	if obj == nil || scope == nil {
		return false
	}
	for sc := obj.Parent(); sc != nil; sc = sc.Parent() {
		if sc == scope {
			return true
		}
	}
	return false
}

func defaultPkgShortName(pkgPath string) string {
	if pkgPath == "" {
		return ""
	}
	slash := strings.LastIndexByte(pkgPath, '/')
	base := pkgPath
	if slash >= 0 {
		base = pkgPath[slash+1:]
		if isMajorVersionSeg(base) && slash > 0 {
			parent := pkgPath[:slash]
			if pslash := strings.LastIndexByte(parent, '/'); pslash >= 0 {
				base = parent[pslash+1:]
			} else {
				base = parent
			}
		}
	}
	if dot := strings.LastIndexByte(base, '.'); dot > 0 && isMajorVersionSeg(base[dot+1:]) {
		base = base[:dot]
	}
	return base
}

func isMajorVersionSeg(s string) bool {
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

func (fl *funcLowerer) enclosingImplicitArgNames() []string {
	if len(fl.instTypeArgs) == 0 {
		return nil
	}
	if len(fl.instTypeArgNames) == len(fl.instTypeArgs) {
		return fl.instTypeArgNames
	}
	names := make([]string, len(fl.instTypeArgs))
	for i, ta := range fl.instTypeArgs {
		names[i] = canonicalTypeName(ta, fl.b.localNamedScope)
	}
	fl.instTypeArgNames = names
	return names
}

func (fl *funcLowerer) substLocalNamed(x *gotypes.Named, explicitArgs []gotypes.Type, seen map[gotypes.Type]gotypes.Type) *gotypes.Named {
	origObj := x.Obj()
	if origObj == nil {
		return x
	}
	var explicitNames []string
	var explicitKey string
	if len(explicitArgs) > 0 {
		explicitNames = make([]string, len(explicitArgs))
		for i, arg := range explicitArgs {
			explicitNames[i] = canonicalTypeName(arg, fl.b.localNamedScope)
		}
		explicitKey = strings.Join(explicitNames, ",")
	}
	k := localSubstKey{obj: origObj, substKey: fl.getSubstKey(), explicitKey: explicitKey}
	if prev, ok := fl.b.localSubstNamed[k]; ok {
		return prev
	}
	newTN := gotypes.NewTypeName(origObj.Pos(), origObj.Pkg(), origObj.Name(), nil)
	nn := gotypes.NewNamed(newTN, nil, nil)
	pkgPath := fl.b.pkg.PkgPath()
	if origObj.Pkg() != nil && origObj.Pkg().Path() != "" {
		pkgPath = origObj.Pkg().Path()
	}
	gen := fl.b.localNamedGen[origObj]
	implicitNames := fl.enclosingImplicitArgNames()
	if len(implicitNames) > 0 || len(explicitNames) > 0 || gen > 0 {
		fl.b.localNamedScope[newTN] = formatLocalTypeName(pkgPath, origObj.Name(), implicitNames, explicitNames, gen)
	} else {
		fl.b.localNamedScope[newTN] = fl.sym + "." + origObj.Name()
	}
	fl.b.localSubstNamed[k] = nn
	if seen == nil {
		seen = make(map[gotypes.Type]gotypes.Type)
	}
	seen[x] = nn

	base := x
	if len(explicitArgs) > 0 {
		if inst, err := gotypes.Instantiate(nil, x.Origin(), explicitArgs, false); err == nil {
			if namedInst, ok := inst.(*gotypes.Named); ok {
				base = namedInst
			}
		}
	}
	nn.SetUnderlying(fl.substTypeSeen(base.Underlying(), seen))
	return nn
}
