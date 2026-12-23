package specialize

import (
	"go/ast"
	"go/constant"
	"go/token"
	"strconv"
	"strings"
)

const (
	helperFmtWrite    = "__llgo_spec_fmt_write"
	helperStdoutWrite = "__llgo_spec_stdout_write"
	helperOSAlias     = "__llgo_spec_os"
	helperFmtInt      = "__llgo_spec_fmt_int"
	helperFmtUint     = "__llgo_spec_fmt_uint"
	helperFmtBool     = "__llgo_spec_fmt_bool"
)

type fmtPart struct {
	literal string
	verb    byte // 0 for literal text; otherwise 's', 'd', or 't'
	argIdx  int
}

// parseFmtFormat parses a constant printf-style format string, strictly
// accepting only literal text, %%, %s, %d, and %t with zero flags, width,
// precision, or explicit argument indices.
func parseFmtFormat(format string) ([]fmtPart, int, bool) {
	var parts []fmtPart
	var lit strings.Builder
	argIdx := 0

	for i := 0; i < len(format); i++ {
		if format[i] != '%' {
			lit.WriteByte(format[i])
			continue
		}
		if i+1 >= len(format) {
			return nil, 0, false
		}
		next := format[i+1]
		if next == '%' {
			lit.WriteByte('%')
			i++
			continue
		}
		switch next {
		case 's', 'd', 't':
			if lit.Len() > 0 {
				parts = append(parts, fmtPart{literal: lit.String()})
				lit.Reset()
			}
			parts = append(parts, fmtPart{verb: next, argIdx: argIdx})
			argIdx++
			i++
		default:
			// Reject %v, %+v, %#v, %T, %p, flags, width, precision, or unknown verbs.
			return nil, 0, false
		}
	}
	if lit.Len() > 0 {
		parts = append(parts, fmtPart{literal: lit.String()})
	}
	return parts, argIdx, true
}

// fmtTerm represents one segment of a formatted string expression: either a
// compile-time constant string or a runtime string AST expression.
type fmtTerm struct {
	isConst bool
	lit     string
	expr    ast.Expr
}

// tryRewriteFmtCall rewrites safe fmt.Print, fmt.Println, fmt.Printf,
// fmt.Sprint, fmt.Sprintln, and fmt.Sprintf calls to zero-reflection string
// expressions and direct builtin print / helper calls.
func (c *pkgContext) tryRewriteFmtCall(
	call *ast.CallExpr,
	sc *scope,
	fnName string,
	callCtx callSiteContext,
) (ast.Expr, bool) {
	if call.Ellipsis.IsValid() {
		return nil, false
	}

	var isPrint, isLn, isPrintf bool
	switch fnName {
	case "Print":
		isPrint = true
	case "Println":
		isPrint = true
		isLn = true
	case "Printf":
		isPrint = true
		isPrintf = true
	case "Sprint":
	case "Sprintln":
		isLn = true
	case "Sprintf":
		isPrintf = true
	default:
		// Refuse fmt.Fprint*, fmt.Errorf, fmt.Scan*, fmt.Append*, etc.
		return nil, false
	}

	// Expression statements, go, and defer require a call expression; do not
	// replace fmt.Sprint* with a non-call string literal or concatenation there.
	if !isPrint && (callCtx == callCtxGoDefer || callCtx == callCtxExprStmt) {
		return nil, false
	}

	var (
		terms         []fmtTerm
		needIntHelper bool
		needUHelper   bool
		needBoolHelp  bool
	)

	if isPrintf {
		if len(call.Args) < 1 {
			return nil, false
		}
		fmtCI, ok := c.evalConstExpr(call.Args[0], sc, -1, nil)
		if !ok || fmtCI.val == nil || fmtCI.val.Kind() != constant.String || !fmtCI.typ.prim.isString() {
			return nil, false
		}
		parts, verbCount, ok := parseFmtFormat(constant.StringVal(fmtCI.val))
		if !ok || verbCount != len(call.Args)-1 {
			return nil, false
		}
		valArgs := call.Args[1:]
		for _, p := range parts {
			if p.verb == 0 {
				terms = append(terms, fmtTerm{isConst: true, lit: p.literal})
				continue
			}
			term, usedInt, usedUint, usedBool, ok := c.buildFmtArgTerm(valArgs[p.argIdx], sc, p.verb)
			if !ok {
				return nil, false
			}
			terms = append(terms, term)
			needIntHelper = needIntHelper || usedInt
			needUHelper = needUHelper || usedUint
			needBoolHelp = needBoolHelp || usedBool
		}
	} else {
		prevIsString := false
		for i, arg := range call.Args {
			argType := c.inferExprType(arg, sc)
			if !argType.prim.isFmtPrimitive() {
				return nil, false
			}
			curIsString := argType.prim.isString()
			if i > 0 {
				if isLn || (!prevIsString && !curIsString) {
					terms = append(terms, fmtTerm{isConst: true, lit: " "})
				}
			}
			term, usedInt, usedUint, usedBool, ok := c.buildFmtArgTerm(arg, sc, 0)
			if !ok {
				return nil, false
			}
			terms = append(terms, term)
			needIntHelper = needIntHelper || usedInt
			needUHelper = needUHelper || usedUint
			needBoolHelp = needBoolHelp || usedBool
			prevIsString = curIsString
		}
		if isLn {
			terms = append(terms, fmtTerm{isConst: true, lit: "\n"})
		}
	}

	// Verify no shadowed builtins or helper name collisions before committing.
	if needIntHelper {
		if sc.isShadowed("int64") || sc.isShadowed(helperFmtInt) || c.pkgBuiltinShadowed("int64", "uint64", "byte", "len", "string", helperFmtInt) {
			return nil, false
		}
	}
	if needUHelper {
		if sc.isShadowed("uint64") || sc.isShadowed(helperFmtUint) || c.pkgBuiltinShadowed("uint64", "byte", "len", "string", helperFmtUint) {
			return nil, false
		}
	}
	if needBoolHelp {
		if sc.isShadowed("bool") || sc.isShadowed(helperFmtBool) || c.pkgBuiltinShadowed("bool", "string", helperFmtBool) {
			return nil, false
		}
	}

	commitFormatHelpers := func() {
		if needIntHelper {
			c.registerFmtIntHelper()
		}
		if needUHelper {
			c.registerFmtUintHelper()
		}
		if needBoolHelp {
			c.registerFmtBoolHelper()
		}
	}

	if !isPrint {
		commitFormatHelpers()
		return foldFmtTerms(terms), true
	}

	// Explicit opt-in DirectStdout mode: only for discarded print calls when no
	// non-fmt package in the graph imports "os" (so os.Stdout cannot be reassigned).
	if c.directStdoutAllowed && (callCtx == callCtxExprStmt || callCtx == callCtxGoDefer) {
		if sc.isShadowed(helperStdoutWrite) || c.pkgBuiltinShadowed("string", helperStdoutWrite) {
			return nil, false
		}
		commitFormatHelpers()
		c.registerFmtDirectStdoutHelper()
		return &ast.CallExpr{
			Fun:  ast.NewIdent(helperStdoutWrite),
			Args: []ast.Expr{foldFmtTerms(terms)},
		}, true
	}

	// Default Go-spec-faithful path: write through os.Stdout.WriteString(s),
	// preserving stdout fd, reassigned os.Stdout, short-write counts, and errors.
	if !c.osAvailable {
		return nil, false
	}
	if sc.isShadowed(helperFmtWrite) || c.pkgBuiltinShadowed("int", "string", "error", helperFmtWrite, helperOSAlias) {
		return nil, false
	}
	commitFormatHelpers()
	c.registerFmtOSWriteHelper()
	return &ast.CallExpr{
		Fun:  ast.NewIdent(helperFmtWrite),
		Args: []ast.Expr{foldFmtTerms(terms)},
	}, true
}

func (c *pkgContext) buildFmtArgTerm(
	arg ast.Expr,
	sc *scope,
	verb byte,
) (term fmtTerm, usedInt, usedUint, usedBool, ok bool) {
	// Fast path: compile-time constant folding.
	if ci, isConst := c.evalConstExpr(arg, sc, -1, nil); isConst && ci.val != nil {
		switch {
		case ci.typ.prim.isString():
			if verb != 0 && verb != 's' {
				return fmtTerm{}, false, false, false, false
			}
			return fmtTerm{isConst: true, lit: constant.StringVal(ci.val)}, false, false, false, true
		case ci.typ.prim.isBool():
			if verb != 0 && verb != 't' {
				return fmtTerm{}, false, false, false, false
			}
			if constant.BoolVal(ci.val) {
				return fmtTerm{isConst: true, lit: "true"}, false, false, false, true
			}
			return fmtTerm{isConst: true, lit: "false"}, false, false, false, true
		case ci.typ.prim.isUnsignedInt():
			if verb != 0 && verb != 'd' {
				return fmtTerm{}, false, false, false, false
			}
			u, exact := constant.Uint64Val(ci.val)
			if !exact {
				return fmtTerm{}, false, false, false, false
			}
			return fmtTerm{isConst: true, lit: strconv.FormatUint(u, 10)}, false, false, false, true
		case ci.typ.prim.isSignedInt():
			if verb != 0 && verb != 'd' {
				return fmtTerm{}, false, false, false, false
			}
			n, exact := constant.Int64Val(ci.val)
			if !exact {
				return fmtTerm{}, false, false, false, false
			}
			// On 32-bit targets, untyped ints must fit in int32 for default int conversion.
			if ci.typ.prim == primUntypedInt && c.opts.Target != nil && c.opts.Target.WordSize() == 4 {
				if n < -1<<31 || n > 1<<31-1 {
					return fmtTerm{}, false, false, false, false
				}
			}
			return fmtTerm{isConst: true, lit: strconv.FormatInt(n, 10)}, false, false, false, true
		default:
			return fmtTerm{}, false, false, false, false
		}
	}

	// Runtime primitive expression path.
	et := c.inferExprType(arg, sc)
	switch {
	case et.prim.isString():
		if verb != 0 && verb != 's' {
			return fmtTerm{}, false, false, false, false
		}
		return fmtTerm{expr: wrapForAdd(arg)}, false, false, false, true
	case et.prim.isBool():
		if verb != 0 && verb != 't' {
			return fmtTerm{}, false, false, false, false
		}
		call := &ast.CallExpr{
			Fun:  ast.NewIdent(helperFmtBool),
			Args: []ast.Expr{arg},
		}
		return fmtTerm{expr: call}, false, false, true, true
	case et.prim.isUnsignedInt():
		if verb != 0 && verb != 'd' {
			return fmtTerm{}, false, false, false, false
		}
		conv := &ast.CallExpr{
			Fun:  ast.NewIdent("uint64"),
			Args: []ast.Expr{arg},
		}
		call := &ast.CallExpr{
			Fun:  ast.NewIdent(helperFmtUint),
			Args: []ast.Expr{conv},
		}
		return fmtTerm{expr: call}, false, true, false, true
	case et.prim.isSignedInt():
		if verb != 0 && verb != 'd' {
			return fmtTerm{}, false, false, false, false
		}
		conv := &ast.CallExpr{
			Fun:  ast.NewIdent("int64"),
			Args: []ast.Expr{arg},
		}
		call := &ast.CallExpr{
			Fun:  ast.NewIdent(helperFmtInt),
			Args: []ast.Expr{conv},
		}
		return fmtTerm{expr: call}, true, false, false, true
	default:
		return fmtTerm{}, false, false, false, false
	}
}

func wrapForAdd(expr ast.Expr) ast.Expr {
	if _, ok := expr.(*ast.BinaryExpr); ok {
		return &ast.ParenExpr{X: expr}
	}
	return expr
}

// foldFmtTerms merges adjacent constant strings and builds a left-associated
// string concatenation AST expression.
func foldFmtTerms(terms []fmtTerm) ast.Expr {
	var merged []fmtTerm
	for _, t := range terms {
		if t.isConst {
			if t.lit == "" {
				continue
			}
			if len(merged) > 0 && merged[len(merged)-1].isConst {
				merged[len(merged)-1].lit += t.lit
				continue
			}
		}
		merged = append(merged, t)
	}
	if len(merged) == 0 {
		return stringLitExpr("")
	}
	termExpr := func(t fmtTerm) ast.Expr {
		if t.isConst {
			return stringLitExpr(t.lit)
		}
		return t.expr
	}
	acc := termExpr(merged[0])
	for i := 1; i < len(merged); i++ {
		acc = &ast.BinaryExpr{
			X:  acc,
			Op: token.ADD,
			Y:  termExpr(merged[i]),
		}
	}
	return acc
}

func stringLitExpr(s string) *ast.BasicLit {
	return &ast.BasicLit{
		Kind:  token.STRING,
		Value: strconv.Quote(s),
	}
}

func (c *pkgContext) registerFmtOSWriteHelper() {
	c.helpers.addImport(helperOSAlias, pkgPathOS)
	c.helpers.add(helperFmtWrite, `func __llgo_spec_fmt_write(s string) (int, error) {
	return __llgo_spec_os.Stdout.WriteString(s)
}
`, primExprType(primInt), unknownExprType())
}

func (c *pkgContext) registerFmtDirectStdoutHelper() {
	c.helpers.addImport("_", pkgPathUnsafe)
	c.helpers.add(helperStdoutWrite, `//go:linkname __llgo_spec_stdout_write runtime.writeStdout
func __llgo_spec_stdout_write(s string)
`)
}

func (c *pkgContext) registerFmtIntHelper() {
	c.helpers.add(helperFmtInt, `func __llgo_spec_fmt_int(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	u := uint64(v)
	if neg {
		u = ^u + 1
	}
	var buf [20]byte
	i := len(buf)
	for u > 0 {
		i--
		buf[i] = byte('0' + u%10)
		u /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
`, primExprType(primString))
}

func (c *pkgContext) registerFmtUintHelper() {
	c.helpers.add(helperFmtUint, `func __llgo_spec_fmt_uint(u uint64) string {
	if u == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for u > 0 {
		i--
		buf[i] = byte('0' + u%10)
		u /= 10
	}
	return string(buf[i:])
}
`, primExprType(primString))
}

func (c *pkgContext) registerFmtBoolHelper() {
	c.helpers.add(helperFmtBool, `func __llgo_spec_fmt_bool(v bool) string {
	if v {
		return "true"
	}
	return "false"
}
`, primExprType(primString))
}
