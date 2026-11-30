// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"bytes"
	"encoding/json"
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

type consumerContractResult struct {
	SurfaceLocal string            `json:"surface_local"`
	InlineBodies map[string]string `json:"inline_bodies,omitempty"`
}

func contractFuncID(pkgID string, fn *ssa.Function) string {
	if pkgID == "" || fn == nil || fn.Pkg == nil || fn.Signature == nil {
		return ""
	}
	name := fn.Name()
	if name == "" || name == "init" || name == "_" || fn.Parent() != nil || fn.Synthetic != "" || fn.Origin() != nil {
		return ""
	}
	if recv := fn.Signature.Recv(); recv != nil {
		if named, ok := types.Unalias(recv.Type()).(*types.Named); ok && named.Obj() != nil {
			return pkgID + ".(" + named.Obj().Name() + ")." + name
		}
		return ""
	}
	return pkgID + "." + name
}

// consumerContract returns a narrower surface input and per-function inline body
// digests when the source builder proves that pure scalar implementations cannot
// be observed except by callers that actually inline them. The producer,
// executable and link still depend on the complete source.
func (f *frontendCache) consumerContract(p Package, input, local string) consumerContractResult {
	fallback := consumerContractResult{SurfaceLocal: local}
	c := f.ctx
	if p.Module == nil || moduleVersion(p.Module) != "" || p.Name == "main" || p.ForTest != "" ||
		p.AltPkg != nil || p.SSA == nil || p.cachedPkgInputs == nil || c.mode != ModeBuild ||
		c.buildConf.Coverage != nil || c.buildConf.Goarch == "wasm" || len(c.patchFiles[p.PkgPath]) != 0 {
		return fallback
	}
	sec := *p.cachedPkgInputs
	if len(sec.OtherFiles)+len(sec.LLGoFiles)+len(sec.CgoLDFlags) != 0 {
		return fallback
	}

	// A declaration-only load has no SSA to inspect. A prior certificate
	// names the exact producer inputs, including its dependency surface contracts.
	path := filepath.Join(c.ensureCacheManager().root, "frontend", "consumer-v2-"+input)
	if data, err := os.ReadFile(path); err == nil && len(data) > 64 {
		payload := data[:len(data)-64]
		if string(data[len(data)-64:]) == frontendDigest(append([]byte(input), payload...)) {
			var res consumerContractResult
			if json.Unmarshal(payload, &res) == nil && res.SurfaceLocal != "" {
				return res
			}
		}
	}
	if len(p.Syntax) == 0 {
		return fallback
	}
	kind, _ := cl.PkgKindOf(p.Types)
	if kind != cl.PkgNormal {
		return fallback
	}
	sec.GoFiles = slices.Clone(sec.GoFiles)
	byName := make(map[string]*fileDigest, len(sec.GoFiles))
	for i := range sec.GoFiles {
		byName[sec.GoFiles[i].Path] = &sec.GoFiles[i]
	}
	var checked []string
	var inlineBodies map[string]string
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
			// imported, including through a nested inline call. Track its body
			// digest separately so only callers referencing it invalidate.
			isInlineable := c.buildConf.OptLevel != optlevel.O0 && !fn.NoInline && cl.FrontendBodyFitsInlineBudget(fn)
			cid := ""
			if isInlineable {
				cid = contractFuncID(p.ID, fn)
				if cid == "" {
					continue
				}
			}
			if data == nil {
				src, ok := c.buildConf.Overlay[tf.Name()]
				if !ok {
					var err error
					src, err = os.ReadFile(tf.Name())
					if err != nil {
						return fallback
					}
				}
				// The manifest and the checked syntax must describe the same file.
				if tf.Size() != len(src) || digestBytes(src) != digest.ContentHash {
					return fallback
				}
				data = bytes.Clone(src)
			}
			start, end := tf.Offset(fd.Body.Lbrace)+1, tf.Offset(fd.Body.Rbrace)
			body := data[start:end]
			// Line directives may change positions even outside this function.
			if bytes.Contains(body, []byte("//")) || bytes.Contains(body, []byte("/*")) {
				continue
			}
			if isInlineable {
				if inlineBodies == nil {
					inlineBodies = make(map[string]string)
				}
				inlineBodies[cid] = frontendDigest(body)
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
	res := consumerContractResult{SurfaceLocal: key, InlineBodies: inlineBodies}
	if payload, err := json.Marshal(res); err == nil {
		raw := append(payload, frontendDigest(append([]byte(input), payload...))...)
		_ = writeFileAtomicBytes(path, raw)
	}
	return res
}

type consumerCalleeCert struct {
	Version int      `json:"version"`
	Base    string   `json:"base"`
	Callees []string `json:"callees"`
}

func (f *frontendCache) loadCalleeSet(baseKey string) ([]string, bool) {
	if baseKey == "" {
		return nil, false
	}
	path := filepath.Join(f.ctx.ensureCacheManager().root, "frontend", "callees-"+baseKey)
	data, err := os.ReadFile(path)
	if err != nil || len(data) <= 64 {
		return nil, false
	}
	payload := data[:len(data)-64]
	if string(data[len(data)-64:]) != frontendDigest(append([]byte(baseKey), payload...)) {
		return nil, false
	}
	var cert consumerCalleeCert
	if json.Unmarshal(payload, &cert) != nil || cert.Version != frontendExportVersion || cert.Base != baseKey {
		return nil, false
	}
	return cert.Callees, true
}

func (f *frontendCache) storeCalleeSet(baseKey string, callees []string) {
	if baseKey == "" {
		return
	}
	sorted := slices.Clone(callees)
	sort.Strings(sorted)
	sorted = slices.Compact(sorted)
	cert := consumerCalleeCert{
		Version: frontendExportVersion,
		Base:    baseKey,
		Callees: sorted,
	}
	payload, err := json.Marshal(cert)
	if err != nil {
		return
	}
	raw := append(payload, frontendDigest(append([]byte(baseKey), payload...))...)
	path := filepath.Join(f.ctx.ensureCacheManager().root, "frontend", "callees-"+baseKey)
	_ = writeFileAtomicBytes(path, raw)
}

func (f *frontendCache) inlineOverlayDigest(baseKey string, callees []string) string {
	if len(callees) == 0 {
		return ""
	}
	var b bytes.Buffer
	b.WriteString(baseKey)
	for _, cid := range callees {
		b.WriteByte('\x00')
		b.WriteString(cid)
		b.WriteByte('=')
		b.WriteString(f.inlineBodies[cid])
	}
	return frontendDigest(b.Bytes())
}

// collectPackageInlineCallees computes the sound set of local dependency
// contractFuncIDs that pkg may inline (via static calls, transitive inlineable
// local calls within depth+1, or intra-procedural devirtualization).
// Returns ok=false if any transitive inlineable local callee body is unavailable.
func (f *frontendCache) collectPackageInlineCallees(pkg Package) ([]string, bool) {
	if pkg == nil || pkg.SSA == nil || !f.built[pkg.SSA] {
		return nil, false
	}
	bodyBudget, _, depth := cl.FrontendInlinePolicy()
	maxDepth := depth + 1
	costs := make(map[string]int)
	for _, record := range f.records {
		for _, fn := range record.Functions {
			costs[fn.ID] = fn.Facts.InlineCost
		}
	}

	callees := make(map[string]bool)
	visited := make(map[*ssa.Function]int) // fn -> shallowest visited depth
	var walk func(fn *ssa.Function, level int) bool
	walk = func(fn *ssa.Function, level int) bool {
		if fn == nil || level > maxDepth {
			return true
		}
		if prev, seen := visited[fn]; seen && prev <= level {
			return true
		}
		visited[fn] = level

		// Over-approximate intra-procedural Tier-1 devirtualization: collect
		// concrete types boxed via MakeInterface in this function, then match
		// against any interface invoke method names in this function.
		var boxed []types.Type
		var invokedNames []string
		for _, block := range fn.Blocks {
			for _, ins := range block.Instrs {
				if mi, ok := ins.(*ssa.MakeInterface); ok && mi.X != nil {
					boxed = append(boxed, mi.X.Type())
				}
				call, ok := ins.(ssa.CallInstruction)
				if !ok {
					continue
				}
				common := call.Common()
				if common.IsInvoke() && common.Method != nil {
					invokedNames = append(invokedNames, common.Method.Name())
					continue
				}
				callee := common.StaticCallee()
				if callee == nil {
					continue
				}
				target := cl.ResolveInlineTarget(callee, f.ctx.patches)
				if target == nil || target.Pkg == nil {
					continue
				}
				owner := f.owners[target.Pkg]
				if owner == nil || owner == pkg {
					continue
				}
				// Only local workspace packages can carry consumerContract entries.
				if owner.Module == nil || moduleVersion(owner.Module) != "" || owner.AltPkg != nil {
					continue
				}
				if cid := contractFuncID(owner.ID, target); cid != "" {
					callees[cid] = true
				}
				if level >= maxDepth {
					continue
				}
				// Recurse into local callees that may transitively reach inlineable
				// pure scalar bodies in owner's dependencies.
				if !f.hasLocalDep[owner.ID] && len(f.depInlineAll[owner.ID]) == 0 {
					continue
				}
				canInline := false
				if len(target.Blocks) > 0 {
					canInline = !target.NoInline && cl.FrontendBodyFitsInlineBudget(target)
				} else if cost, ok := costs[f.functionID(target)]; ok {
					canInline = cost <= bodyBudget
				} else {
					// Unknown cost for an unbuilt local callee: try building it.
					if target.Pkg.BuildFunction(target) {
						canInline = !target.NoInline && cl.FrontendBodyFitsInlineBudget(target)
					} else {
						return false
					}
				}
				if canInline {
					if len(target.Blocks) == 0 && !target.Pkg.BuildFunction(target) {
						return false
					}
					if !walk(target, level+1) {
						return false
					}
				}
			}
		}
		if len(boxed) > 0 && len(invokedNames) > 0 {
			for _, concrete := range boxed {
				mset := f.ctx.progSSA.MethodSets.MethodSet(concrete)
				for _, name := range invokedNames {
					sel := mset.Lookup(pkg.Types, name)
					if sel == nil {
						sel = mset.Lookup(nil, name)
					}
					if sel == nil {
						continue
					}
					mfn := f.ctx.progSSA.MethodValue(sel)
					if mfn == nil || mfn.Pkg == nil {
						continue
					}
					target := cl.ResolveInlineTarget(mfn, f.ctx.patches)
					if target == nil || target.Pkg == nil {
						continue
					}
					owner := f.owners[target.Pkg]
					if owner == nil || owner == pkg || owner.Module == nil || moduleVersion(owner.Module) != "" || owner.AltPkg != nil {
						continue
					}
					if cid := contractFuncID(owner.ID, target); cid != "" {
						callees[cid] = true
					}
					if level < maxDepth && (f.hasLocalDep[owner.ID] || len(f.depInlineAll[owner.ID]) > 0) {
						if len(target.Blocks) == 0 && !target.Pkg.BuildFunction(target) {
							return false
						}
						if !target.NoInline && cl.FrontendBodyFitsInlineBudget(target) {
							if !walk(target, level+1) {
								return false
							}
						}
					}
				}
			}
		}
		return true
	}

	for _, fn := range f.functions {
		if f.owners[f.functionPackage(fn)] == pkg && len(fn.Blocks) > 0 {
			if !walk(fn, 0) {
				return nil, false
			}
		}
	}
	for fn := range f.instances {
		if f.owners[f.functionPackage(fn)] == pkg && len(fn.Blocks) > 0 {
			if !walk(fn, 0) {
				return nil, false
			}
		}
	}
	out := make([]string, 0, len(callees))
	for cid := range callees {
		out = append(out, cid)
	}
	sort.Strings(out)
	return out, true
}

// captureConsumerCallees records per-symbol callee certificates for source-built
// packages that depend on local packages (which may carry inlineable pure scalar
// contracts), and projects their frontend keys to match the exact warm-build lookup key.
func (f *frontendCache) captureConsumerCallees() {
	if len(f.hasLocalDep) == 0 && len(f.depInlineAll) == 0 {
		return
	}
	for _, pkg := range f.orderedPackages() {
		if pkg.Name == "main" || pkg.AltPkg != nil || !f.built[pkg.SSA] || f.uncacheable[pkg] {
			continue
		}
		baseKey := f.baseKeys[pkg.ID]
		if baseKey == "" || f.calleeCertHit[pkg.ID] || (!f.hasLocalDep[pkg.ID] && len(f.depInlineAll[pkg.ID]) == 0) {
			continue
		}
		callees, ok := f.collectPackageInlineCallees(pkg)
		if !ok {
			continue
		}
		f.storeCalleeSet(baseKey, callees)
		f.calleeCertHit[pkg.ID] = true
		if overlay := f.inlineOverlayDigest(baseKey, callees); overlay != "" {
			f.keys[pkg.ID] = frontendDigest([]byte(baseKey + "\x00inline:" + overlay))
			if f.consumerKeys[pkg.ID] == "" {
				f.consumerKeys[pkg.ID] = baseKey
			}
		} else {
			f.keys[pkg.ID] = baseKey
		}
	}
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
