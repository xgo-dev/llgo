package ipa

import (
	"go/token"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
)

// isReflectCallableMethod reports whether fs is a concrete exported method that
// dynamic reflection (Value.Method / MethodByName / Methods or Type.Method)
// could invoke when a.allMTActivated is true.
func (a *analyzeState) isReflectCallableMethod(fs *goir.FuncSummary) bool {
	if fs == nil || fs.IsDecl || fs.NoInterface {
		return false
	}
	_, mname, ok := parseDefinedMethodSym(fs.Sym)
	if !ok || !token.IsExported(mname) {
		return false
	}
	if !a.pf.closedTypeDomain || a.pf.caps.UsesDirectTypeLinks {
		return true
	}
	if nk, ok := methodRecvNamedKey(fs.Sym); ok {
		return a.pf.visibleTypes[nk] || a.pf.visibleTypes["*"+nk]
	}
	return true
}

// userCallsReflectFuncOf reports whether any reachable code outside reflect's
// own Type.Method / MethodByName / Methods helpers calls or references
// reflect.FuncOf.
func (a *analyzeState) userCallsReflectFuncOf() bool {
	if !a.funcReachable["reflect.FuncOf"] {
		return false
	}
	for sym := range a.funcReachable {
		switch sym {
		case "(*reflect.rtype).Method", "(*reflect.rtype).MethodByName",
			"(*reflect.rtype).Methods", "(*reflect.rtype).Methods$func1",
			"(*reflect.interfaceType).Method", "(*reflect.interfaceType).MethodByName",
			"reflect.FuncOf":
			continue
		}
		rec, ok := a.funcBySym[sym]
		if !ok {
			continue
		}
		if slices.Contains(rec.fs.DirectCalls, "reflect.FuncOf") ||
			slices.Contains(rec.fs.DataRefs, "reflect.FuncOf") {
			return true
		}
	}
	for _, pkgPath := range a.sortedPkgPaths {
		if !a.pkgReachable[pkgPath] {
			continue
		}
		r := a.pkgByPath[pkgPath].Reach
		if r == nil {
			continue
		}
		if slices.Contains(r.AsmRefs, "reflect.FuncOf") {
			return true
		}
		for gSym, list := range r.GlobalFuncValSigs {
			if !a.symReachable[gSym] {
				continue
			}
			for _, fvt := range list {
				if fvt.TargetSym == "reflect.FuncOf" {
					return true
				}
			}
		}
	}
	return false
}

// isMakeFuncAddressTaken reports whether reflect.MakeFunc is referenced as a
// value (DataRefs, FuncValSigs, ScopedFuncValSigs, GlobalFuncValSigs, AsmRefs)
// rather than invoked solely via direct OpCall sites.
func (a *analyzeState) isMakeFuncAddressTaken(reachFuncs []funcRecord) bool {
	for _, rec := range reachFuncs {
		fs := rec.fs
		if slices.Contains(fs.DataRefs, "reflect.MakeFunc") {
			return true
		}
		for _, fvt := range fs.FuncValSigs {
			if fvt.TargetSym == "reflect.MakeFunc" {
				return true
			}
		}
		for _, sv := range fs.ScopedFuncValSigs {
			if sv.TargetSym == "reflect.MakeFunc" {
				return true
			}
		}
	}
	for _, pkgPath := range a.sortedPkgPaths {
		if !a.pkgReachable[pkgPath] {
			continue
		}
		r := a.pkgByPath[pkgPath].Reach
		if r == nil {
			continue
		}
		if slices.Contains(r.AsmRefs, "reflect.MakeFunc") {
			return true
		}
		for gSym, list := range r.GlobalFuncValSigs {
			if !a.symReachable[gSym] {
				continue
			}
			for _, fvt := range list {
				if fvt.TargetSym == "reflect.MakeFunc" {
					return true
				}
			}
		}
	}
	return false
}

// markMakeFuncUnknownSigs marks every canonical indirect-call signature in idx
// that reachable reflect.MakeFunc can soundly produce at runtime as unknown
// (forcing conservative MaySuspend, MayPanic, MayAlloc, and MayAtomic for those
// signatures while keeping unrelated signatures and static ParamCallMask sites
// closed).
//
// Soundness proof sketch:
//  1. Open type domain (or UsesDirectTypeLinks or empty visibleTypes): every
//     signature in idx is marked unknown.
//  2. Call-site realRType.In(k) scoping: when reflect.MakeFunc is never
//     address-taken, user code does not call reflect.FuncOf, and every direct
//     call passes typ = realRType.In(constK) (where realRType is guaranteed to
//     be a real *reflect.rtype from Value.Type / TypeOf / TypeFor[...]),
//     MakeFunc panics unless realRType is a visible Func type (or exported
//     method type) whose parameter constK has Kind == Func. Only signatures
//     appearing at parameter constK of visible FuncTypes or visible exported
//     methods can ever be produced.
//  3. General closed-type-domain scoping: any FuncType in visibleTypes (named
//     or unnamed), any visible exported method signature (receiverless or
//     receiver-prepended, including promoted methods when rtype.Method is
//     reachable), and (when user code calls reflect.FuncOf) any signature
//     whose named component types are all present in visibleTypes is marked
//     unknown.
func (a *analyzeState) markMakeFuncUnknownSigs(idx *closedFuncSigIndex, reachFuncs []funcRecord) {
	if len(idx.sigs) == 0 {
		return
	}
	markUnknown := func(sk string) {
		idx.unknown[sk] = true
		if idx.makeFuncUnknown == nil {
			idx.makeFuncUnknown = make(map[string]bool)
		}
		idx.makeFuncUnknown[sk] = true
	}

	visTypes, hasVis := a.callGraphVisibleTypes()
	if !hasVis {
		for _, sk := range idx.sigs {
			markUnknown(sk)
		}
		return
	}

	userFuncOf := a.userCallsReflectFuncOf() || a.pf.caps.UsesDynamicIfaceMethod
	general := userFuncOf || a.isMakeFuncAddressTaken(reachFuncs)
	var inParamMask uint64
	seenDirect := false
	for _, rec := range reachFuncs {
		if !slices.Contains(rec.fs.DirectCalls, "reflect.MakeFunc") {
			continue
		}
		seenDirect = true
		m := rec.fs.MakeFuncInParamMask
		if m == 0 || m&goir.MakeFuncGeneralBit != 0 {
			general = true
		} else {
			inParamMask |= m
		}
	}
	if !seenDirect {
		general = true
	}

	canSynthesizePtr := a.pf.caps.UsesReflectTypeSynth || a.pf.caps.NeedsTypeLinks
	isRecvVisible := func(rk string) bool {
		if visTypes[rk] {
			return true
		}
		return canSynthesizePtr && strings.HasPrefix(rk, "*") && visTypes[rk[1:]]
	}
	rtypeMethodReachable := a.funcReachable["(*reflect.rtype).Method"] ||
		a.funcReachable["(*reflect.rtype).MethodByName"] ||
		a.funcReachable["(*reflect.rtype).Methods"] ||
		a.funcReachable["reflect.FuncOf"]

	producible := make(map[string]bool)
	if !general {
		for _, pkgPath := range a.sortedPkgPaths {
			s := a.pkgByPath[pkgPath]
			if s == nil {
				continue
			}
			for _, ft := range s.FuncTypes {
				if !visTypes[ft.TypeKey] {
					continue
				}
				for _, ps := range ft.ParamSigs {
					if ps.ParamIdx < 63 && inParamMask&(uint64(1)<<ps.ParamIdx) != 0 {
						producible[ps.SigKey] = true
					}
				}
			}
			for _, ms := range s.ExportedMethodSigs {
				if !isRecvVisible(ms.Receiver) {
					continue
				}
				for _, ps := range ms.ParamSigs {
					if ps.ParamIdx < 63 && inParamMask&(uint64(1)<<ps.ParamIdx) != 0 {
						producible[ps.SigKey] = true
					}
				}
				if rtypeMethodReachable {
					if inParamMask&1 != 0 && ms.RecvFuncSig != "" {
						producible[ms.RecvFuncSig] = true
					}
					for _, ps := range ms.ParamSigs {
						if ps.ParamIdx+1 < 63 && inParamMask&(uint64(1)<<(ps.ParamIdx+1)) != 0 {
							producible[ps.SigKey] = true
						}
					}
				}
			}
		}
	} else {
		mIdx := a.buildVisibleExportedMethodIndex(visTypes, canSynthesizePtr)
		for _, pkgPath := range a.sortedPkgPaths {
			s := a.pkgByPath[pkgPath]
			if s == nil {
				continue
			}
			for _, ft := range s.FuncTypes {
				if !visTypes[ft.TypeKey] {
					continue
				}
				producible[ft.SigKey] = true
			}
			for _, ms := range s.ExportedMethodSigs {
				if !isRecvVisible(ms.Receiver) {
					continue
				}
				producible[ms.NoRecvSigKey] = true
				if rtypeMethodReachable && ms.RecvSigKey != "" {
					producible[ms.RecvSigKey] = true
				}
			}
		}
		for _, sk := range idx.sigs {
			if visTypes[sk] {
				producible[sk] = true
			}
		}
		if userFuncOf {
			for _, sk := range idx.sigs {
				if !producible[sk] && canFuncOfSynthesizeSig(sk, visTypes) {
					producible[sk] = true
				}
			}
		} else if rtypeMethodReachable {
			for _, sk := range idx.sigs {
				if producible[sk] {
					continue
				}
				if recv0, tailSig, ok := stripFirstFuncSigParam(sk); ok {
					if syms, hasDyn, _ := mIdx.resolveForRecvFrag(recv0, tailSig, a.pf.caps.UsesStructOf); hasDyn || len(syms) > 0 {
						producible[sk] = true
					}
				}
			}
		}
	}

	for _, sk := range idx.sigs {
		if producible[sk] {
			markUnknown(sk)
		}
	}
}

type visibleExportedMethodIndex struct {
	visibleTypes        map[string]bool
	directByRecv        map[string][]goir.MethodFuncSig
	embeddedByType      map[string][]string
	anyVisibleNoRecvSig map[string]bool
}

func (a *analyzeState) buildVisibleExportedMethodIndex(visTypes map[string]bool, allowSynthPtr bool) visibleExportedMethodIndex {
	mIdx := visibleExportedMethodIndex{
		visibleTypes:        visTypes,
		directByRecv:        make(map[string][]goir.MethodFuncSig),
		embeddedByType:      make(map[string][]string),
		anyVisibleNoRecvSig: make(map[string]bool),
	}
	isVisible := func(rk string) bool {
		if visTypes[rk] {
			return true
		}
		return (allowSynthPtr || strings.HasPrefix(rk, "*")) && strings.HasPrefix(rk, "*") && visTypes[rk[1:]]
	}
	for _, pkgPath := range a.sortedPkgPaths {
		s := a.pkgByPath[pkgPath]
		if s == nil {
			continue
		}
		for parent, embeds := range s.EmbeddedFields {
			if len(embeds) > 0 {
				mIdx.embeddedByType[parent] = append(mIdx.embeddedByType[parent], embeds...)
			}
		}
		for _, ms := range s.ExportedMethodSigs {
			mIdx.directByRecv[ms.Receiver] = append(mIdx.directByRecv[ms.Receiver], ms)
			if isVisible(ms.Receiver) && ms.NoRecvSigKey != "" {
				mIdx.anyVisibleNoRecvSig[ms.NoRecvSigKey] = true
			}
		}
	}
	return mIdx
}

// resolveForRecvFrag resolves concrete exported methods (direct or transitively
// promoted through embedded struct fields) on receiver type fragment recvFrag
// whose receiverless method signature equals tailSig.
func (m *visibleExportedMethodIndex) resolveForRecvFrag(
	recvFrag, tailSig string,
	usesStructOf bool,
) (syms []string, hasDynamic bool, hasPtrDeref bool) {
	recvFrag = strings.TrimSpace(recvFrag)
	if recvFrag == "" || tailSig == "" {
		return nil, false, false
	}
	isPtr := strings.HasPrefix(recvFrag, "*")
	base := strings.TrimPrefix(recvFrag, "*")
	if base == "" {
		return nil, false, false
	}
	if strings.HasPrefix(base, "struct{") {
		if (usesStructOf || strings.ContainsRune(base, '!')) && m.anyVisibleNoRecvSig[tailSig] {
			return nil, true, isPtr
		}
		return nil, false, false
	}
	if !isNamedFuncSigFrag(base) {
		return nil, false, false
	}
	nk := "N(" + strconv.Quote(base) + ")"
	if !m.visibleTypes[nk] && !m.visibleTypes["*"+nk] {
		return nil, false, false
	}

	type walkItem struct {
		tk     string
		viaPtr bool
	}
	start := nk
	if isPtr {
		start = "*" + nk
	}
	visited := make(map[walkItem]bool, 8)
	queue := []walkItem{{tk: start, viaPtr: isPtr}}
	visited[queue[0]] = true
	enqueue := func(tk string, viaPtr bool) {
		it := walkItem{tk: tk, viaPtr: viaPtr}
		if !visited[it] {
			visited[it] = true
			queue = append(queue, it)
		}
	}
	seenSym := make(map[string]bool)
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		if strings.HasPrefix(cur.tk, "*") {
			enqueue(cur.tk[1:], true)
		}
		for _, ms := range m.directByRecv[cur.tk] {
			if ms.NoRecvSigKey != tailSig {
				continue
			}
			if ms.TargetSym == "" {
				hasDynamic = true
				continue
			}
			if cur.viaPtr && !strings.HasPrefix(cur.tk, "*") {
				hasPtrDeref = true
			}
			if !seenSym[ms.TargetSym] {
				seenSym[ms.TargetSym] = true
				syms = append(syms, ms.TargetSym)
			}
		}
		baseKey := strings.TrimPrefix(cur.tk, "*")
		for _, emb := range m.embeddedByType[baseKey] {
			if strings.HasPrefix(emb, "*") {
				enqueue(emb, true)
			} else if cur.viaPtr {
				enqueue("*"+emb, true)
				enqueue(emb, true)
			} else {
				enqueue(emb, false)
			}
		}
	}
	return syms, hasDynamic, hasPtrDeref
}

// markReflectMethodFuncUnknownSigs models callable Go function values produced
// by reachable reflect method-value or Type.Method helpers without a static
// GoIR OpFuncVal:
//  1. Value.Method / MethodByName / Methods combined with makeMethodValue /
//     methodValueCall / callMethod wraps exported methods on visible receivers
//     as *methodValue closures (receiverless NoRecvSigKey) whose thunk
//     dispatches through reflect.callMethod (which may suspend, panic, alloc,
//     and execute atomics even when the underlying target method is pure).
//  2. (*reflect.rtype).Method / MethodByName / Methods exposes concrete
//     exported method code pointers directly via m.Func (without calling
//     reflect.callMethod). For each indirect-call signature func(Recv, ...)->(...),
//     it wires ONLY the exact concrete exported methods (direct or promoted
//     through embedded fields) that actually exist on Recv into idx.targets[sk],
//     marking idx.unknown[sk] only for embedded-interface / unindexed targets
//     and idx.mayPanic[sk] for pointer-promoted nil-deref thunks.
func (a *analyzeState) markReflectMethodFuncUnknownSigs(
	idx *closedFuncSigIndex,
	funcID map[string]int,
	seenEdge map[uint64]struct{},
) {
	if len(idx.sigs) == 0 {
		return
	}
	hasMethodValProd := a.funcReachable["(reflect.Value).Method"] ||
		a.funcReachable["(*reflect.Value).Method"] ||
		a.funcReachable["(reflect.Value).MethodByName"] ||
		a.funcReachable["(*reflect.Value).MethodByName"] ||
		a.funcReachable["(reflect.Value).Methods"] ||
		a.funcReachable["(*reflect.Value).Methods"]
	hasMethodValWrap := a.funcReachable["reflect.makeMethodValue"] ||
		a.funcReachable["reflect.methodValueCall"] ||
		a.funcReachable["reflect.callMethod"]
	hasMethodValue := hasMethodValProd && hasMethodValWrap
	hasRTypeMethod := a.funcReachable["(*reflect.rtype).Method"] ||
		a.funcReachable["(*reflect.rtype).MethodByName"] ||
		a.funcReachable["(*reflect.rtype).Methods"]
	if !hasMethodValue && !hasRTypeMethod {
		return
	}

	markUnknown := func(sk string) {
		idx.unknown[sk] = true
		if idx.makeFuncUnknown == nil {
			idx.makeFuncUnknown = make(map[string]bool)
		}
		idx.makeFuncUnknown[sk] = true
	}

	visTypes, hasVis := a.callGraphVisibleTypes()
	if !hasVis {
		for _, sk := range idx.sigs {
			markUnknown(sk)
		}
		return
	}

	mIdx := a.buildVisibleExportedMethodIndex(visTypes, a.pf.caps.UsesReflectTypeSynth || a.pf.caps.NeedsTypeLinks)
	if hasMethodValue {
		for _, sk := range idx.sigs {
			if mIdx.anyVisibleNoRecvSig[sk] || (a.pf.caps.UsesDynamicIfaceMethod && canFuncOfSynthesizeSig(sk, visTypes)) {
				markUnknown(sk)
			}
		}
	}
	if hasRTypeMethod {
		for _, sk := range idx.sigs {
			if idx.unknown[sk] {
				continue
			}
			recv0, tailSig, ok := stripFirstFuncSigParam(sk)
			if !ok {
				continue
			}
			syms, hasDyn, hasPtrDeref := mIdx.resolveForRecvFrag(recv0, tailSig, a.pf.caps.UsesStructOf)
			if hasDyn {
				markUnknown(sk)
				continue
			}
			if len(syms) == 0 {
				continue
			}
			if hasPtrDeref {
				if idx.mayPanic == nil {
					idx.mayPanic = make(map[string]bool)
				}
				idx.mayPanic[sk] = true
			}
			sid := idx.nodeID[sk]
			for _, sym := range syms {
				if tid, okT := funcID[sym]; okT {
					ek := (uint64(sid) << 32) | uint64(uint32(tid))
					if _, dup := seenEdge[ek]; !dup {
						seenEdge[ek] = struct{}{}
						idx.targets[sk] = append(idx.targets[sk], tid)
					}
				} else if _, knownDead := a.funcBySym[sym]; knownDead && !a.openMTActivated {
					// Method was pruned from UncommonType (unreachable / non-live);
					// (*reflect.rtype).Method cannot produce a callable pointer to it.
					continue
				} else {
					markUnknown(sk)
					break
				}
			}
		}
	}
}

// stripFirstFuncSigParam splits `func(First,Rest,...)->(Ret)` into
// (`First`, `func(Rest,...)->(Ret)`, true).
// Returns ok=false for zero-param signatures or variadic first parameters.
func stripFirstFuncSigParam(sigKey string) (firstParam, tailSig string, ok bool) {
	rest, hasPrefix := strings.CutPrefix(sigKey, "func(")
	if !hasPrefix {
		return "", "", false
	}
	depth := 0
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case '(', '[', '{', '<':
			depth++
		case ')', ']', '}', '>':
			if depth == 0 {
				first := strings.TrimSpace(rest[:i])
				if first == "" || strings.HasPrefix(first, "...") {
					return "", "", false
				}
				return first, "func(" + rest[i:], true
			}
			depth--
		case ',':
			if depth == 0 {
				first := strings.TrimSpace(rest[:i])
				if first == "" || strings.HasPrefix(first, "...") {
					return "", "", false
				}
				return first, "func(" + rest[i+1:], true
			}
		}
	}
	return "", "", false
}

// isFuncSigMethodRecvVisible reports whether a CanonicalFuncSigKey type
// fragment can be the receiver type of a promoted concrete method synthesized
// by (*reflect.rtype).Method. In Go, only named types (or *NamedType) and
// unnamed structs with embedded fields (or *struct{...}) can have promoted
// concrete methods; predeclared basic types (e.g. string, int) and unnamed
// slices/arrays/maps/chans/funcs never have methods.
func isFuncSigMethodRecvVisible(frag string, visibleTypes map[string]bool) bool {
	frag = strings.TrimSpace(frag)
	if frag == "" {
		return false
	}
	base := strings.TrimPrefix(frag, "*")
	if base == "" {
		return false
	}
	if strings.HasPrefix(base, "struct{") {
		return true
	}
	if isNamedFuncSigFrag(base) {
		nk := "N(" + strconv.Quote(base) + ")"
		return visibleTypes[nk] || visibleTypes["*"+nk]
	}
	return false
}

func isNamedFuncSigFrag(s string) bool {
	if s == "" || s == "any" || s[0] == '@' || s[0] == '*' || s[0] == '[' || s[0] == '<' {
		return false
	}
	for _, pfx := range []string{"struct{", "interface{", "map[", "chan ", "chan<- ", "<-chan ", "func(", "cfunc(", "vec<"} {
		if strings.HasPrefix(s, pfx) {
			return false
		}
	}
	return !goir.IsBasicTypeKey(s)
}

// canFuncOfSynthesizeSig reports whether user code calling reflect.FuncOf could
// construct canonical function signature sigKey in a closed type domain.
// Returns false if sigKey references any named Go type absent from
// visibleTypes (since reflect.*Of cannot create unboxed named types).
// Unexpected or unparseable fragments conservatively return true.
func canFuncOfSynthesizeSig(sigKey string, visibleTypes map[string]bool) bool {
	return sigFragmentConstructible(sigKey, visibleTypes)
}

func sigFragmentConstructible(frag string, visibleTypes map[string]bool) bool {
	frag = strings.TrimSpace(frag)
	if frag == "" || frag == "any" || frag == "error" || frag[0] == '@' {
		return true
	}
	if strings.HasPrefix(frag, "...") {
		return sigFragmentConstructible(frag[3:], visibleTypes)
	}
	if strings.HasPrefix(frag, "*") {
		return sigFragmentConstructible(frag[1:], visibleTypes)
	}
	if strings.HasPrefix(frag, "[]") {
		return sigFragmentConstructible(frag[2:], visibleTypes)
	}
	if frag[0] == '[' {
		if closeIdx := strings.IndexByte(frag, ']'); closeIdx > 0 {
			return sigFragmentConstructible(frag[closeIdx+1:], visibleTypes)
		}
		return true
	}
	if strings.HasPrefix(frag, "<-chan ") {
		return sigFragmentConstructible(frag[len("<-chan "):], visibleTypes)
	}
	if strings.HasPrefix(frag, "chan<- ") {
		return sigFragmentConstructible(frag[len("chan<- "):], visibleTypes)
	}
	if strings.HasPrefix(frag, "chan ") {
		return sigFragmentConstructible(frag[len("chan "):], visibleTypes)
	}
	if strings.HasPrefix(frag, "map[") {
		keyFrag, valFrag, ok := splitBalancedBracket(frag[len("map"):])
		if !ok {
			return true
		}
		return sigFragmentConstructible(keyFrag, visibleTypes) && sigFragmentConstructible(valFrag, visibleTypes)
	}
	if strings.HasPrefix(frag, "func(") {
		paramsStr, rest, ok := splitBalancedParen(frag[len("func"):])
		if !ok {
			return true
		}
		resRest, hasArrow := strings.CutPrefix(rest, "->")
		if !hasArrow {
			return true
		}
		resStr, trailing, okR := splitBalancedParen(resRest)
		if !okR || trailing != "" {
			return true
		}
		for _, item := range splitTopLevelCommas(paramsStr) {
			if !sigFragmentConstructible(item, visibleTypes) {
				return false
			}
		}
		for _, item := range splitTopLevelCommas(resStr) {
			if !sigFragmentConstructible(item, visibleTypes) {
				return false
			}
		}
		return true
	}
	if strings.HasPrefix(frag, "struct{") || strings.HasPrefix(frag, "interface{") ||
		strings.HasPrefix(frag, "cfunc(") || strings.HasPrefix(frag, "vec<") {
		return true
	}
	if goir.IsBasicTypeKey(frag) || !strings.ContainsRune(frag, '.') {
		return true
	}
	nk := "N(" + strconv.Quote(frag) + ")"
	return visibleTypes[nk] || visibleTypes["*"+nk]
}

func splitBalancedBracket(s string) (inside, rest string, ok bool) {
	if len(s) < 2 || s[0] != '[' {
		return "", "", false
	}
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return s[1:i], s[i+1:], true
			}
		}
	}
	return "", "", false
}

func splitBalancedParen(s string) (inside, rest string, ok bool) {
	if len(s) < 2 || s[0] != '(' {
		return "", "", false
	}
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(', '[', '{', '<':
			depth++
		case ')', ']', '}', '>':
			depth--
			if depth == 0 && s[i] == ')' {
				return s[1:i], s[i+1:], true
			}
		}
	}
	return "", "", false
}

func splitTopLevelCommas(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []string
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(', '[', '{', '<':
			depth++
		case ')', ']', '}', '>':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, s[start:])
	return out
}
