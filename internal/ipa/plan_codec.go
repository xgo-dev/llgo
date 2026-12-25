package ipa

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
)

var (
	planCodecMagic = [8]byte{'L', 'L', 'G', 'O', 'I', 'P', 'A', '1'}
	errCorruptPlan = errors.New("ipa: corrupt serialized ProgramFacts")
)

const (
	planCodecVersion uint32 = 7
	maxCodecItems           = 1 << 20 // 1M items safety bound against corrupt/hostile payloads
)

// MarshalBinary deterministically encodes a frozen ProgramFacts snapshot into
// a compact, versioned binary representation suitable for cross-process
// on-disk PlanCache persistence.
func (p *ProgramFacts) MarshalBinary() ([]byte, error) {
	if p == nil {
		return nil, errors.New("ipa: cannot marshal nil ProgramFacts")
	}

	var w binWriter
	w.raw(planCodecMagic[:])
	w.u32(planCodecVersion)
	w.bool(p.hasCCallback)
	w.bool(p.closedTypeDomain)

	// ProgramCaps.
	w.bool(p.caps.UsesReflect)
	w.bool(p.caps.UsesMethodMetadata)
	w.bool(p.caps.UsesDynamicIfaceAssert)
	w.bool(p.caps.UnboundedDynamicIfaceAssert)
	w.bool(p.caps.PluginHostOpenWorld)
	w.bool(p.caps.NeedsTypeLinks)
	w.bool(p.caps.UsesStructOf)
	w.bool(p.caps.UsesDirectTypeLinks)
	w.bool(p.caps.UsesReflectTypeSynth)
	w.u8(uint8(p.caps.RuntimeInitFlags))

	// visibleTypes (sorted slice).
	visTypes := slices.Sorted(maps.Keys(p.visibleTypes))
	if err := w.strSlice(visTypes); err != nil {
		return nil, err
	}

	// liveMethodNames (sorted slice when !NeedsAllMethodTables()).
	if err := w.strSlice(p.liveMethodNames); err != nil {
		return nil, err
	}

	// packages (sorted by key).
	pkgKeys := slices.Sorted(maps.Keys(p.packages))
	if err := w.count(len(pkgKeys)); err != nil {
		return nil, err
	}
	for _, k := range pkgKeys {
		pf := p.packages[k]
		if err := w.str(k); err != nil {
			return nil, err
		}
		w.bool(pf.Reachable)
		w.bool(pf.ReachableInit)
		w.bool(pf.InitPure)
		w.bool(pf.KeepAllSafeStd)
		if err := w.count(len(pf.PrunedInitStmts)); err != nil {
			return nil, err
		}
		for _, idx := range pf.PrunedInitStmts {
			w.u32(idx)
		}
		if err := w.strSlice(pf.InitCalls); err != nil {
			return nil, err
		}
	}

	// funcs (sorted by key).
	fnKeys := slices.Sorted(maps.Keys(p.funcs))
	if err := w.count(len(fnKeys)); err != nil {
		return nil, err
	}
	for _, k := range fnKeys {
		ff := p.funcs[k]
		if err := w.str(k); err != nil {
			return nil, err
		}
		w.bool(ff.reachable)
		w.bool(ff.maySuspend)
		w.bool(ff.maySafepoint)
		w.bool(ff.mayPanic)
		w.bool(ff.noNormalSafepoint)
		if err := w.escapeSummary(ff.escape); err != nil {
			return nil, err
		}
	}

	// ifaceSlots (sorted by key).
	slotKeys := slices.Sorted(maps.Keys(p.ifaceSlots))
	if err := w.count(len(slotKeys)); err != nil {
		return nil, err
	}
	for _, k := range slotKeys {
		sf := p.ifaceSlots[k]
		if err := w.str(k); err != nil {
			return nil, err
		}
		if err := w.str(sf.monoTarget); err != nil {
			return nil, err
		}
		w.bool(sf.hasBi)
		if sf.hasBi {
			if err := w.str(sf.biTargets[0]); err != nil {
				return nil, err
			}
			if err := w.str(sf.biTargets[1]); err != nil {
				return nil, err
			}
		}
		w.bool(sf.noSuspend)
		w.bool(sf.noPanic)
		if err := w.escapeSummary(sf.escape); err != nil {
			return nil, err
		}
	}

	// funcSigNoSuspend and funcSigNoPanic.
	noSuspSigs := slices.Sorted(maps.Keys(p.funcSigNoSuspend))
	if err := w.strSlice(noSuspSigs); err != nil {
		return nil, err
	}
	noPanicSigs := slices.Sorted(maps.Keys(p.funcSigNoPanic))
	if err := w.strSlice(noPanicSigs); err != nil {
		return nil, err
	}

	// factoryMethods (sorted by CallSym, then SlotKey).
	fkList := make([]FactoryKey, 0, len(p.factoryMethods))
	for k := range p.factoryMethods {
		fkList = append(fkList, k)
	}
	slices.SortFunc(fkList, func(a, b FactoryKey) int {
		if c := cmp.Compare(a.CallSym, b.CallSym); c != 0 {
			return c
		}
		return cmp.Compare(a.SlotKey, b.SlotKey)
	})
	if err := w.count(len(fkList)); err != nil {
		return nil, err
	}
	for _, k := range fkList {
		if err := w.str(k.CallSym); err != nil {
			return nil, err
		}
		if err := w.str(k.SlotKey); err != nil {
			return nil, err
		}
		if err := w.str(p.factoryMethods[k]); err != nil {
			return nil, err
		}
	}

	// inlineSummaries (sorted by key).
	inlKeys := slices.Sorted(maps.Keys(p.inlineSummaries))
	if err := w.count(len(inlKeys)); err != nil {
		return nil, err
	}
	for _, k := range inlKeys {
		fs := p.inlineSummaries[k]
		if err := w.str(k); err != nil {
			return nil, err
		}
		if err := w.funcSummary(fs); err != nil {
			return nil, err
		}
	}

	// pkgSliceHash (sorted by key).
	shKeys := slices.Sorted(maps.Keys(p.pkgSliceHash))
	if err := w.count(len(shKeys)); err != nil {
		return nil, err
	}
	for _, k := range shKeys {
		h := p.pkgSliceHash[k]
		if err := w.str(k); err != nil {
			return nil, err
		}
		w.raw(h[:])
	}

	return w.buf, nil
}

// UnmarshalProgramFacts decodes a serialized ProgramFacts snapshot produced by
// MarshalBinary into a frozen read-only ProgramFacts.
func UnmarshalProgramFacts(data []byte) (*ProgramFacts, error) {
	r := binReader{buf: data}
	magic, err := r.take(len(planCodecMagic))
	if err != nil {
		return nil, fmt.Errorf("%w: truncated header", errCorruptPlan)
	}
	for i := range planCodecMagic {
		if magic[i] != planCodecMagic[i] {
			return nil, fmt.Errorf("%w: bad magic", errCorruptPlan)
		}
	}
	ver, err := r.u32()
	if err != nil || ver != planCodecVersion {
		return nil, fmt.Errorf("%w: unsupported version %d", errCorruptPlan, ver)
	}

	p := &ProgramFacts{}
	if p.hasCCallback, err = r.bool(); err != nil {
		return nil, err
	}
	if p.closedTypeDomain, err = r.bool(); err != nil {
		return nil, err
	}
	if p.caps.UsesReflect, err = r.bool(); err != nil {
		return nil, err
	}
	if p.caps.UsesMethodMetadata, err = r.bool(); err != nil {
		return nil, err
	}
	if p.caps.UsesDynamicIfaceAssert, err = r.bool(); err != nil {
		return nil, err
	}
	if p.caps.UnboundedDynamicIfaceAssert, err = r.bool(); err != nil {
		return nil, err
	}
	if p.caps.PluginHostOpenWorld, err = r.bool(); err != nil {
		return nil, err
	}
	if p.caps.NeedsTypeLinks, err = r.bool(); err != nil {
		return nil, err
	}
	if p.caps.UsesStructOf, err = r.bool(); err != nil {
		return nil, err
	}
	if p.caps.UsesDirectTypeLinks, err = r.bool(); err != nil {
		return nil, err
	}
	if p.caps.UsesReflectTypeSynth, err = r.bool(); err != nil {
		return nil, err
	}
	rtFlags, err := r.u8()
	if err != nil {
		return nil, err
	}
	p.caps.RuntimeInitFlags = goir.RuntimeInitFlags(rtFlags)

	visTypes, err := r.strSlice()
	if err != nil {
		return nil, err
	}
	if len(visTypes) > 0 {
		p.visibleTypes = make(map[string]bool, len(visTypes))
		for _, tk := range visTypes {
			p.visibleTypes[tk] = true
		}
	}

	if p.liveMethodNames, err = r.strSlice(); err != nil {
		return nil, err
	}
	if len(p.liveMethodNames) > 0 {
		p.liveMethodNamesHash = computeLiveMethodNamesHash(p.liveMethodNames)
	}

	// packages (each entry >= 4B key len + 4 bools + 4B stmts len + 4B calls len = 16B).
	nPkgs, err := r.countMinBytes(16)
	if err != nil {
		return nil, err
	}
	p.packages = make(map[string]PkgFacts, nPkgs)
	for range nPkgs {
		k, err := r.str()
		if err != nil {
			return nil, err
		}
		var pf PkgFacts
		if pf.Reachable, err = r.bool(); err != nil {
			return nil, err
		}
		if pf.ReachableInit, err = r.bool(); err != nil {
			return nil, err
		}
		if pf.InitPure, err = r.bool(); err != nil {
			return nil, err
		}
		if pf.KeepAllSafeStd, err = r.bool(); err != nil {
			return nil, err
		}
		nStmts, err := r.countMinBytes(4)
		if err != nil {
			return nil, err
		}
		if nStmts > 0 {
			pf.PrunedInitStmts = make([]uint32, nStmts)
			for i := range nStmts {
				if pf.PrunedInitStmts[i], err = r.u32(); err != nil {
					return nil, err
				}
			}
		}
		if pf.InitCalls, err = r.strSlice(); err != nil {
			return nil, err
		}
		p.packages[k] = pf
	}

	// funcs (each entry >= 4B key + 5 bools + 37B escapeSummary = 46B).
	nFuncs, err := r.countMinBytes(46)
	if err != nil {
		return nil, err
	}
	p.funcs = make(map[string]FuncFacts, nFuncs)
	for range nFuncs {
		k, err := r.str()
		if err != nil {
			return nil, err
		}
		var ff FuncFacts
		if ff.reachable, err = r.bool(); err != nil {
			return nil, err
		}
		if ff.maySuspend, err = r.bool(); err != nil {
			return nil, err
		}
		if ff.maySafepoint, err = r.bool(); err != nil {
			return nil, err
		}
		if ff.mayPanic, err = r.bool(); err != nil {
			return nil, err
		}
		if ff.noNormalSafepoint, err = r.bool(); err != nil {
			return nil, err
		}
		if ff.escape, err = r.escapeSummary(); err != nil {
			return nil, err
		}
		p.funcs[k] = ff
	}

	// ifaceSlots (each entry >= 4B key + 4B mono + 3 bools + 37B escape = 48B).
	nSlots, err := r.countMinBytes(48)
	if err != nil {
		return nil, err
	}
	p.ifaceSlots = make(map[string]IfaceSlotFacts, nSlots)
	for range nSlots {
		k, err := r.str()
		if err != nil {
			return nil, err
		}
		var sf IfaceSlotFacts
		if sf.monoTarget, err = r.str(); err != nil {
			return nil, err
		}
		if sf.hasBi, err = r.bool(); err != nil {
			return nil, err
		}
		if sf.hasBi {
			if sf.biTargets[0], err = r.str(); err != nil {
				return nil, err
			}
			if sf.biTargets[1], err = r.str(); err != nil {
				return nil, err
			}
		}
		if sf.noSuspend, err = r.bool(); err != nil {
			return nil, err
		}
		if sf.noPanic, err = r.bool(); err != nil {
			return nil, err
		}
		if sf.escape, err = r.escapeSummary(); err != nil {
			return nil, err
		}
		p.ifaceSlots[k] = sf
	}

	// funcSigNoSuspend and funcSigNoPanic.
	noSuspSigs, err := r.strSlice()
	if err != nil {
		return nil, err
	}
	if len(noSuspSigs) > 0 {
		p.funcSigNoSuspend = make(map[string]bool, len(noSuspSigs))
		for _, sk := range noSuspSigs {
			p.funcSigNoSuspend[sk] = true
		}
	}
	noPanicSigs, err := r.strSlice()
	if err != nil {
		return nil, err
	}
	if len(noPanicSigs) > 0 {
		p.funcSigNoPanic = make(map[string]bool, len(noPanicSigs))
		for _, sk := range noPanicSigs {
			p.funcSigNoPanic[sk] = true
		}
	}

	// factoryMethods (each entry >= 3 * 4B string lengths = 12B).
	nFact, err := r.countMinBytes(12)
	if err != nil {
		return nil, err
	}
	if nFact > 0 {
		p.factoryMethods = make(map[FactoryKey]string, nFact)
		for range nFact {
			callSym, err := r.str()
			if err != nil {
				return nil, err
			}
			slotKey, err := r.str()
			if err != nil {
				return nil, err
			}
			target, err := r.str()
			if err != nil {
				return nil, err
			}
			p.factoryMethods[FactoryKey{CallSym: callSym, SlotKey: slotKey}] = target
		}
	}

	// inlineSummaries (each entry >= 4B key + 110B funcSummary = 114B).
	nInl, err := r.countMinBytes(114)
	if err != nil {
		return nil, err
	}
	if nInl > 0 {
		p.inlineSummaries = make(map[string]goir.FuncSummary, nInl)
		for range nInl {
			k, err := r.str()
			if err != nil {
				return nil, err
			}
			fs, err := r.funcSummary()
			if err != nil {
				return nil, err
			}
			p.inlineSummaries[k] = fs
		}
	}

	// pkgSliceHash (each entry >= 4B key + 32B hash = 36B).
	nSH, err := r.countMinBytes(36)
	if err != nil {
		return nil, err
	}
	p.pkgSliceHash = make(map[string][32]byte, nSH)
	for range nSH {
		k, err := r.str()
		if err != nil {
			return nil, err
		}
		raw, err := r.take(32)
		if err != nil {
			return nil, err
		}
		var h [32]byte
		copy(h[:], raw)
		p.pkgSliceHash[k] = h
	}

	if r.pos != len(r.buf) {
		return nil, fmt.Errorf("%w: trailing bytes (%d)", errCorruptPlan, len(r.buf)-r.pos)
	}
	return p, nil
}
