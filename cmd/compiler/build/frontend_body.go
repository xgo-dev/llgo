// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"bytes"
	"go/ast"
	"go/constant"
	"go/token"
	"os"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llgo/types"
)

// The first body format encodes a single-block, side-effect-free integer
// expression. Each operand names a parameter, preceding instruction, or typed
// constant. Other functions retain the existing source import path.
func leafType(t types.Type) bool {
	b, ok := t.(*types.Basic)
	return ok && b.Info()&types.IsInteger != 0 && b.Info()&types.IsUntyped == 0
}
func leafOp(op token.Token) bool {
	switch op {
	case token.ADD, token.SUB, token.MUL, token.AND, token.OR, token.XOR, token.AND_NOT:
		return true
	}
	return false
}
func leafSignature(fn *ssa.Function) bool {
	s := fn.Signature
	if s == nil || s.Recv() != nil || s.TypeParams().Len() != 0 || s.Variadic() || s.Results().Len() != 1 || !leafType(s.Results().At(0).Type()) {
		return false
	}
	for i := 0; i < s.Params().Len(); i++ {
		if !leafType(s.Params().At(i).Type()) {
			return false
		}
	}
	return true
}

func exportLeafBody(fn *ssa.Function) string {
	if fn.Pkg == nil || fn.Prog == nil || fn.Prog.Fset == nil || fn.Synthetic != "" || fn.Origin() != nil || fn.Parent() != nil || fn.NoInline ||
		len(fn.Blocks) != 1 || len(fn.FreeVars) != 0 || len(fn.AnonFuncs) != 0 || fn.Recover != nil || !leafSignature(fn) {
		return ""
	}
	decl, ok := fn.Syntax().(*ast.FuncDecl)
	if !ok {
		return ""
	}
	if decl.Doc != nil {
		for _, c := range decl.Doc.List {
			if strings.HasPrefix(c.Text, "//go:") || strings.HasPrefix(c.Text, "//llgo") {
				return ""
			}
		}
	}
	file := fn.Prog.Fset.File(fn.Pos())
	if file == nil {
		return ""
	}
	var b bytes.Buffer
	writeBinStr(&b, file.Name())
	writePos := func(pos token.Pos) bool {
		if pos == token.NoPos {
			writeBinVarint(&b, -1)
			return true
		}
		if fn.Prog.Fset.File(pos) != file || file.PositionFor(pos, true) != file.PositionFor(pos, false) {
			return false
		}
		writeBinVarint(&b, int64(file.Offset(pos)))
		return true
	}
	if !writePos(fn.Pos()) {
		return ""
	}
	ids := make(map[ssa.Value]int)
	for i, p := range fn.Params {
		ids[p] = i
		if !writePos(p.Pos()) {
			return ""
		}
	}
	typ := fn.Signature.Results().At(0).Type()
	operand := func(v ssa.Value) bool {
		if !types.Identical(v.Type(), typ) {
			return false
		}
		if id, ok := ids[v]; ok {
			writeBinVarint(&b, int64(id))
			return true
		}
		if c, ok := v.(*ssa.Const); ok && c.Value != nil && c.Value.Kind() == constant.Int {
			writeBinVarint(&b, -1)
			writeBinStr(&b, c.Value.ExactString())
			return true
		}
		return false
	}
	for _, ins := range fn.Blocks[0].Instrs {
		switch v := ins.(type) {
		case *ssa.DebugRef:
			// Only references without a variable are ignored by cl.debugRef.
			if _, ok := v.Object().(*types.Var); ok {
				return ""
			}
		case *ssa.BinOp:
			if !leafOp(v.Op) || !types.Identical(v.Type(), typ) {
				return ""
			}
			b.WriteByte(byte(v.Op))
			if !writePos(v.Pos()) || !operand(v.X) || !operand(v.Y) {
				return ""
			}
			ids[v] = len(ids)
		case *ssa.Return:
			b.WriteByte(byte(token.RETURN))
			if len(v.Results) != 1 || !writePos(v.Pos()) || !operand(v.Results[0]) {
				return ""
			}
		default:
			return ""
		}
	}
	return b.String()
}

func (f *frontendCache) importLeafBody(decl *ssa.Function, bodies map[string]string) bool {
	owner := f.owners[decl.Pkg]
	if owner == nil || owner.frontendOpaque == nil || owner.AltPkg != nil || len(decl.Blocks) != 0 || !leafSignature(decl) {
		return false
	}
	if prior, ok := f.decodedBodies[decl]; ok {
		return prior != nil
	}
	raw := bodies[f.functionID(decl)]
	if raw == "" {
		return false
	}
	if f.decodedBodies == nil {
		f.decodedBodies = make(map[*ssa.Function]*ssa.Function)
	}
	r := &binReader{data: []byte(raw)}
	path, err := r.readStr()
	if err != nil || !slices.Contains(owner.CompiledGoFiles, path) && !slices.Contains(owner.GoFiles, path) {
		return false
	}
	if f.bodyFiles == nil {
		f.bodyFiles = make(map[string]*token.File)
	}
	file, ok := f.bodyFiles[path]
	if !ok {
		data, overlay := f.ctx.buildConf.Overlay[path]
		if !overlay {
			data, err = os.ReadFile(path)
		}
		// Line directives carry adjusted filename/line information in addition
		// to byte offsets. Keep those bodies on the ordinary source path.
		if err == nil && !bytes.Contains(data, []byte("//line ")) && !bytes.Contains(data, []byte("/*line ")) {
			file = f.ctx.progSSA.Fset.AddFile(path, -1, len(data))
			file.SetLinesForContent(data)
		}
		f.bodyFiles[path] = file
	}
	var fn *ssa.Function
	if file != nil {
		fn = readLeafBody(decl, file, r)
	}
	f.decodedBodies[decl] = fn
	if fn == nil {
		return false
	}
	if f.ctx.frontendOptions.ImportedBodies == nil {
		f.ctx.frontendOptions.ImportedBodies = make(map[*ssa.Function]*ssa.Function)
	}
	f.ctx.frontendOptions.ImportedBodies[decl] = fn
	return true
}

func readLeafBody(decl *ssa.Function, file *token.File, r *binReader) *ssa.Function {
	valid := true
	pos := func() token.Pos {
		n, err := r.readVarint()
		if err != nil || n < -1 || n > int64(file.Size()) {
			valid = false
			return token.NoPos
		}
		if n < 0 {
			return token.NoPos
		}
		return file.Pos(int(n))
	}
	fn := decl.NewBody(pos())
	if fn == nil {
		return nil
	}
	var values []ssa.Value
	params := decl.Signature.Params()
	for i := 0; i < params.Len(); i++ {
		p := params.At(i)
		obj := types.NewParam(pos(), decl.Pkg.Pkg, p.Name(), p.Type())
		values = append(values, fn.AddParam(p.Name(), obj, obj.Type()))
	}
	block := fn.NewBasicBlock("entry")
	typ := decl.Signature.Results().At(0).Type()
	operand := func() ssa.Value {
		id, err := r.readVarint()
		if err != nil {
			return nil
		}
		if id >= 0 && id < int64(len(values)) && types.Identical(values[id].Type(), typ) {
			return values[id]
		}
		if id != -1 {
			return nil
		}
		s, err := r.readStr()
		if err != nil || len(s) > 24 {
			return nil
		}
		v := constant.MakeFromLiteral(s, token.INT, 0)
		if v.Kind() != constant.Int {
			return nil
		}
		return ssa.NewConst(v, typ)
	}
	for valid && r.pos < len(r.data) {
		op, _ := r.readByte()
		position := pos()
		x := operand()
		if !valid || x == nil {
			return nil
		}
		if token.Token(op) == token.RETURN && r.pos == len(r.data) {
			block.Emit(&ssa.Return{Results: []ssa.Value{x}}, nil, position)
			fn.Finish()
			return fn
		}
		if !leafOp(token.Token(op)) {
			return nil
		}
		y := operand()
		if y == nil {
			return nil
		}
		ins := &ssa.BinOp{Op: token.Token(op), X: x, Y: y}
		block.Emit(ins, typ, position)
		values = append(values, ins)
	}
	return nil
}
