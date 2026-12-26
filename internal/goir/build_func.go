package goir

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// ---------------------------------------------------------------------------
// Intermediate Function SSA Builder (Phase 1 AST -> Phase 2 Mem2Reg + MemSSA)
// ---------------------------------------------------------------------------

type irVal struct {
	id      int
	block   int
	op      Op
	typeID  TypeID
	hasMem  bool // Consumes active memory token
	prodMem bool // Produces new active memory token (TypeMem)
	mem     int  // Wired by threadMemorySSA
	args    []int
	flags   ValueFlags
	auxInt  int64
	auxSym  SymID
	auxType TypeID
	pos     token.Pos
	dead    bool
	slotID  int // >= 0 for OpAlloc belonging to local slot; -1 otherwise
}

type irBlock struct {
	id       int
	values   []int
	kind     BlockKind
	controls []int
	succs    []int
	swCases  []int64
	preds    []irEdge // Populated during CFG finalization
	termPos  token.Pos
}

type irEdge struct {
	from     int
	succSlot int
}

type localSlot struct {
	id          int
	allocTuple  int
	ptrVal      int
	allocMem    int
	elemType    TypeID
	goType      gotypes.Type
	promotable  bool
	name        string
	declPos     token.Pos
	isParam     bool
	promotedVal int // Representative promoted SSA value captured by Mem2Reg
}

type paramDeclInfo struct {
	name     string
	tid      TypeID
	argIdx   int32 // 1-based user source parameter index
	pos      token.Pos
	paramVal int // OpParam irVal id
	slotID   int // >= 0 if bound to a localSlot, else -1
}

type cfTarget struct {
	label    string
	breakBlk int
	contBlk  int // -1 for switch/select
}

type closureCapture struct {
	v      *gotypes.Var
	goType gotypes.Type
	ptrTID TypeID
}

type funcLowerer struct {
	b                 *pkgBuilder
	sym               string
	sig               *gotypes.Signature
	sigID             TypeID
	policy            FuncPolicy
	subst             map[*gotypes.TypeParam]gotypes.Type
	substCacheKey     string
	enclosingGenScope *gotypes.Scope
	instTypeArgs      []gotypes.Type
	instTypeArgNames  []string
	resTIDs           []TypeID

	blocks  []*irBlock
	vals    []*irVal // 1-indexed (vals[0] is nil sentinel)
	curBlk  int
	slots   []*localSlot
	varPtr  map[*gotypes.Var]int // var -> pointer ValueID (*T)
	varSlot map[*gotypes.Var]int // var -> slotID (for local allocas)

	// Closure capture environment (when lowering a capturing FuncLit).
	captures    []closureCapture
	capturePtrs map[*gotypes.Var]int // var -> loaded *T from OpClosureEnv

	// Concrete Go types boxed into interfaces inside this function (Stage 2 per-func RTA).
	boxedConcretes    []gotypes.Type
	boxedConcreteSeen map[TypeID]bool

	// Return / defer support.
	hasDefer       bool
	deferChainHead int // Heap *unsafe.Pointer head when defer appears inside range-over-func
	wasmExportName string
	section        string
	interrupt      string
	funcPos        token.Pos
	paramDecls     []paramDeclInfo
	retSlots       []int // pointer ValueID (*ResT) for each result slot when named or hasDefer
	namedResults   []*gotypes.Var
	deferRetBlk    int       // Shared defer-drain & return block when hasDefer
	endPos         token.Pos // Closing brace position for normal OpDeferRun line attribution

	// Control flow labels and break/continue targets.
	cfStack      []cfTarget
	labels       map[string]int
	pendingLabel string
	nextLitIdx   int
	nextThunkIdx int
	nextDeferIdx int
	zeroCache    map[TypeID]int
	err          error
}

func (fl *funcLowerer) setErr(err error) {
	if fl.err == nil && err != nil {
		fl.err = err
	}
}

func (b *pkgBuilder) buildFuncBody(
	sym string,
	sig *gotypes.Signature,
	decl *ast.FuncDecl,
	lit *ast.FuncLit,
	policy FuncPolicy,
	subst map[*gotypes.TypeParam]gotypes.Type,
	captures []closureCapture,
) error {
	if existing := b.pkg.Func(sym); existing.Valid() && !existing.IsDecl() {
		return nil
	}
	cc := directive.CallConvGo
	var wasmExportName, section, interrupt string
	if decl != nil && decl.Name != nil {
		if fn, ok := b.info.Defs[decl.Name].(*gotypes.Func); ok && fn != nil {
			section = b.funcSection[fn]
			interrupt = b.funcInterrupt[fn]
			if obj := b.lookupObject(fn); obj != nil {
				if section == "" {
					section = obj.Section()
				}
				if interrupt == "" {
					interrupt = obj.Interrupt()
				}
				if ls, ok := obj.LinkSpec(); ok && ls.IsExport {
					if nativeCC, ok := directive.CallConvFromLinkOrigin(ls.Origin); ok {
						cc = nativeCC
					}
					if ls.WasmName != "" {
						wasmExportName = ls.WasmName
					}
				}
			}
		}
	}
	if interrupt != "" {
		cc = directive.CallConvCdecl
	}
	sigID := b.types.lowerFuncSig(sig, cc, decl != nil && decl.Recv != nil, false)
	fl := newFuncLowerer(b, sym, sig, sigID, policy, subst, captures)
	fl.wasmExportName = wasmExportName
	fl.section = section
	fl.interrupt = interrupt
	if decl != nil {
		if decl.Name != nil && decl.Name.Pos().IsValid() {
			fl.funcPos = decl.Name.Pos()
		} else {
			fl.funcPos = decl.Pos()
		}
	} else if lit != nil {
		fl.funcPos = lit.Pos()
	}

	// Go 1.27 compiler intrinsics:
	// - crypto/internal/constanttime.boolToUint8(b bool) uint8
	// - internal/abi.EscapeNonString[T any](v T)
	if sym == "crypto/internal/constanttime.boolToUint8" && len(fl.resTIDs) == 1 {
		p0 := fl.emitInBlock(0, irVal{op: OpParam, typeID: b.types.basic(TypeBool), auxInt: 0, slotID: -1})
		u8 := fl.emit(irVal{op: OpConvert, typeID: fl.resTIDs[0], auxType: fl.resTIDs[0], args: []int{p0}, slotID: -1})
		fl.termRet(u8)
		return fl.finish()
	}
	if sym == "internal/abi.EscapeNonString" || strings.HasPrefix(sym, "internal/abi.EscapeNonString[") {
		fl.termRet()
		return fl.finish()
	}

	var body *ast.BlockStmt
	if decl != nil {
		body = decl.Body
	} else if lit != nil {
		body = lit.Body
	}
	if body != nil {
		fl.endPos = body.Rbrace
		b.indexLocalNamedTypes(body, sym)
		fl.hasDefer = blockContainsDefer(body)
	}

	fl.initParamsAndCaptures(decl, lit)
	if body != nil && fl.blockContainsRangeFuncDefer(body) {
		fl.initDeferChain()
	}

	if body != nil {
		fl.lowerBlockStmt(body)
	}

	// Terminate fall-through block if still open.
	if fl.curBlk >= 0 {
		if fl.hasDefer {
			fl.emitDeferReturn(nil)
		} else if len(fl.namedResults) > 0 {
			vals := make([]int, len(fl.retSlots))
			for i, ptr := range fl.retSlots {
				vals[i] = fl.emitLoad(fl.resTIDs[i], ptr, token.NoPos)
			}
			fl.termRet(vals...)
		} else if len(fl.resTIDs) == 0 {
			fl.termRet()
		} else {
			fl.termUnreachable()
		}
	}

	// Finalize defer return block if created.
	fl.finalizeDeferRetBlock()

	return fl.finish()
}

func newFuncLowerer(
	b *pkgBuilder,
	sym string,
	sig *gotypes.Signature,
	sigID TypeID,
	policy FuncPolicy,
	subst map[*gotypes.TypeParam]gotypes.Type,
	captures []closureCapture,
) *funcLowerer {
	sigT := b.pkg.Type(sigID)
	resTIDs := make([]TypeID, sigT.NumResults())
	for i := range sigT.NumResults() {
		resTIDs[i] = sigT.ResultID(i)
	}
	fl := &funcLowerer{
		b:                 b,
		sym:               sym,
		sig:               sig,
		sigID:             sigID,
		policy:            policy,
		subst:             subst,
		enclosingGenScope: b.curGenScope,
		instTypeArgs:      b.curGenTypeArgs,
		resTIDs:           resTIDs,
		vals:              []*irVal{nil}, // 1-indexed
		varPtr:            make(map[*gotypes.Var]int),
		varSlot:           make(map[*gotypes.Var]int),
		captures:          captures,
		capturePtrs:       make(map[*gotypes.Var]int),
		deferRetBlk:       -1,
		labels:            make(map[string]int),
		zeroCache:         make(map[TypeID]int),
	}
	b0 := fl.newBlock()
	fl.curBlk = b0
	return fl
}

func blockContainsDefer(body *ast.BlockStmt) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found || n == nil {
			return false
		}
		if _, isLit := n.(*ast.FuncLit); isLit {
			return false // Defers inside nested FuncLits belong to the nested FuncLit.
		}
		if _, isDefer := n.(*ast.DeferStmt); isDefer {
			found = true
			return false
		}
		return true
	})
	return found
}

func (fl *funcLowerer) initParamsAndCaptures(decl *ast.FuncDecl, lit *ast.FuncLit) {
	// Capture closure environment FIRST at function entry (before any parameter
	// alloc/heap-alloc or call) so runtime.getClosureCtx reads gTLS.closureCtx
	// immediately on entry and roots the closure env across all entry safepoints.
	if len(fl.captures) > 0 {
		fields := make([]FieldDesc, len(fl.captures))
		for i, cap := range fl.captures {
			fields[i] = FieldDesc{
				Name:   fmt.Sprintf("cap%d", i),
				TypeID: cap.ptrTID,
			}
		}
		envStructTID := fl.b.pkg.AddStructType("", fields)
		envPtrTID := fl.b.types.ptrTo(envStructTID)
		envVal := fl.emit(irVal{
			op:     OpClosureEnv,
			typeID: envPtrTID,
		})
		for i, cap := range fl.captures {
			fieldPtr := fl.emit(irVal{
				op:     OpFieldAddr,
				typeID: fl.b.types.ptrTo(cap.ptrTID),
				args:   []int{envVal},
				auxInt: int64(i),
			})
			cellPtr := fl.emitLoad(cap.ptrTID, fieldPtr, token.NoPos)
			fl.capturePtrs[cap.v] = cellPtr
			fl.varPtr[cap.v] = cellPtr
		}
	}

	sigT := fl.b.pkg.Type(fl.sigID)
	paramIdx := 0

	// Helper to bind a parameter *gotypes.Var to a local stack slot initialized with OpParam.
	bindParam := func(v *gotypes.Var, tid TypeID, goType gotypes.Type) {
		pPos := token.NoPos
		if v != nil {
			pPos = v.Pos()
		}
		pVal := fl.emitInBlock(0, irVal{
			op:     OpParam,
			typeID: tid,
			auxInt: int64(paramIdx),
			pos:    pPos,
		})
		argIdx := int32(paramIdx + 1)
		paramIdx++
		if v == nil || v.Name() == "" || v.Name() == "_" {
			return
		}
		slotPtr := fl.allocLocalVar(v, tid, goType, false)
		sid := -1
		if s, ok := fl.varSlot[v]; ok {
			sid = s
			fl.slots[s].isParam = true
		}
		fl.paramDecls = append(fl.paramDecls, paramDeclInfo{
			name:     v.Name(),
			tid:      tid,
			argIdx:   argIdx,
			pos:      pPos,
			paramVal: pVal,
			slotID:   sid,
		})
		fl.emitStore(slotPtr, pVal, pPos)
	}

	// Receiver (if method declaration).
	if decl != nil && decl.Recv != nil && fl.sig.Recv() != nil {
		recvVar := fl.sig.Recv()
		if len(decl.Recv.List) > 0 && len(decl.Recv.List[0].Names) > 0 {
			if dv, ok := fl.b.info.Defs[decl.Recv.List[0].Names[0]].(*gotypes.Var); ok && dv != nil {
				recvVar = dv
			}
		}
		rt := fl.substType(fl.sig.Recv().Type())
		bindParam(recvVar, sigT.ParamID(paramIdx), rt)
	}

	// Function parameters (bind AST param idents so info.Uses hits exact *gotypes.Var).
	var astParams []*ast.Field
	if decl != nil && decl.Type != nil && decl.Type.Params != nil {
		astParams = decl.Type.Params.List
	} else if lit != nil && lit.Type != nil && lit.Type.Params != nil {
		astParams = lit.Type.Params.List
	}
	sigParams := fl.sig.Params()
	sigPIdx := 0
	for _, field := range astParams {
		if len(field.Names) == 0 {
			if paramIdx < sigT.NumParams() && sigParams != nil && sigPIdx < sigParams.Len() {
				pt := fl.substType(sigParams.At(sigPIdx).Type())
				bindParam(nil, sigT.ParamID(paramIdx), pt)
			}
			sigPIdx++
			continue
		}
		for _, ident := range field.Names {
			if paramIdx >= sigT.NumParams() {
				break
			}
			var pv *gotypes.Var
			if dv, ok := fl.b.info.Defs[ident].(*gotypes.Var); ok {
				pv = dv
			} else if sigParams != nil && sigPIdx < sigParams.Len() {
				pv = sigParams.At(sigPIdx)
			}
			var pt gotypes.Type
			if sigParams != nil && sigPIdx < sigParams.Len() {
				pt = fl.substType(sigParams.At(sigPIdx).Type())
			} else if pv != nil {
				pt = fl.substType(pv.Type())
			}
			bindParam(pv, sigT.ParamID(paramIdx), pt)
			sigPIdx++
		}
	}

	// Named results (and synthetic return slots when defer is present).
	var astResults []*ast.Field
	if decl != nil && decl.Type != nil && decl.Type.Results != nil {
		astResults = decl.Type.Results.List
	} else if lit != nil && lit.Type != nil && lit.Type.Results != nil {
		astResults = lit.Type.Results.List
	}
	hasNamed := false
	for _, field := range astResults {
		if len(field.Names) > 0 {
			hasNamed = true
			break
		}
	}
	sigResults := fl.sig.Results()
	if hasNamed || fl.hasDefer {
		fl.retSlots = make([]int, len(fl.resTIDs))
		if hasNamed {
			fl.namedResults = make([]*gotypes.Var, len(fl.resTIDs))
		}
		ri := 0
		for _, field := range astResults {
			if len(field.Names) == 0 {
				if ri < len(fl.resTIDs) {
					rt := fl.substType(sigResults.At(ri).Type())
					fl.retSlots[ri] = fl.allocAnonSlot(fl.resTIDs[ri], rt)
					ri++
				}
				continue
			}
			for _, ident := range field.Names {
				if ri >= len(fl.resTIDs) {
					break
				}
				rt := fl.substType(sigResults.At(ri).Type())
				if dv, ok := fl.b.info.Defs[ident].(*gotypes.Var); ok && dv != nil && ident.Name != "_" {
					fl.namedResults[ri] = dv
					fl.retSlots[ri] = fl.allocLocalVar(dv, fl.resTIDs[ri], rt, true)
					if fl.hasDefer {
						if sid, ok := fl.varSlot[dv]; ok {
							fl.slots[sid].promotable = false
						}
					}
				} else {
					fl.retSlots[ri] = fl.allocAnonSlot(fl.resTIDs[ri], rt)
				}
				ri++
			}
		}
	}
}

func (fl *funcLowerer) recordBoxedConcrete(tid TypeID, t gotypes.Type) {
	if t == nil {
		return
	}
	if fl.boxedConcreteSeen == nil {
		fl.boxedConcreteSeen = make(map[TypeID]bool, 4)
	}
	if fl.boxedConcreteSeen[tid] {
		return
	}
	fl.boxedConcreteSeen[tid] = true
	fl.boxedConcretes = append(fl.boxedConcretes, t)
}

func (fl *funcLowerer) emitToPackage() error {
	if len(fl.boxedConcretes) > 0 {
		fl.b.funcBoxedConcretes[fl.sym] = append(fl.b.funcBoxedConcretes[fl.sym], fl.boxedConcretes...)
	}
	fb := fl.b.pkg.NewFuncBuilder(fl.sym, fl.sigID)
	fb.SetPolicy(fl.policy)
	if fl.funcPos.IsValid() {
		fb.SetLoc(fl.b.resolvePos(fl.funcPos))
	}
	if fl.wasmExportName != "" {
		fb.SetWasmExport(fl.wasmExportName)
	}
	if fl.section != "" {
		fb.SetSection(fl.section)
	}
	if fl.interrupt != "" {
		fb.SetInterrupt(fl.interrupt)
	}

	nBlocks := len(fl.blocks)
	for range nBlocks {
		fb.AddBlock()
	}

	// Wire cross-linked CFG edges matching fl.blocks[b].preds / succs.
	for bi, blk := range fl.blocks {
		bd := &fb.rec.blocks[bi]
		bd.kind = blk.kind
		bd.swCases = slices.Clone(blk.swCases)
		bd.preds = make([]Edge, len(blk.preds))
		for pi, pe := range blk.preds {
			bd.preds[pi] = Edge{b: ssa.BlockID(pe.from), i: pe.succSlot}
		}
		bd.succs = make([]Edge, len(blk.succs))
		for si, succ := range blk.succs {
			predIdx := -1
			for pi, pe := range fl.blocks[succ].preds {
				if pe.from == bi && pe.succSlot == si {
					predIdx = pi
					break
				}
			}
			bd.succs[si] = Edge{b: ssa.BlockID(succ), i: predIdx}
		}
	}

	// Pass 1: Assign dense GoIR ValueIDs to all live values (ordering InitMem, Param, Phi prefix cleanly).
	valMap := make([]ssa.ValueID, len(fl.vals))
	liveOrdered := make([][]int, nBlocks)
	fb.ensureValueZero()

	for bi, blk := range fl.blocks {
		var prefix, body []int
		for _, vid := range blk.values {
			v := fl.vals[vid]
			if v.dead {
				continue
			}
			if v.op == OpInitMem || v.op == OpParam || v.op == OpPhi {
				prefix = append(prefix, vid)
			} else {
				body = append(body, vid)
			}
		}
		// Keep OpInitMem before OpParam before OpPhi inside the prefix.
		slices.SortStableFunc(prefix, func(a, b int) int {
			rank := func(op Op) int {
				switch op {
				case OpInitMem:
					return 0
				case OpParam:
					return 1
				default:
					return 2
				}
			}
			return cmp.Compare(rank(fl.vals[a].op), rank(fl.vals[b].op))
		})
		ordered := append(prefix, body...)
		liveOrdered[bi] = ordered
		for _, vid := range ordered {
			newID := ssa.ValueID(len(fb.rec.values))
			valMap[vid] = newID
			fb.rec.values = append(fb.rec.values, valueData{id: newID})
		}
	}

	// Pass 2: Populate every valueData, operand arena, and block control slice.
	for bi, ordered := range liveOrdered {
		bd := &fb.rec.blocks[bi]
		bd.values = make([]ssa.ValueID, len(ordered))
		for i, vid := range ordered {
			v := fl.vals[vid]
			newID := valMap[vid]
			bd.values[i] = newID

			var argOff uint32
			if len(v.args) > 0 {
				argOff = uint32(len(fb.rec.args))
				for _, a := range v.args {
					fb.rec.args = append(fb.rec.args, valMap[a])
				}
			}
			var memID ssa.ValueID
			if v.mem != 0 {
				memID = valMap[v.mem]
			}
			fb.rec.values[newID] = valueData{
				id:      newID,
				blockID: ssa.BlockID(bi),
				op:      v.op,
				typeID:  v.typeID,
				mem:     memID,
				argOff:  argOff,
				argLen:  uint16(len(v.args)),
				flags:   v.flags,
				auxInt:  v.auxInt,
				auxSym:  v.auxSym,
				auxType: v.auxType,
				loc:     fl.b.resolvePos(v.pos),
			}
		}

		blk := fl.blocks[bi]
		if blk.termPos.IsValid() {
			bd.termLoc = fl.b.resolvePos(blk.termPos)
		}
		if len(blk.controls) > 0 {
			bd.controls = make([]ssa.ValueID, len(blk.controls))
			for i, ctrl := range blk.controls {
				bd.controls[i] = valMap[ctrl]
			}
		}
	}

	// Attach logical Go parameter and local variable debug metadata.
	var dbgVars []VarDebug
	for _, pd := range fl.paramDecls {
		loc := fl.b.resolvePos(pd.pos)
		if pd.slotID >= 0 && pd.slotID < len(fl.slots) {
			s := fl.slots[pd.slotID]
			if !fl.vals[s.ptrVal].dead && valMap[s.ptrVal] != ssa.NoValue {
				dbgVars = append(dbgVars, VarDebug{
					Name:    pd.name,
					TypeID:  pd.tid,
					ArgIdx:  pd.argIdx,
					Loc:     loc,
					ValueID: valMap[s.ptrVal],
					IsAddr:  true,
				})
				continue
			}
		}
		if pd.paramVal > 0 && !fl.vals[pd.paramVal].dead && valMap[pd.paramVal] != ssa.NoValue {
			dbgVars = append(dbgVars, VarDebug{
				Name:    pd.name,
				TypeID:  pd.tid,
				ArgIdx:  pd.argIdx,
				Loc:     loc,
				ValueID: valMap[pd.paramVal],
				IsAddr:  false,
			})
		}
	}
	for _, s := range fl.slots {
		if s.isParam || s.name == "" || s.name == "_" {
			continue
		}
		loc := fl.b.resolvePos(s.declPos)
		if !fl.vals[s.ptrVal].dead && valMap[s.ptrVal] != ssa.NoValue {
			dbgVars = append(dbgVars, VarDebug{
				Name:    s.name,
				TypeID:  s.elemType,
				ArgIdx:  0,
				Loc:     loc,
				ValueID: valMap[s.ptrVal],
				IsAddr:  true,
			})
		} else if s.promotedVal > 0 && s.promotedVal < len(fl.vals) && !fl.vals[s.promotedVal].dead && valMap[s.promotedVal] != ssa.NoValue {
			dbgVars = append(dbgVars, VarDebug{
				Name:    s.name,
				TypeID:  s.elemType,
				ArgIdx:  0,
				Loc:     loc,
				ValueID: valMap[s.promotedVal],
				IsAddr:  false,
			})
		}
	}
	if len(dbgVars) > 0 {
		fb.SetVars(dbgVars)
	}

	if fl.hasDefer && len(fl.namedResults) > 0 {
		var retSlots []ssa.ValueID
		hasAny := false
		for i, nv := range fl.namedResults {
			if nv != nil && i < len(fl.retSlots) {
				ptrIR := fl.retSlots[i]
				if ptrIR != 0 && !fl.vals[ptrIR].dead && valMap[ptrIR] != ssa.NoValue {
					if retSlots == nil {
						retSlots = make([]ssa.ValueID, len(fl.resTIDs))
					}
					retSlots[i] = valMap[ptrIR]
					hasAny = true
				}
			}
		}
		if hasAny {
			fb.SetResultSlots(retSlots)
		}
	}

	if existing := fl.b.pkg.Func(fb.Sym()); existing.Valid() && existing.IsDecl() {
		fl.b.pkg.ReplaceFunc(fb)
	} else {
		fl.b.pkg.AddFunc(fb)
	}
	return nil
}
