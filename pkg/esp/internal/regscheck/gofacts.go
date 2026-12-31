// Go-side register table parsing: read `const` declarations, evaluate their
// values and the IDF header citations in the file's comments.
package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// constFact is one Go constant from a register table.
type constFact struct {
	name    string
	val     uint64
	ok      bool // value could be evaluated
	line    int
	comment string // doc + line comments attached to the spec
}

// goTable is one parsed register-table file.
type goTable struct {
	path   string
	chip   string
	cites  []string // raw .h citations (basenames included)
	consts []constFact
}

var headerCiteRe = regexp.MustCompile(`[A-Za-z0-9_][A-Za-z0-9_./-]*\.h\b`)

// parseGoTable reads one *_regs_esp32<chip>.go file.
func parseGoTable(path string) (*goTable, error) {
	chip := chipOfFile(path)
	if chip == "" {
		return nil, nil
	}
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	t := &goTable{path: path, chip: chip}
	// Header citations: every *.h path mentioned in a comment.
	seenCite := map[string]bool{}
	for _, cg := range f.Comments {
		for _, c := range cg.List {
			for _, m := range headerCiteRe.FindAllString(c.Text, -1) {
				if !seenCite[m] {
					seenCite[m] = true
					t.cites = append(t.cites, m)
				}
			}
		}
	}
	env := map[string]uint64{}
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			doc := textOfComment(vs.Doc)
			lineCmt := textOfComment(vs.Comment)
			for i, name := range vs.Names {
				if name.Name == "_" {
					continue
				}
				var v uint64
				known := false
				if i < len(vs.Values) {
					v, known = evalConst(vs.Values[i], env)
				}
				if known {
					env[name.Name] = v
				}
				t.consts = append(t.consts, constFact{
					name:    name.Name,
					val:     v,
					ok:      known,
					line:    fset.Position(name.Pos()).Line,
					comment: strings.TrimSpace(doc + " " + lineCmt),
				})
			}
		}
	}
	return t, nil
}

func textOfComment(cg *ast.CommentGroup) string {
	if cg == nil {
		return ""
	}
	return cg.Text()
}

// chipOfFile extracts the chip name from a *_regs_esp32<chip>.go filename.
func chipOfFile(path string) string {
	base := path
	if i := strings.LastIndexAny(base, `/\`); i >= 0 {
		base = base[i+1:]
	}
	for _, chip := range []string{"esp32c3", "esp32s31", "esp32s3"} {
		if strings.Contains(base, chip) {
			return chip
		}
	}
	return ""
}

// evalConst evaluates the integer constant expressions the register tables
// use: literals, shifts, ors, arithmetic and uint* conversions.
func evalConst(e ast.Expr, env map[string]uint64) (uint64, bool) {
	switch x := e.(type) {
	case *ast.BasicLit:
		if x.Kind != token.INT {
			return 0, false
		}
		v, err := strconv.ParseUint(strings.ReplaceAll(x.Value, "_", ""), 0, 64)
		if err != nil {
			return 0, false
		}
		return v, true
	case *ast.ParenExpr:
		return evalConst(x.X, env)
	case *ast.Ident:
		v, ok := env[x.Name]
		return v, ok
	case *ast.UnaryExpr:
		v, ok := evalConst(x.X, env)
		if !ok {
			return 0, false
		}
		switch x.Op {
		case token.SUB:
			return -v, true
		case token.XOR:
			return ^v, true
		case token.ADD:
			return v, true
		}
		return 0, false
	case *ast.BinaryExpr:
		a, ok1 := evalConst(x.X, env)
		b, ok2 := evalConst(x.Y, env)
		if !ok1 || !ok2 {
			return 0, false
		}
		switch x.Op {
		case token.SHL:
			if b >= 64 {
				return 0, false
			}
			return a << b, true
		case token.SHR:
			if b >= 64 {
				return 0, false
			}
			return a >> b, true
		case token.OR:
			return a | b, true
		case token.AND:
			return a & b, true
		case token.ADD:
			return a + b, true
		case token.SUB:
			return a - b, true
		case token.MUL:
			return a * b, true
		case token.QUO:
			if b == 0 {
				return 0, false
			}
			return a / b, true
		}
		return 0, false
	case *ast.CallExpr:
		// uint32(x), uintptr(x), uint64(x), ...
		if len(x.Args) == 1 {
			if id, ok := x.Fun.(*ast.Ident); ok && strings.HasPrefix(id.Name, "uint") {
				return evalConst(x.Args[0], env)
			}
		}
		return 0, false
	}
	return 0, false
}
