package goir

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func sortedKeys(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func sortedFuncSigTargets(m map[FuncSigTarget]struct{}) []FuncSigTarget {
	if len(m) == 0 {
		return nil
	}
	out := make([]FuncSigTarget, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.SortFunc(out, func(a, b FuncSigTarget) int {
		return cmp.Or(cmp.Compare(a.SigKey, b.SigKey), cmp.Compare(a.TargetSym, b.TargetSym))
	})
	return out
}

// CanonicalFuncSigKey returns a package-independent canonical signature key
// for a Go function type, ignoring any outer named function type so Go
// conversions (e.g. http.HandlerFunc <-> func(ResponseWriter, *Request)) share
// one indirect-call partition. Returns "" for invalid or non-Go-function types.
func CanonicalFuncSigKey(t Type) string {
	return canonicalFuncSigKeyFrom(t, false)
}

// CanonicalFuncSigKeySkipRecv returns the canonical signature key for a
// concrete method signature with its receiver parameter (Param(0)) omitted,
// matching the receiverless method value signature returned by reflect.Value.Method(i).Type().
func CanonicalFuncSigKeySkipRecv(t Type) string {
	return canonicalFuncSigKeyFrom(t, true)
}

func canonicalFuncSigKeyFrom(t Type, skipRecv bool) string {
	if !t.Valid() || t.Kind() != TypeFunc || t.IsNativeFunc() {
		return ""
	}
	if skipRecv && t.NumParams() < 1 {
		return ""
	}
	var sb strings.Builder
	var active []TypeID
	var writeType func(ct Type)
	writeFuncBody := func(ft Type, startParam int) {
		sb.WriteString("func(")
		for i := startParam; i < ft.NumParams(); i++ {
			if i > startParam {
				sb.WriteByte(',')
			}
			if ft.IsVariadic() && i == ft.NumParams()-1 {
				sb.WriteString("...")
			}
			writeType(ft.Param(i))
		}
		sb.WriteString(")->(")
		for i := range ft.NumResults() {
			if i > 0 {
				sb.WriteByte(',')
			}
			writeType(ft.Result(i))
		}
		sb.WriteByte(')')
	}
	writeType = func(ct Type) {
		if !ct.Valid() {
			sb.WriteString("<invalid>")
			return
		}
		if name := ct.Name(); name != "" {
			sb.WriteString(name)
			return
		}
		for i := len(active) - 1; i >= 0; i-- {
			if active[i] == ct.ID() {
				fmt.Fprintf(&sb, "@%d", len(active)-i)
				return
			}
		}
		active = append(active, ct.ID())
		defer func() { active = active[:len(active)-1] }()
		switch ct.Kind() {
		case TypePointer:
			sb.WriteByte('*')
			writeType(ct.Elem())
		case TypeSlice:
			sb.WriteString("[]")
			writeType(ct.Elem())
		case TypeArray:
			fmt.Fprintf(&sb, "[%d]", ct.ArrayLen())
			writeType(ct.Elem())
		case TypeMap:
			sb.WriteString("map[")
			writeType(ct.Key())
			sb.WriteByte(']')
			writeType(ct.Elem())
		case TypeChan:
			switch ct.ChanDir() {
			case 1:
				sb.WriteString("<-chan ")
			case 2:
				sb.WriteString("chan<- ")
			default:
				sb.WriteString("chan ")
			}
			writeType(ct.Elem())
		case TypeStruct:
			sb.WriteString("struct{")
			pkgPath := ""
			if ct.pkg != nil {
				pkgPath = ct.pkg.pkgPath
			}
			for i := range ct.NumFields() {
				if i > 0 {
					sb.WriteByte(';')
				}
				fld := ct.Field(i)
				if fld.Embedded {
					sb.WriteByte('!')
				}
				if np := normalizeIdentPkg(fld.Name, fld.PkgPath, pkgPath); np != "" {
					sb.WriteString(np)
					sb.WriteByte('.')
				}
				sb.WriteString(fld.Name)
				sb.WriteByte(' ')
				writeType(ct.FieldType(i))
				if fld.Tag != "" {
					fmt.Fprintf(&sb, " %q", fld.Tag)
				}
			}
			sb.WriteByte('}')
		case TypeInterface:
			if ct.IsEmptyInterface() {
				sb.WriteString("any")
				return
			}
			sb.WriteString("interface{")
			pkgPath := ""
			if ct.pkg != nil {
				pkgPath = ct.pkg.pkgPath
			}
			for i := range ct.NumMethods() {
				if i > 0 {
					sb.WriteByte(';')
				}
				m := ct.Method(i)
				if np := normalizeIdentPkg(m.Name, m.PkgPath, pkgPath); np != "" {
					sb.WriteString(np)
					sb.WriteByte('.')
				}
				sb.WriteString(m.Name)
				writeFuncBody(ct.MethodSig(i), 0)
			}
			sb.WriteByte('}')
		case TypeFunc:
			if ct.IsNativeFunc() {
				fmt.Fprintf(&sb, "cfunc(%d)", ct.CallConv())
			}
			writeFuncBody(ct, 0)
		case TypeVector:
			fmt.Fprintf(&sb, "vec<%d,", ct.ArrayLen())
			writeType(ct.Elem())
			sb.WriteByte('>')
		default:
			sb.WriteString(ct.Kind().String())
		}
	}
	startParam := 0
	if skipRecv {
		startParam = 1
	}
	writeFuncBody(t, startParam)
	return sb.String()
}

// detectFactoryReturnType checks whether every constant-reachable BlockRet of f
// returns nil or a bounded set of concrete OpMakeIface / direct factory OpCall
// sources into return slot 0 (e.g. `New() Reader` -> `*pkg.Impl`, `toType` ->
// `*reflect.rtype`, `TypeOf` -> `call:reflect.toType`), ignoring statically-dead
// constant branches such as `if boring.Enabled`.
func detectFactoryReturnType(p *Package, f Func) string {
	sig := f.Sig()
	if sig.NumResults() == 0 || sig.Result(0).Kind() != TypeInterface {
		return ""
	}
	live := ConstReachableBlocks(f)
	var sources []string
	var visit func(v Value, seen map[ssa.ValueID]bool) bool
	addSource := func(src string) bool {
		if src == "" {
			return false
		}
		for _, ex := range sources {
			if ex == src {
				return true
			}
		}
		if len(sources) >= 4 {
			return false
		}
		sources = append(sources, src)
		return true
	}
	visit = func(v Value, seen map[ssa.ValueID]bool) bool {
		for v.Valid() {
			if v.Op() == OpConvert && v.NumArgs() == 1 && v.Arg(0).Type().Kind() == TypeInterface {
				v = v.Arg(0)
				continue
			}
			if v.Op() == OpSelectN && v.AuxInt() == 0 && v.NumArgs() == 1 {
				v = v.Arg(0)
				continue
			}
			break
		}
		if !v.Valid() {
			return false
		}
		switch v.Op() {
		case OpConstNil, OpConstZero:
			return true
		case OpMakeIface:
			if !p.validTypeID(v.AuxType()) {
				return false
			}
			ct := p.Type(v.AuxType())
			if ct.Kind() == TypeInterface {
				return false
			}
			return addSource(ct.String())
		case OpCall:
			callee := v.SymName()
			if callee == "" || callee == f.Sym() {
				return false
			}
			return addSource("call:" + callee)
		case OpPhi:
			if seen == nil {
				seen = make(map[ssa.ValueID]bool, 8)
			}
			if seen[v.ID()] {
				return true
			}
			seen[v.ID()] = true
			for ai := range v.NumArgs() {
				if !visit(v.Arg(ai), seen) {
					return false
				}
			}
			return true
		default:
			return false
		}
	}

	foundRet := false
	for bi := range f.NumBlocks() {
		if !live[bi] {
			continue
		}
		blk := f.BlockAt(bi)
		if blk.Kind() != BlockRet || blk.NumControls() == 0 {
			continue
		}
		foundRet = true
		if !visit(f.Value(blk.Control(0)), nil) {
			return ""
		}
	}
	if !foundRet || len(sources) == 0 {
		return ""
	}
	if len(sources) == 1 {
		return sources[0]
	}
	slices.Sort(sources)
	return strings.Join(sources, "|")
}

// resolveLocalIfaceGlobalOrFactory resolves an OpIfaceCall receiver to either:
//   - an unexported interface global symbol (immutable global resolution),
//   - "type:<ConcreteRecv>" when every non-nil def is a local OpMakeIface of the
//     same concrete type, or
//   - "call:<FactorySym>" when every non-nil def is a direct call to the same
//     factory function (resolved to a concrete receiver by IPA).
func resolveLocalIfaceGlobalOrFactory(p *Package, f Func, v Value) string {
	if gSym := resolveLocalUnexportedIfaceGlobal(v); gSym != "" {
		return gSym
	}
	var common string
	var resolveOne func(cur Value, depth int, seen map[ssa.ValueID]bool) (string, bool)
	resolveOne = func(cur Value, depth int, seen map[ssa.ValueID]bool) (string, bool) {
		for cur.Valid() {
			if cur.Op() == OpConvert && cur.NumArgs() == 1 && cur.Arg(0).Type().Kind() == TypeInterface {
				cur = cur.Arg(0)
				continue
			}
			if cur.Op() == OpSelectN && cur.AuxInt() == 0 && cur.NumArgs() == 1 {
				cur = cur.Arg(0)
				continue
			}
			break
		}
		if !cur.Valid() {
			return "", false
		}
		switch cur.Op() {
		case OpConstNil, OpConstZero:
			return "", true
		case OpMakeIface:
			if !p.validTypeID(cur.AuxType()) {
				return "", false
			}
			ct := p.Type(cur.AuxType())
			if ct.Kind() == TypeInterface {
				return "", false
			}
			name := ct.String()
			if name == "" {
				return "", false
			}
			return "type:" + name, true
		case OpCall:
			sym := cur.SymName()
			if sym == "" {
				return "", false
			}
			return "call:" + sym, true
		case OpIfaceCall:
			if depth >= 2 || cur.NumArgs() == 0 {
				return "", false
			}
			slot, _ := ifaceCallSlotInfo(cur)
			if slot == "" {
				return "", false
			}
			inner, ok := resolveOne(cur.Arg(0), depth+1, nil)
			if !ok || inner == "" {
				return "", false
			}
			return "icall:" + inner + "\x1f" + slot, true
		case OpPhi:
			if seen == nil {
				seen = make(map[ssa.ValueID]bool, 8)
			}
			if seen[cur.ID()] {
				return "", true
			}
			seen[cur.ID()] = true
			var phiCommon string
			for ai := range cur.NumArgs() {
				cand, ok := resolveOne(cur.Arg(ai), depth, seen)
				if !ok {
					return "", false
				}
				if cand == "" {
					continue
				}
				if phiCommon == "" {
					phiCommon = cand
				} else if phiCommon != cand {
					return "", false
				}
			}
			return phiCommon, true
		default:
			return "", false
		}
	}
	cand, ok := resolveOne(v, 0, nil)
	if !ok {
		return ""
	}
	common = cand
	return common
}

func typeMayPanicAlg(t Type) bool {
	if !t.Valid() {
		return false
	}
	switch t.Kind() {
	case TypeInterface:
		return true
	case TypeArray, TypeVector:
		return t.ArrayLen() > 0 && typeMayPanicAlg(t.Elem())
	case TypeStruct:
		for i := range t.NumFields() {
			if t.Field(i).Name != "_" && typeMayPanicAlg(t.FieldType(i)) {
				return true
			}
		}
	}
	return false
}

// NonPanicRuntimeSyms returns a copy of the audited AttrNoPanic runtime and
// compiler-lowered stdlib helper symbols (rtcontract.NoPanicRuntimeSyms).
// Bodyless declaration summarization in build_summary.go consults the broader
// rtcontract.IsNoPanicDecl(sym, wordSize), which also admits AttrReadOnly
// assembly helpers and word-size-eligible hardware intrinsics.
func NonPanicRuntimeSyms() []string {
	return rtcontract.NoPanicRuntimeSyms()
}

// valueLocalMayNilFault reports whether a single GoIR instruction can lower to
// an implicit page-0 hardware nil-check fault on targets that support it.
func valueLocalMayNilFault(v Value) bool {
	if v.HasFlag(FlagNonNil) {
		return false
	}
	switch v.Op() {
	case OpNilCheck:
		if v.NumArgs() == 0 {
			return false
		}
		k := v.Arg(0).Type().Kind()
		return k == TypePointer || k == TypeUnsafePtr
	case OpCallIndirect:
		return !v.HasFlag(FlagDirectCall) && v.NumArgs() > 0 && !v.Arg(0).Type().IsNativeFunc()
	case OpIfaceCall:
		return true
	}
	return false
}

// valueLocalMayPanic reports whether a single GoIR instruction can directly
// initiate a Go panic / DWARF unwind (excluding transitive calls handled by IPA).
func valueLocalMayPanic(p *Package, f Func, v Value) bool {
	switch v.Op() {
	case OpPanic:
		return true
	case OpBoundsCheck, OpSliceBoundsCheck:
		return !v.HasFlag(FlagInBounds) && !(p.PkgPath() == "runtime" && f.IsNoSplit())
	case OpNilCheck:
		return !v.HasFlag(FlagNonNil) && !(p.PkgPath() == "runtime" && f.IsNoSplit())
	case OpTypeAssert:
		nData := 0
		if v.Type().IsTuple() {
			for i := range v.Type().NumTupleElems() {
				if !v.Type().TupleElem(i).IsMemory() {
					nData++
				}
			}
		} else if !v.Type().IsMemory() && v.Type().Kind() != TypeVoid {
			nData = 1
		}
		return nData < 2
	case OpMakeIface:
		if v.NumArgs() >= 1 {
			srcT := v.Arg(0).Type()
			if v.AuxType() != 0 && p.validTypeID(v.AuxType()) {
				srcT = p.Type(v.AuxType())
			}
			dstT := v.Type()
			if dstT.IsTuple() && dstT.NumTupleElems() > 0 {
				dstT = dstT.TupleElem(0)
			}
			if srcT.Kind() == TypeInterface && dstT.Kind() == TypeInterface &&
				!dstT.IsEmptyInterface() && !srcT.Identical(dstT) {
				return true
			}
		}
		return false
	case OpDiv, OpRem:
		if isIntKind(v.Type().Kind()) && v.NumArgs() >= 2 {
			y := v.Arg(1)
			return !(y.Op() == OpConstInt && constIntNonZeroForType(y.AuxInt(), v.Type()))
		}
		return false
	case OpShl, OpShr:
		if v.NumArgs() >= 2 {
			y := v.Arg(1)
			if isSignedIntKind(y.Type().Kind()) {
				return !(y.Op() == OpConstInt && signExtendIntForType(y.AuxInt(), y.Type()) >= 0)
			}
		}
		return false
	case OpSliceMake:
		if v.NumArgs() >= 2 {
			arg0K := v.Arg(0).Type().Kind()
			if arg0K == TypePointer || arg0K == TypeUnsafePtr {
				return false
			}
			lenV := v.Arg(0)
			capV := v.Arg(1)
			if lenV.Op() == OpConstInt && capV.Op() == OpConstInt &&
				lenV.AuxInt() >= 0 && lenV.AuxInt() <= capV.AuxInt() {
				return false
			}
		}
		return true
	case OpSliceAppend, OpStringConcat, OpMapMake, OpMapAssign, OpMapDelete, OpMapClear:
		return true
	case OpMapLookup:
		if v.NumArgs() >= 1 && v.Arg(0).Type().Kind() == TypeMap {
			return !IsFastNoUnwindMapLookup(v.Arg(0).Type())
		}
		return false
	case OpChanMake, OpChanSend, OpChanClose, OpChanSelect:
		return true
	case OpCmpEQ, OpCmpNE:
		if v.NumArgs() >= 1 {
			t := v.Arg(0).Type()
			if v.NumArgs() >= 2 && t.Kind() == TypeInterface && (isNilConstVal(v.Arg(0)) || isNilConstVal(v.Arg(1))) {
				return false
			}
			return typeMayPanicAlg(t)
		}
		return false
	case OpConvert:
		if v.NumArgs() >= 1 {
			srcT := v.Arg(0).Type()
			dstT := v.Type()
			if dstT.IsTuple() && dstT.NumTupleElems() > 0 {
				dstT = dstT.TupleElem(0)
			}
			if srcT.Kind() == TypeSlice {
				if dstT.Kind() == TypeArray && dstT.ArrayLen() > 0 {
					return true
				}
				if dstT.Kind() == TypePointer && dstT.Elem().Kind() == TypeArray && dstT.Elem().ArrayLen() > 0 {
					return true
				}
				if dstT.Kind() == TypeString && srcT.Elem().Kind() == TypeInt32 {
					return true
				}
			}
			if srcT.Kind() == TypeString && dstT.Kind() == TypeSlice && dstT.Elem().Kind() == TypeInt32 {
				return true
			}
		}
		return false
	case OpForeignCall:
		if rtcontract.IsDirectPanicSym(v.SymName()) {
			return true
		}
		return !v.HasFlag(FlagNonBlock)
	case OpIntrinsic:
		return true
	case OpCall:
		sym := v.SymName()
		return rtcontract.IsDirectPanicSym(sym) || rtcontract.IntrinsicMayPanic(sym)
	case OpDeferPush:
		return v.SymName() == ""
	}
	return false
}

func unwrapCallTargetVal(v Value) Value {
	for v.Valid() {
		switch v.Op() {
		case OpConvert:
			if v.NumArgs() == 1 && v.Type().Kind() == v.Arg(0).Type().Kind() &&
				(v.Type().Kind() == TypeFunc || v.Type().Kind() == TypeInterface) {
				v = v.Arg(0)
				continue
			}
		case OpSelectN:
			if !v.IsMemory() && v.AuxInt() == 0 && v.NumArgs() == 1 {
				src := v.Arg(0)
				if src.Op() == OpMakeClosure || src.Op() == OpMakeIface {
					v = src
					continue
				}
			}
		}
		return v
	}
	return v
}

func isNilConstVal(v Value) bool {
	return v.Valid() && (v.Op() == OpConstNil || v.Op() == OpConstZero)
}

// isLocalNonNilCallTarget reports whether an OpCallIndirect or OpIfaceCall
// receiver/callee target in blk is locally proven non-nil (static func/closure,
// concrete OpMakeIface, comma-ok OpTypeAssert true branch, or dominating
// target != nil guard on the same SSA value).
func isLocalNonNilCallTarget(p *Package, f Func, blk Block, target Value, dom **ssa.DomTree, predCount *[]int) bool {
	if !target.Valid() {
		return false
	}
	base := unwrapCallTargetVal(target)
	switch base.Op() {
	case OpFuncAddr, OpMakeClosure:
		return true
	case OpMakeIface:
		var srcT Type
		if base.AuxType() != 0 && p != nil && p.validTypeID(base.AuxType()) {
			srcT = p.Type(base.AuxType())
		} else if base.NumArgs() >= 1 {
			srcT = base.Arg(0).Type()
		}
		if srcT.Valid() && srcT.Kind() != TypeInterface {
			return true
		}
	}
	if f.NumBlocks() <= 1 {
		return false
	}
	if *dom == nil {
		*dom = f.DomTree()
	}
	if *predCount == nil {
		counts := make([]int, f.NumBlocks())
		for _, bid := range (*dom).RPO() {
			b := f.Block(bid)
			for si := range b.NumSuccs() {
				s := b.Succ(si)
				if int(s) >= 0 && int(s) < len(counts) {
					counts[s]++
				}
			}
		}
		*predCount = counts
	}
	dt := *dom
	counts := *predCount
	matchesTarget := func(v Value) bool {
		if !v.Valid() {
			return false
		}
		if v.ID() == target.ID() || v.ID() == base.ID() {
			return true
		}
		u := unwrapCallTargetVal(v)
		return u.Valid() && (u.ID() == target.ID() || u.ID() == base.ID())
	}
	cur := blk.id
	for cur != ssa.NoBlock {
		parent := dt.IDom(cur)
		if parent == ssa.NoBlock || parent == cur {
			break
		}
		if int(cur) >= 0 && int(cur) < len(counts) && counts[cur] == 1 {
			pBlk := f.Block(parent)
			if pBlk.Kind() == BlockIf && pBlk.NumControls() >= 1 && pBlk.NumSuccs() >= 2 {
				isTrue := pBlk.Succ(0) == cur && pBlk.Succ(1) != cur
				isFalse := pBlk.Succ(1) == cur && pBlk.Succ(0) != cur
				if isTrue || isFalse {
					cond := f.Value(pBlk.Control(0))
					for cond.Valid() && cond.Op() == OpNot && cond.NumArgs() == 1 {
						isTrue = !isTrue
						isFalse = !isFalse
						cond = cond.Arg(0)
					}
					if isTrue && cond.Valid() && cond.Op() == OpSelectN && !cond.IsMemory() && cond.AuxInt() == 1 && cond.NumArgs() == 1 {
						ta := cond.Arg(0)
						if ta.Valid() && ta.Op() == OpTypeAssert &&
							base.Op() == OpSelectN && !base.IsMemory() && base.AuxInt() == 0 && base.NumArgs() == 1 && base.ArgID(0) == ta.ID() {
							return true
						}
					}
					if cond.Valid() && cond.NumArgs() == 2 && ((isTrue && cond.Op() == OpCmpNE) || (isFalse && cond.Op() == OpCmpEQ)) {
						if (isNilConstVal(cond.Arg(0)) && matchesTarget(cond.Arg(1))) ||
							(isNilConstVal(cond.Arg(1)) && matchesTarget(cond.Arg(0))) {
							return true
						}
					}
				}
			}
		}
		cur = parent
	}
	return false
}
