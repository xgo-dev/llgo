package reflectdata

import (
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
)

func isMajorVersionSegment(s string) bool {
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

// shortPkgName derives a fallback package qualifier from a canonical import
// path by taking its last non-version segment (handling both /vN and .vN major
// version suffixes).
//
// Callers should use pkgQualifier so a package's declared go/types.Package.Name
// carried on goir.Package takes priority whenever available (for example,
// `package gotest` in `.../test/go` formats as `gotest.T` rather than `go.T`).
// shortPkgName is used only when pkgNames does not contain an entry for pkgPath.
func shortPkgName(pkgPath string) string {
	if pkgPath == "" {
		return ""
	}
	slash := strings.LastIndexByte(pkgPath, '/')
	base := pkgPath
	if slash >= 0 {
		base = pkgPath[slash+1:]
		if isMajorVersionSegment(base) && slash > 0 {
			parent := pkgPath[:slash]
			if pslash := strings.LastIndexByte(parent, '/'); pslash >= 0 {
				base = parent[pslash+1:]
			} else {
				base = parent
			}
		}
	}
	if dot := strings.LastIndexByte(base, '.'); dot > 0 && isMajorVersionSegment(base[dot+1:]) {
		base = base[:dot]
	}
	return base
}

func pkgQualifier(pkgPath string, pkgNames map[string]string) string {
	if pkgPath == "" {
		return ""
	}
	if name := pkgNames[pkgPath]; name != "" {
		return name
	}
	return shortPkgName(pkgPath)
}

func stripTrailingDigitsSuffix(name, sep string) string {
	idx := strings.LastIndex(name, sep)
	if idx <= 0 || idx+len(sep) >= len(name) {
		return name
	}
	rest := name[idx+len(sep):]
	// Only strip trailing <sep><digits> outside generic [...] brackets.
	if strings.IndexByte(rest, ']') >= 0 {
		return name
	}
	for i := range len(rest) {
		if rest[i] < '0' || rest[i] > '9' {
			return name
		}
	}
	return name[:idx]
}

func stripLocalDisambig(name string) string {
	name = stripTrailingDigitsSuffix(name, "\u00b7")
	return stripTrailingDigitsSuffix(name, "#")
}

func shortPkgNameForType(t goir.Type, pkgPath string, pkgNames map[string]string) string {
	if pkgPath == "" {
		return ""
	}
	if name := pkgNames[pkgPath]; name != "" {
		return name
	}
	if name := t.PkgShortName(pkgPath); name != "" {
		return name
	}
	return shortPkgName(pkgPath)
}

// parseNamedTypeIdentity splits a canonical goir named-type string (including
// generic instantiations, package-level types, and function/method-local types)
// into its full import pkgPath and unqualified Go type name (preserving full
// import paths inside generic [...] type arguments).
func parseNamedTypeIdentity(fullName string) (pkgPath, typeName string) {
	if fullName == "" {
		return "", ""
	}
	// Method-local type, e.g. "(*encoding/binary.Foo).Bar.Local#2".
	if strings.HasPrefix(fullName, "(") {
		depth := 0
		closeIdx := -1
		for i := range len(fullName) {
			switch fullName[i] {
			case '(', '[':
				depth++
			case ')', ']':
				depth--
				if depth == 0 && fullName[i] == ')' {
					closeIdx = i
				}
			}
			if closeIdx >= 0 {
				break
			}
		}
		if closeIdx > 1 && closeIdx+2 < len(fullName) && fullName[closeIdx+1] == '.' {
			recv := strings.TrimPrefix(fullName[1:closeIdx], "*")
			pkgPath, _ = parseNamedTypeIdentity(recv)
			rest := fullName[closeIdx+2:]
			lastDot := -1
			bDepth := 0
			for i := range len(rest) {
				switch rest[i] {
				case '[':
					bDepth++
				case ']':
					if bDepth > 0 {
						bDepth--
					}
				case '.':
					if bDepth == 0 {
						lastDot = i
					}
				}
			}
			if lastDot >= 0 && lastDot+1 < len(rest) {
				typeName = stripLocalDisambig(rest[lastDot+1:])
			} else {
				typeName = stripLocalDisambig(rest)
			}
			return pkgPath, typeName
		}
	}

	// Scan outside generic [...] brackets to locate the last '/' and '.' boundaries.
	lastSlash := -1
	bDepth := 0
	for i := range len(fullName) {
		switch fullName[i] {
		case '[':
			bDepth++
		case ']':
			if bDepth > 0 {
				bDepth--
			}
		case '/':
			if bDepth == 0 {
				lastSlash = i
			}
		}
	}
	var dots []int
	bDepth = 0
	for i := lastSlash + 1; i < len(fullName); i++ {
		switch fullName[i] {
		case '[':
			bDepth++
		case ']':
			if bDepth > 0 {
				bDepth--
			}
		case '.':
			if bDepth == 0 {
				dots = append(dots, i)
			}
		}
	}
	if len(dots) == 0 {
		return "", stripLocalDisambig(fullName)
	}
	pkgDot := dots[0]
	if len(dots) >= 2 && isMajorVersionSegment(fullName[dots[0]+1:dots[1]]) {
		pkgDot = dots[1]
	}
	pkgPath = fullName[:pkgDot]
	lastDot := dots[len(dots)-1]
	typeName = stripLocalDisambig(fullName[lastDot+1:])
	return pkgPath, typeName
}

func formatNamedTypeStr(fullName string, pkgNames map[string]string) string {
	pkgPath, typeName := parseNamedTypeIdentity(fullName)
	shortPkg := pkgQualifier(pkgPath, pkgNames)
	if shortPkg == "" {
		return typeName
	}
	return shortPkg + "." + typeName
}

func formatNamedTypeStrForType(t goir.Type, fullName string, pkgNames map[string]string) string {
	pkgPath, typeName := parseNamedTypeIdentity(fullName)
	shortPkg := shortPkgNameForType(t, pkgPath, pkgNames)
	if shortPkg == "" {
		return typeName
	}
	return shortPkg + "." + typeName
}

func formatGoFuncSigBody(params, results []goir.Type, variadic bool, pkgNames map[string]string, active map[goir.TypeID]int) string {
	var sb strings.Builder
	sb.WriteByte('(')
	for i, pt := range params {
		if i > 0 {
			sb.WriteString(", ")
		}
		if variadic && i == len(params)-1 && pt.Valid() && pt.Kind() == goir.TypeSlice && pt.Name() == "" {
			sb.WriteString("...")
			sb.WriteString(formatGoTypeString(pt.Elem(), pkgNames, active))
			continue
		}
		sb.WriteString(formatGoTypeString(pt, pkgNames, active))
	}
	sb.WriteByte(')')
	switch len(results) {
	case 0:
	case 1:
		sb.WriteByte(' ')
		sb.WriteString(formatGoTypeString(results[0], pkgNames, active))
	default:
		sb.WriteString(" (")
		for i, rt := range results {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(formatGoTypeString(rt, pkgNames, active))
		}
		sb.WriteByte(')')
	}
	return sb.String()
}

func formatGoFuncString(params, results []goir.Type, variadic bool, pkgNames map[string]string, active map[goir.TypeID]int) string {
	return "func" + formatGoFuncSigBody(params, results, variadic, pkgNames, active)
}

// formatGoTypeString produces the standard Go reflect / internal/abi.Type.Str
// Go-syntax display string for t (e.g. "*binary.Person", "[]uint8",
// "interface {}", "struct { A int }") matching cmd/compile's fmtTypeIDName.
func formatGoTypeString(t goir.Type, pkgNames map[string]string, active map[goir.TypeID]int) string {
	if !t.Valid() {
		return "invalid"
	}
	if name := t.Name(); name != "" {
		return formatNamedTypeStrForType(t, name, pkgNames)
	}
	if d, ok := active[t.ID()]; ok {
		return "@" + strconv.Itoa(d)
	}
	if active == nil {
		active = make(map[goir.TypeID]int, 4)
	}
	active[t.ID()] = len(active)
	defer delete(active, t.ID())

	switch t.Kind() {
	case goir.TypePointer:
		return "*" + formatGoTypeString(t.Elem(), pkgNames, active)
	case goir.TypeSlice:
		return "[]" + formatGoTypeString(t.Elem(), pkgNames, active)
	case goir.TypeArray:
		return "[" + strconv.FormatInt(t.ArrayLen(), 10) + "]" + formatGoTypeString(t.Elem(), pkgNames, active)
	case goir.TypeVector:
		return "vec[" + strconv.FormatInt(t.ArrayLen(), 10) + "]" + formatGoTypeString(t.Elem(), pkgNames, active)
	case goir.TypeMap:
		return "map[" + formatGoTypeString(t.Key(), pkgNames, active) + "]" + formatGoTypeString(t.Elem(), pkgNames, active)
	case goir.TypeChan:
		elem := t.Elem()
		elemStr := formatGoTypeString(elem, pkgNames, active)
		switch t.ChanDir() {
		case 1: // RecvDir
			return "<-chan " + elemStr
		case 2: // SendDir
			return "chan<- " + elemStr
		default: // BothDir
			if elem.Valid() && elem.Kind() == goir.TypeChan && elem.Name() == "" && elem.ChanDir() == 1 {
				return "chan (" + elemStr + ")"
			}
			return "chan " + elemStr
		}
	case goir.TypeStruct:
		n := t.NumFields()
		if n == 0 {
			return "struct {}"
		}
		var sb strings.Builder
		sb.WriteString("struct { ")
		for i := range n {
			if i > 0 {
				sb.WriteString("; ")
			}
			f := t.Field(i)
			if !f.Embedded {
				sb.WriteString(f.Name)
				sb.WriteByte(' ')
			}
			sb.WriteString(formatGoTypeString(t.FieldType(i), pkgNames, active))
			if f.Tag != "" {
				sb.WriteByte(' ')
				sb.WriteString(strconv.Quote(f.Tag))
			}
		}
		sb.WriteString(" }")
		return sb.String()
	case goir.TypeInterface:
		n := t.NumMethods()
		if n == 0 {
			return "interface {}"
		}
		var sb strings.Builder
		sb.WriteString("interface { ")
		for i := range n {
			if i > 0 {
				sb.WriteString("; ")
			}
			m := t.Method(i)
			if isExportedName(m.Name) || m.PkgPath == "" {
				sb.WriteString(m.Name)
			} else {
				sb.WriteString(shortPkgNameForType(t, m.PkgPath, pkgNames))
				sb.WriteByte('.')
				sb.WriteString(m.Name)
			}
			sig := t.MethodSig(i)
			if sig.Valid() && sig.Kind() == goir.TypeFunc {
				params := make([]goir.Type, sig.NumParams())
				for pi := range params {
					params[pi] = sig.Param(pi)
				}
				results := make([]goir.Type, sig.NumResults())
				for ri := range results {
					results[ri] = sig.Result(ri)
				}
				sb.WriteString(formatGoFuncSigBody(params, results, sig.IsVariadic(), pkgNames, active))
			}
		}
		sb.WriteString(" }")
		return sb.String()
	case goir.TypeFunc:
		params := make([]goir.Type, t.NumParams())
		for i := range params {
			params[i] = t.Param(i)
		}
		results := make([]goir.Type, t.NumResults())
		for i := range results {
			results[i] = t.Result(i)
		}
		return formatGoFuncString(params, results, t.IsVariadic(), pkgNames, active)
	default:
		return t.Kind().String()
	}
}

func isPredeclaredBasicType(t goir.Type) bool {
	if !t.Valid() || t.Name() != "" {
		return false
	}
	switch t.Kind() {
	case goir.TypeBool, goir.TypeInt8, goir.TypeInt16, goir.TypeInt32, goir.TypeInt64, goir.TypeInt,
		goir.TypeUint8, goir.TypeUint16, goir.TypeUint32, goir.TypeUint64, goir.TypeUint, goir.TypeUintptr,
		goir.TypeFloat32, goir.TypeFloat64, goir.TypeComplex64, goir.TypeComplex128,
		goir.TypeString, goir.TypeUnsafePtr:
		return true
	}
	return false
}

func isTypeNameExported(t goir.Type) bool {
	if !t.Valid() {
		return false
	}
	if name := t.Name(); name != "" {
		_, tn := parseNamedTypeIdentity(name)
		return isExportedName(tn)
	}
	if t.Kind() == goir.TypeUnsafePtr {
		return true
	}
	if t.Kind() == goir.TypePointer {
		if elem := t.Elem(); elem.Valid() {
			if name := elem.Name(); name != "" {
				_, tn := parseNamedTypeIdentity(name)
				return isExportedName(tn)
			}
			if elem.Kind() == goir.TypeUnsafePtr {
				return true
			}
		}
	}
	return false
}
