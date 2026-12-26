package goir

import (
	"encoding/binary"
	"go/ast"
	"go/token"
	gotypes "go/types"
	stdpath "path"
	"strings"

	"github.com/xgo-dev/llgo/directive"
)

type varBuiltinKey struct {
	pkgPath string
	name    string
}

type trimPathRule struct {
	prefix      string
	prefixSlash string
	repl        string
	replSlash   string
	hasRepl     bool
}

func (b *pkgBuilder) varBuiltin(v *gotypes.Var) directive.BuiltinOp {
	if b == nil || len(b.varBuiltins) == 0 || v == nil {
		return directive.BuiltinNone
	}
	if op, ok := b.varBuiltins[v]; ok {
		return op
	}
	if !isPackageVar(v) || v.Pkg() == nil || v.Pkg() == b.rawPkg {
		return directive.BuiltinNone
	}
	return b.varBuiltinByName[varBuiltinKey{pkgPath: v.Pkg().Path(), name: v.Name()}]
}

func (b *pkgBuilder) normalizeSourceFile(filename string, line int) string {
	if filename == "" {
		if line > 0 {
			// //line :N directives clear the filename while setting a positive line;
			// Go reports these locations with file "??" (e.g. test/fixedbugs/issue22662.go).
			return "??"
		}
		return ""
	}
	if b != nil && b.trimmedFiles != nil {
		if cached, ok := b.trimmedFiles[filename]; ok {
			return cached
		}
	}
	out := applyTrimPathRules(filename, b.trimRules)
	if b != nil && b.trimmedFiles != nil {
		b.trimmedFiles[filename] = out
	}
	return out
}

func (b *pkgBuilder) sourceFileAt(pos token.Pos) string {
	if b == nil || b.fset == nil || !pos.IsValid() {
		return ""
	}
	p := b.fset.Position(pos)
	return b.normalizeSourceFile(p.Filename, p.Line)
}

func (b *pkgBuilder) sourceLineAt(pos token.Pos) int {
	if b == nil || b.fset == nil || !pos.IsValid() {
		return 0
	}
	return b.fset.Position(pos).Line
}

func (fl *funcLowerer) emitVarBuiltin(op directive.BuiltinOp, varType gotypes.Type, pos token.Pos) int {
	tid := fl.b.types.lower(fl.substType(varType))
	switch op {
	case directive.BuiltinLine:
		return fl.emit(irVal{
			op:     OpConstInt,
			typeID: tid,
			auxInt: int64(fl.b.sourceLineAt(pos)),
			pos:    pos,
			slotID: -1,
		})
	case directive.BuiltinFile:
		cstr := fl.b.sourceFileAt(pos) + "\x00"
		strTID := fl.b.types.basic(TypeString)
		sVal := fl.emit(irVal{
			op:     OpConstString,
			typeID: strTID,
			auxSym: fl.b.internSym(cstr),
			pos:    pos,
			slotID: -1,
		})
		return fl.emit(irVal{
			op:     OpStringPtr,
			typeID: tid,
			args:   []int{sVal},
			pos:    pos,
			slotID: -1,
		})
	default:
		return fl.emitZeroValue(tid)
	}
}

func (e *staticInitEncoder) lookupVarBuiltin(expr ast.Expr) (*gotypes.Var, directive.BuiltinOp) {
	if expr == nil {
		return nil, directive.BuiltinNone
	}
	expr = ast.Unparen(expr)
	var v *gotypes.Var
	switch x := expr.(type) {
	case *ast.Ident:
		v, _ = e.b.info.Uses[x].(*gotypes.Var)
	case *ast.SelectorExpr:
		if _, isSel := e.b.info.Selections[x]; !isSel && x.Sel != nil {
			v, _ = e.b.info.Uses[x.Sel].(*gotypes.Var)
		}
	}
	op := e.b.varBuiltin(v)
	if op == directive.BuiltinNone {
		return nil, directive.BuiltinNone
	}
	return v, op
}

func (e *staticInitEncoder) internStaticCstr(cstr string) string {
	if sym, ok := e.b.staticCstrSyms[cstr]; ok {
		return sym
	}
	if sym, ok := e.pendingCstr[cstr]; ok {
		return sym
	}
	sym := e.allocSym()
	bg := Global{
		Sym:       sym,
		TypeID:    e.uint8TID(),
		ElemCount: int64(len(cstr)),
		Const:     true,
		Internal:  true,
		Align:     1,
	}
	bg.SetData([]byte(cstr))
	e.pending = append(e.pending, bg)
	if e.pendingCstr == nil {
		e.pendingCstr = make(map[string]string)
	}
	e.pendingCstr[cstr] = sym
	return sym
}

func (e *staticInitEncoder) encodeVarBuiltin(op directive.BuiltinOp, pos token.Pos, t Type) ([]byte, []GlobalReloc, bool) {
	switch op {
	case directive.BuiltinLine:
		line := int64(e.b.sourceLineAt(pos))
		switch t.Kind() {
		case TypeInt8:
			return []byte{byte(int8(line))}, nil, true
		case TypeUint8:
			return []byte{byte(uint8(line))}, nil, true
		case TypeInt16:
			var buf [2]byte
			binary.LittleEndian.PutUint16(buf[:], uint16(int16(line)))
			return buf[:], nil, true
		case TypeUint16:
			var buf [2]byte
			binary.LittleEndian.PutUint16(buf[:], uint16(line))
			return buf[:], nil, true
		case TypeInt32:
			var buf [4]byte
			binary.LittleEndian.PutUint32(buf[:], uint32(int32(line)))
			return buf[:], nil, true
		case TypeUint32:
			var buf [4]byte
			binary.LittleEndian.PutUint32(buf[:], uint32(line))
			return buf[:], nil, true
		case TypeInt64:
			var buf [8]byte
			binary.LittleEndian.PutUint64(buf[:], uint64(line))
			return buf[:], nil, true
		case TypeUint64:
			var buf [8]byte
			binary.LittleEndian.PutUint64(buf[:], uint64(line))
			return buf[:], nil, true
		case TypeInt, TypeUint, TypeUintptr:
			buf := make([]byte, e.b.pkg.WordSize())
			e.putWord(buf, uint64(line))
			return buf, nil, true
		default:
			return nil, nil, false
		}

	case directive.BuiltinFile:
		if t.Kind() != TypePointer && t.Kind() != TypeUnsafePtr {
			return nil, nil, false
		}
		sym := e.internStaticCstr(e.b.sourceFileAt(pos) + "\x00")
		return make([]byte, t.Size()), []GlobalReloc{{Offset: 0, Sym: sym}}, true
	}
	return nil, nil, false
}

func parseTrimPath(trimpath string) []trimPathRule {
	if trimpath == "" {
		return nil
	}
	parts := strings.Split(trimpath, ";")
	rules := make([]trimPathRule, 0, len(parts))
	for _, rule := range parts {
		rule = strings.TrimSpace(rule)
		if rule == "" {
			continue
		}
		prefix, repl, hasRepl := strings.Cut(rule, "=>")
		prefix = strings.TrimSpace(prefix)
		repl = strings.TrimSpace(repl)
		if prefix == "" {
			continue
		}
		cleanPrefix := stdpath.Clean(strings.ReplaceAll(prefix, "\\", "/"))
		replSlash := ""
		if hasRepl && repl != "" {
			replSlash = strings.TrimSuffix(repl, "/") + "/"
		}
		rules = append(rules, trimPathRule{
			prefix:      cleanPrefix,
			prefixSlash: strings.TrimSuffix(cleanPrefix, "/") + "/",
			repl:        repl,
			replSlash:   replSlash,
			hasRepl:     hasRepl,
		})
	}
	return rules
}

func applyTrimPathRules(file string, rules []trimPathRule) string {
	if file == "" {
		return ""
	}
	cleanFile := stdpath.Clean(strings.ReplaceAll(file, "\\", "/"))
	for _, r := range rules {
		if cleanFile == r.prefix {
			if r.hasRepl {
				return r.repl
			}
			return ""
		}
		if strings.HasPrefix(cleanFile, r.prefixSlash) {
			rest := strings.TrimPrefix(cleanFile, r.prefixSlash)
			if r.replSlash != "" {
				return r.replSlash + rest
			}
			return rest
		}
	}
	return cleanFile
}

// applyTrimPath normalizes path separators to forward slashes (matching Go's
// recorded source filenames) and rewrites file using Go-style semicolon-
// separated trimpath rules ("prefix=>replacement" or "prefix").
func applyTrimPath(file, trimpath string) string {
	if file == "" {
		return ""
	}
	if trimpath == "" {
		return stdpath.Clean(strings.ReplaceAll(file, "\\", "/"))
	}
	return applyTrimPathRules(file, parseTrimPath(trimpath))
}
