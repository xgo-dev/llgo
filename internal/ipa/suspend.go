package ipa

import (
	"encoding/binary"
	"hash"
	"maps"
	"slices"
	"strconv"

	"github.com/xgo-dev/llgo/internal/goir"
)

// ParamFuncFieldFact publishes one parametric struct func-field requirement
// for a pure parametric function (!BaseMaySuspend && ParamSuspendMask != 0)
// so ipa.ValueMaySuspend evaluates global/local struct receiver arguments
// identically to IPA.
type ParamFuncFieldFact struct {
	ParamIdx        uint8
	FieldIdxPlus1   uint16
	FieldMaySuspend bool
}

// ParamFuncFields returns the verified parametric struct func-field
// requirements for sym, if any.
func (p *ProgramFacts) ParamFuncFields(sym string) []ParamFuncFieldFact {
	if p == nil {
		return nil
	}
	p.ensureDetails()
	return p.paramFuncFields[sym]
}

// GlobalFuncSlotTargets returns the closed target function symbols for a
// global struct-field slot ("pkg.var#fi"), if proven immutable and closed.
func (p *ProgramFacts) GlobalFuncSlotTargets(slotSym string) ([]string, bool) {
	if p == nil {
		return nil, false
	}
	p.ensureDetails()
	ts, ok := p.globalFuncTargets[slotSym]
	return ts, ok
}

// SlotRecvMaySuspend reports whether concreteRecv may suspend when dispatched
// through slotKey (reusing IPA's closed-world slotSuspRecvs table).
func (p *ProgramFacts) SlotRecvMaySuspend(pkgPath, slotKey string, viaTypeAssert bool, concreteRecv string) bool {
	if p == nil || p.IsSharedStdPkg(pkgPath) || p.caps.PluginHostOpenWorld {
		return true
	}
	p.ensureDetails()
	if !p.IfaceSlotForPkg(pkgPath, slotKey).MaySuspend() {
		return false
	}
	suspRecvs, indexed := p.slotSuspRecvs[slotKey]
	if !indexed {
		return true
	}
	if _, found := slices.BinarySearch(suspRecvs, concreteRecv); found {
		return true
	}
	if p.closedTypeDomain {
		if goir.IsBasicTypeKey(concreteRecv) || p.visibleTypes[concreteRecv] || p.visibleTypes[canonicalRecvToBoxedKey(concreteRecv)] {
			return false
		}
		if viaTypeAssert && len(p.visibleTypes) > 0 {
			return false
		}
		return true
	}
	if goir.IsBasicTypeKey(concreteRecv) || (viaTypeAssert && !p.caps.UsesDirectTypeLinks) {
		return false
	}
	if safeRecvs := p.slotSafeRecvs[slotKey]; len(safeRecvs) > 0 {
		if _, found := slices.BinarySearch(safeRecvs, concreteRecv); found {
			return false
		}
	}
	return true
}

func (p *ProgramFacts) writeParametricSliceHash(h hash.Hash, sharedStd bool, callees []string) {
	writeBool := func(b bool) {
		if b {
			h.Write([]byte{1})
		} else {
			h.Write([]byte{0})
		}
	}
	writeU64 := func(v uint64) {
		var b [8]byte
		binary.LittleEndian.PutUint64(b[:], v)
		h.Write(b[:])
	}
	writeStr := func(s string) {
		var n [4]byte
		binary.LittleEndian.PutUint32(n[:], uint32(len(s)))
		h.Write(n[:])
		h.Write([]byte(s))
	}
	writeBool(!sharedStd && p.closedTypeDomain)
	writeBool(!sharedStd && !p.caps.PluginHostOpenWorld)
	writeBool(!sharedStd && !p.caps.UsesDirectTypeLinks)
	if sharedStd {
		return
	}
	seenSlots := make(map[string]bool)
	for _, c := range callees {
		fc := p.factoryClosures[c]
		writeStr(fc)
		writeU64(p.paramPureInvoke[c])
		slots := p.paramIfaceSlots[c]
		writeU64(uint64(len(slots)))
		for _, sf := range slots {
			writeU64(uint64(sf.ParamIdx))
			writeU64(uint64(sf.FieldIdxPlus1))
			writeBool(sf.ViaTypeAssert)
			writeBool(sf.ViaSliceElem)
			writeStr(sf.SlotKey)
			if !seenSlots[sf.SlotKey] {
				seenSlots[sf.SlotKey] = true
				recvs, ok := p.slotSuspRecvs[sf.SlotKey]
				writeBool(ok)
				writeU64(uint64(len(recvs)))
				for _, r := range recvs {
					writeStr(r)
				}
				safeRecvs := p.slotSafeRecvs[sf.SlotKey]
				writeU64(uint64(len(safeRecvs)))
				for _, r := range safeRecvs {
					writeStr(r)
				}
			}
		}
		ffields := p.paramFuncFields[c]
		writeU64(uint64(len(ffields)))
		for _, ff := range ffields {
			writeU64(uint64(ff.ParamIdx))
			writeU64(uint64(ff.FieldIdxPlus1))
			writeBool(ff.FieldMaySuspend)
		}
	}
	if len(p.globalFuncTargets) > 0 {
		gKeys := slices.Sorted(maps.Keys(p.globalFuncTargets))
		writeU64(uint64(len(gKeys)))
		for _, gk := range gKeys {
			writeStr(gk)
			ts := p.globalFuncTargets[gk]
			writeU64(uint64(len(ts)))
			for _, t := range ts {
				writeStr(t)
				writeBool(p.funcs[t].maySuspend)
			}
		}
	} else {
		writeU64(0)
	}
}

// evalParametricCallMaySuspend evaluates a call to a pure parametric function
// (!BaseMaySuspend && ParamSuspendMask != 0) against its GoIR call-site
// arguments starting at argStart, reusing goir.ResolveCall* and IPA's
// parametric interface/factory/invoke facts so coro lowering and whole-program
// IPA never drift apart.
func evalParametricCallMaySuspend(
	pkg *goir.Package,
	fn goir.Func,
	v goir.Value,
	argStart int,
	sym string,
	pkgPath string,
	facts *ProgramFacts,
	checkSym func(string) bool,
) bool {
	ff := facts.Func(sym)
	if !ff.Reachable() || ff.BaseMaySuspend() || ff.ParamSuspendMask() == 0 {
		return checkSym(sym)
	}
	mask := ff.ParamSuspendMask()
	ifaceSlots := facts.ParamIfaceSlots(sym)
	funcFields := facts.ParamFuncFields(sym)
	for k := uint8(0); mask != 0 && k < 64; k++ {
		bit := uint64(1) << k
		if mask&bit == 0 {
			continue
		}
		mask &^= bit
		argIdx := argStart + int(k)
		if argIdx >= v.NumArgs() {
			return checkSym(sym)
		}
		arg := v.Arg(argIdx)

		var kSlots []ParamIfaceSlotFact
		for _, sf := range ifaceSlots {
			if sf.ParamIdx == k {
				kSlots = append(kSlots, sf)
			}
		}
		var kFuncFields []ParamFuncFieldFact
		for _, pff := range funcFields {
			if pff.ParamIdx == k {
				kFuncFields = append(kFuncFields, pff)
			}
		}
		if len(kSlots) > 0 {
			var fieldArgs []goir.ParamIfaceArg
			fieldResolved := false
			for _, ref := range kSlots {
				var ia goir.ParamIfaceArg
				var ok bool
				if ref.FieldIdxPlus1 != 0 {
					if !fieldResolved {
						fieldArgs, _ = goir.ResolveLocalStructFieldIfaceArgs(pkg, fn, v, arg, k, nil)
						fieldResolved = true
					}
					for _, fa := range fieldArgs {
						if fa.FieldIdxPlus1 == ref.FieldIdxPlus1 {
							ia, ok = fa, true
							break
						}
					}
				} else {
					ia, ok = goir.ResolveCallIfaceArg(pkg, fn, v, arg, nil)
				}
				if !ok {
					if facts.IfaceSlotForPkg(pkgPath, ref.SlotKey).MaySuspend() {
						return checkSym(sym)
					}
					continue
				}
				if ref.ViaSliceElem {
					if !ia.IsSliceLit {
						if facts.IfaceSlotForPkg(pkgPath, ref.SlotKey).MaySuspend() {
							return checkSym(sym)
						}
						continue
					}
					for _, er := range ia.ElemRecvs {
						if er == "" {
							continue
						}
						if er[0] == '#' {
							if facts.IfaceSlotForPkg(pkgPath, ref.SlotKey).MaySuspend() {
								return checkSym(sym)
							}
						} else if facts.SlotRecvMaySuspend(pkgPath, ref.SlotKey, ref.ViaTypeAssert, er) {
							return checkSym(sym)
						}
					}
					continue
				}
				if ia.IsSliceLit {
					if facts.IfaceSlotForPkg(pkgPath, ref.SlotKey).MaySuspend() {
						return checkSym(sym)
					}
					continue
				}
				if ia.ConcreteRecv == "" && ia.IfaceSetHash == "" {
					continue // literal nil interface
				}
				if ia.ConcreteRecv != "" {
					if facts.SlotRecvMaySuspend(pkgPath, ref.SlotKey, ref.ViaTypeAssert, ia.ConcreteRecv) {
						return checkSym(sym)
					}
				} else if facts.IfaceSlotForPkg(pkgPath, ref.SlotKey).MaySuspend() {
					return checkSym(sym)
				}
			}
		}
		if len(kFuncFields) > 0 {
			var localArgs []goir.ParamStaticArg
			localResolved := false
			ptrArg := arg
			if ptrArg.Type().Valid() && ptrArg.Type().Kind() == goir.TypeStruct && ptrArg.Op() == goir.OpLoad && ptrArg.NumArgs() >= 1 {
				ptrArg = ptrArg.Arg(0)
			}
			for _, ref := range kFuncFields {
				if ptrArg.Op() == goir.OpGlobalAddr && ptrArg.SymName() != "" {
					slotSym := ptrArg.SymName() + "#" + strconv.Itoa(int(ref.FieldIdxPlus1-1))
					if ts, ok := facts.GlobalFuncSlotTargets(slotSym); ok {
						for _, tSym := range ts {
							if checkSym(tSym) {
								return checkSym(sym)
							}
						}
						continue
					}
				}
				if !localResolved {
					localArgs, _ = goir.ResolveLocalStructFieldFuncArgs(fn, v, ptrArg, k)
					localResolved = true
				}
				matched := false
				for _, sa := range localArgs {
					if sa.FieldIdxPlus1 != ref.FieldIdxPlus1 {
						continue
					}
					matched = true
					targetSym := sa.TargetSym
					if sa.IsFactoryRet && targetSym != "" {
						targetSym = facts.FactoryClosureSym(targetSym)
						if targetSym == "" {
							return checkSym(sym)
						}
					}
					if targetSym != "" && checkSym(targetSym) {
						return checkSym(sym)
					}
					break
				}
				if !matched && ref.FieldMaySuspend {
					return checkSym(sym)
				}
			}
		}
		if len(kSlots) > 0 || len(kFuncFields) > 0 {
			continue
		}

		argSym, factorySym, isNil := goir.ResolveCallFuncArg(arg)
		if isNil {
			continue
		}
		targetSym := argSym
		if targetSym == "" && factorySym != "" {
			targetSym = facts.FactoryClosureSym(factorySym)
		}
		if targetSym == "" {
			return checkSym(sym)
		}
		if !checkSym(targetSym) {
			continue
		}
		// 2nd-order pure callback consumer (e.g. slices.Sorted(maps.Keys(m))).
		tf := facts.Func(targetSym)
		if tf.Reachable() && !tf.BaseMaySuspend() && tf.ParamSuspendMask() != 0 && facts.ParamHasPureInvoke(sym, k) {
			continue
		}
		return checkSym(sym)
	}
	return false
}

// ValueMaySuspend reports whether instruction v in fn (inside pkg) may suspend
// a stackless coroutine. Shared by Stage 4 escape cross-suspend promotion and
// Stage 5 stackless coroutine splitting so both stages classify suspend sites
// identically.
func ValueMaySuspend(
	pkg *goir.Package,
	fn goir.Func,
	v goir.Value,
	facts *ProgramFacts,
	funcMaySuspend func(sym string) bool,
	anyDeferMaySuspend bool,
) bool {
	pkgPath := ""
	if pkg != nil {
		pkgPath = pkg.PkgPath()
	}
	checkSym := func(sym string) bool {
		if funcMaySuspend != nil {
			return funcMaySuspend(sym)
		}
		if facts == nil {
			return true
		}
		return facts.Func(sym).MaySuspend()
	}
	switch v.Op() {
	case goir.OpCall:
		sym := v.SymName()
		if sym == "runtime.tlsPtr" || sym == "runtime.coroFreeFrame" ||
			sym == "runtime.dstackPush" || sym == "runtime.dstackPushOff" || sym == "runtime.dstackPop" ||
			sym == "runtime.dstackTop" || sym == "runtime.dstackUnwindTo" ||
			sym == "runtime.dstackPopOnRecover" ||
			isPureStdIntrinsic(sym) || isArchSIMDIntrinsic(sym) ||
			goir.IsNoReturnTrapSym(sym) ||
			facts.IsPrunedInitHelperCall(pkgPath, sym) {
			return false
		}
		if facts != nil && !facts.IsSharedStdPkg(pkgPath) && !facts.caps.PluginHostOpenWorld {
			return evalParametricCallMaySuspend(pkg, fn, v, 0, sym, pkgPath, facts, checkSym)
		}
		return checkSym(sym)
	case goir.OpIfaceCall:
		if facts == nil || facts.IsSharedStdPkg(pkgPath) || facts.caps.PluginHostOpenWorld {
			return true
		}
		return facts.IfaceSlotForPkg(pkgPath, goir.IfaceCallSlotKey(v)).MaySuspend()
	case goir.OpCallIndirect:
		if v.NumArgs() == 0 {
			return true
		}
		argSym, factorySym, isNil := goir.ResolveCallFuncArg(v.Arg(0))
		if isNil {
			return false
		}
		if argSym != "" {
			if facts != nil && !facts.IsSharedStdPkg(pkgPath) && !facts.caps.PluginHostOpenWorld {
				return evalParametricCallMaySuspend(pkg, fn, v, 1, argSym, pkgPath, facts, checkSym)
			}
			return checkSym(argSym)
		}
		if factorySym != "" && facts != nil && !facts.IsSharedStdPkg(pkgPath) && !facts.caps.PluginHostOpenWorld {
			if c1 := facts.FactoryClosureSym(factorySym); c1 != "" {
				return evalParametricCallMaySuspend(pkg, fn, v, 1, c1, pkgPath, facts, checkSym)
			}
		}
		if v.HasFlag(goir.FlagDirectCall) {
			return true
		}
		sigKey := goir.CanonicalFuncSigKey(v.Arg(0).Type())
		fnSym := ""
		if fn.Valid() {
			fnSym = fn.Sym()
		}
		if isNonSuspendingRuntimeSig(fnSym, pkgPath, sigKey) {
			return false
		}
		if facts == nil {
			return true
		}
		if pkgPath == "runtime" && fnSym != "" && !facts.Func(fnSym).MaySuspend() {
			return false
		}
		return facts.FuncSigMaySuspendForPkg(pkgPath, sigKey)
	case goir.OpChanSend, goir.OpChanRecv, goir.OpChanSelect:
		return !v.HasFlag(goir.FlagNonBlock)
	case goir.OpPreemptCheck:
		return !fn.SuppressLoopPreempt() && !v.HasFlag(goir.FlagNonBlock)
	case goir.OpDeferRun:
		return anyDeferMaySuspend
	default:
		return false
	}
}
