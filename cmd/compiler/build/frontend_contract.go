// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"bytes"
	"go/ast"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"sort"

	"github.com/xgo-dev/llgo/cmd/compiler/cl"
	"github.com/xgo-dev/llgo/cmd/compiler/optlevel"
	"github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llgo/types"
)

// consumerLocal returns a narrower input only when the source builder proves
// that an implementation cannot be observed by an importing compilation.
// The producer, executable and link still depend on the complete source.
func (f *frontendCache) consumerLocal(p Package, input, local string) string {
	c := f.ctx
	if p.Module == nil || moduleVersion(p.Module) != "" || p.Name == "main" || p.ForTest != "" ||
		p.AltPkg != nil || p.SSA == nil || p.cachedPkgInputs == nil || c.mode != ModeBuild ||
		c.buildConf.Coverage != nil || c.buildConf.Goarch == "wasm" || len(c.patchFiles[p.PkgPath]) != 0 {
		return local
	}
	sec := *p.cachedPkgInputs
	if len(sec.OtherFiles)+len(sec.LLGoFiles)+len(sec.CgoLDFlags) != 0 {
		return local
	}

	// A declaration-only load has no SSA to inspect. A prior certificate
	// names the exact producer inputs, including its dependency contracts.
	path := filepath.Join(c.ensureCacheManager().root, "frontend", "consumer-"+input)
	if data, err := os.ReadFile(path); err == nil && len(data) == 128 {
		key := string(data[:64])
		if string(data[64:]) == frontendDigest([]byte(input+key)) {
			return key
		}
	}
	if len(p.Syntax) == 0 {
		return local
	}
	kind, _ := cl.PkgKindOf(p.Types)
	if kind != cl.PkgNormal {
		return local
	}
	sec.GoFiles = slices.Clone(sec.GoFiles)
	byName := make(map[string]*fileDigest, len(sec.GoFiles))
	for i := range sec.GoFiles {
		byName[sec.GoFiles[i].Path] = &sec.GoFiles[i]
	}
	var checked []string
	changed := false
	for _, file := range p.Syntax {
		tf := p.SSA.Prog.Fset.File(file.Pos())
		if tf == nil || byName[tf.Name()] == nil {
			continue
		}
		digest := byName[tf.Name()]
		var data []byte
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil || fd.Type.TypeParams != nil {
				continue
			}
			if p.TypesInfo == nil {
				continue
			}
			obj, _ := p.TypesInfo.Defs[fd.Name].(*types.Func)
			if obj == nil {
				continue
			}
			fn := p.SSA.Prog.FuncValue(obj)
			if fn == nil || fn.LinkName != "" || fn.ExportName != "" || fn.CallKind() != ssa.CallGo || fn.Syntax() != fd || !consumerScalarSignature(fn.Signature) ||
				!scalarSourceCandidate(fd.Body, p.TypesInfo) {
				continue
			}
			if c.buildTrace != nil && len(fn.Blocks) == 0 {
				checked = append(checked, fn.String())
			}
			if !p.SSA.BuildFunction(fn) || !consumerScalarBody(fn) {
				continue
			}
			// Under optimization an unannotated scalar body may still be
			// imported, including through a nested inline call. Use the same
			// cost calculation as lowering, with the complete call-free body.
			if c.buildConf.OptLevel != optlevel.O0 && !fn.NoInline && cl.FrontendBodyFitsInlineBudget(fn) {
				continue
			}
			if data == nil {
				src, ok := c.buildConf.Overlay[tf.Name()]
				if !ok {
					var err error
					src, err = os.ReadFile(tf.Name())
					if err != nil {
						return local
					}
				}
				// The manifest and the checked syntax must describe the same file.
				if tf.Size() != len(src) || digestBytes(src) != digest.ContentHash {
					return local
				}
				data = bytes.Clone(src)
			}
			start, end := tf.Offset(fd.Body.Lbrace)+1, tf.Offset(fd.Body.Rbrace)
			body := data[start:end]
			// Line directives may change positions even outside this function.
			if bytes.Contains(body, []byte("//")) || bytes.Contains(body, []byte("/*")) {
				continue
			}
			for i, b := range body {
				if b != '\n' && b != '\r' {
					body[i] = ' '
				}
			}
		}
		if data != nil {
			changed = true
			digest.ContentHash = "scalar-body-v1:" + digestBytes(data)
		}
	}
	if len(checked) != 0 {
		sort.Strings(checked)
		c.buildTrace.startCoordinator("check consumer bodies", map[string]any{"package": p.ID, "functions": checked}).done()
	}
	key := local
	if changed {
		m := f.manifestTemplate()
		m.pkg = sec
		m.pkg.DeadInits, m.pkg.FrontendInputs = nil, ""
		key = m.Fingerprint()
	}
	_ = writeFileAtomicBytes(path, []byte(key+frontendDigest([]byte(input+key))))
	return key
}

// Avoid materializing calls, generic instantiations or closures just to
// discover that the implementation must keep its full input key.
func scalarSourceCandidate(body *ast.BlockStmt, info *types.Info) bool {
	if info == nil {
		return false
	}
	ok := true
	ast.Inspect(body, func(n ast.Node) bool {
		if !ok {
			return false
		}
		switch v := n.(type) {
		case nil, *ast.BlockStmt, *ast.ReturnStmt, *ast.IfStmt, *ast.SwitchStmt, *ast.CaseClause, *ast.AssignStmt, *ast.IncDecStmt, *ast.EmptyStmt,
			*ast.Ident, *ast.BasicLit, *ast.ParenExpr, *ast.BinaryExpr, *ast.UnaryExpr:
		case *ast.CallExpr:
			tv := info.Types[v.Fun]
			ok = tv.IsType() && consumerScalar(tv.Type)
		default:
			ok = false
		}
		return ok
	})
	return ok
}

func consumerScalar(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&(types.IsInteger|types.IsBoolean) != 0
}

func consumerScalarSignature(s *types.Signature) bool {
	if (s.Recv() != nil && !consumerScalar(s.Recv().Type())) || s.Variadic() || s.TypeParams().Len() != 0 || s.RecvTypeParams().Len() != 0 || s.CallConv() != types.Go {
		return false
	}
	for _, tuple := range []*types.Tuple{s.Params(), s.Results()} {
		for i := 0; i < tuple.Len(); i++ {
			if !consumerScalar(tuple.At(i).Type()) {
				return false
			}
		}
	}
	return true
}

// This is a positive proof over the actual lowered SSA. Calls, memory, panics,
// closures, backedges and target-specific operations keep the full source key.
func consumerScalarBody(fn *ssa.Function) bool {
	if len(fn.Blocks) == 0 || fn.Recover != nil || len(fn.AnonFuncs) != 0 {
		return false
	}
	for _, block := range fn.Blocks {
		for _, succ := range block.Succs {
			if succ.Dominates(block) {
				return false
			}
		}
		for _, ins := range block.Instrs {
			switch v := ins.(type) {
			case *ssa.DebugRef:
				continue
			case *ssa.BinOp:
				switch v.Op {
				case token.ADD, token.SUB, token.MUL, token.AND, token.OR, token.XOR, token.AND_NOT,
					token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ:
				default:
					return false
				}
			case *ssa.UnOp:
				if v.Op != token.NOT && v.Op != token.SUB && v.Op != token.XOR {
					return false
				}
			case *ssa.Phi, *ssa.Convert, *ssa.ChangeType, *ssa.If, *ssa.Jump, *ssa.Return:
			default:
				return false
			}
			for _, op := range ins.Operands(nil) {
				if op == nil || *op == nil || !consumerScalar((*op).Type()) {
					return false
				}
			}
			if v, ok := ins.(ssa.Value); ok && !consumerScalar(v.Type()) {
				return false
			}
		}
	}
	return true
}
