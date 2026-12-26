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
	planCodecVersion   uint32 = 10
	maxCodecItems             = 1 << 20 // 1M items safety bound against corrupt/hostile payloads
	maxCodecStringByte        = 64 << 20
)

// MarshalBinary deterministically encodes a frozen ProgramFacts snapshot into
// a compact, versioned binary representation with a deduplicated string table
// suitable for cross-process on-disk PlanCache persistence.
func (p *ProgramFacts) MarshalBinary() ([]byte, error) {
	if p == nil {
		return nil, errors.New("ipa: cannot marshal nil ProgramFacts")
	}

	var w binWriter
	w.init()

	var hdrFlags uint16
	if p.hasCCallback {
		hdrFlags |= 1 << 0
	}
	if p.closedTypeDomain {
		hdrFlags |= 1 << 1
	}
	if p.caps.UsesReflect {
		hdrFlags |= 1 << 2
	}
	if p.caps.UsesMethodMetadata {
		hdrFlags |= 1 << 3
	}
	if p.caps.UsesDynamicIfaceAssert {
		hdrFlags |= 1 << 4
	}
	if p.caps.UnboundedDynamicIfaceAssert {
		hdrFlags |= 1 << 5
	}
	if p.caps.PluginHostOpenWorld {
		hdrFlags |= 1 << 6
	}
	if p.caps.NeedsTypeLinks {
		hdrFlags |= 1 << 7
	}
	if p.caps.UsesStructOf {
		hdrFlags |= 1 << 8
	}
	if p.caps.UsesDirectTypeLinks {
		hdrFlags |= 1 << 9
	}
	if p.caps.UsesReflectTypeSynth {
		hdrFlags |= 1 << 10
	}
	if p.loopPreemptActive {
		hdrFlags |= 1 << 11
	}
	w.uvar(uint64(hdrFlags))
	w.u8(uint8(p.caps.RuntimeInitFlags))

	w.strSlice(slices.Sorted(maps.Keys(p.visibleTypes)))
	w.strSlice(p.liveMethodNames)

	pkgKeys := slices.Sorted(maps.Keys(p.packages))
	w.count(len(pkgKeys))
	for _, k := range pkgKeys {
		pf := p.packages[k]
		w.str(k)
		var pfFlags uint8
		if pf.Reachable {
			pfFlags |= 1 << 0
		}
		if pf.ReachableInit {
			pfFlags |= 1 << 1
		}
		if pf.InitPure {
			pfFlags |= 1 << 2
		}
		if pf.KeepAllSafeStd {
			pfFlags |= 1 << 3
		}
		w.u8(pfFlags)
		w.count(len(pf.PrunedInitStmts))
		for _, idx := range pf.PrunedInitStmts {
			w.uvar(uint64(idx))
		}
		w.strSlice(pf.InitCalls)
	}

	fnKeys := slices.Sorted(maps.Keys(p.funcs))
	w.count(len(fnKeys))
	for _, k := range fnKeys {
		ff := p.funcs[k]
		w.str(k)
		var ffFlags uint8
		if ff.reachable {
			ffFlags |= 1 << 0
		}
		if ff.maySuspend {
			ffFlags |= 1 << 1
		}
		if ff.maySafepoint {
			ffFlags |= 1 << 2
		}
		if ff.mayPanic {
			ffFlags |= 1 << 3
		}
		if ff.noNormalSafepoint {
			ffFlags |= 1 << 4
		}
		w.u8(ffFlags)
		w.escapeSummary(ff.escape)
	}

	slotKeys := slices.Sorted(maps.Keys(p.ifaceSlots))
	w.count(len(slotKeys))
	for _, k := range slotKeys {
		sf := p.ifaceSlots[k]
		w.str(k)
		w.str(sf.monoTarget)
		var sfFlags uint8
		if sf.hasBi {
			sfFlags |= 1 << 0
		}
		if sf.noSuspend {
			sfFlags |= 1 << 1
		}
		if sf.noPanic {
			sfFlags |= 1 << 2
		}
		w.u8(sfFlags)
		if sf.hasBi {
			w.str(sf.biTargets[0])
			w.str(sf.biTargets[1])
		}
		w.escapeSummary(sf.escape)
	}

	w.strSlice(slices.Sorted(maps.Keys(p.funcSigNoSuspend)))
	w.strSlice(slices.Sorted(maps.Keys(p.funcSigNoPanic)))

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
	w.count(len(fkList))
	for _, k := range fkList {
		w.str(k.CallSym)
		w.str(k.SlotKey)
		w.str(p.factoryMethods[k])
	}

	inlKeys := slices.Sorted(maps.Keys(p.inlineSummaries))
	w.count(len(inlKeys))
	for _, k := range inlKeys {
		w.str(k)
		w.funcSummary(p.inlineSummaries[k])
	}

	shKeys := slices.Sorted(maps.Keys(p.pkgSliceHash))
	w.count(len(shKeys))
	for _, k := range shKeys {
		h := p.pkgSliceHash[k]
		w.str(k)
		w.raw(h[:])
	}

	return w.finish()
}

// UnmarshalProgramFacts decodes a serialized ProgramFacts snapshot produced by
// MarshalBinary into a frozen read-only ProgramFacts.
func UnmarshalProgramFacts(data []byte) (*ProgramFacts, error) {
	r := binReader{buf: data}
	magic := r.take(len(planCodecMagic))
	if r.err != nil {
		return nil, fmt.Errorf("%w: truncated header", errCorruptPlan)
	}
	for i := range planCodecMagic {
		if magic[i] != planCodecMagic[i] {
			return nil, fmt.Errorf("%w: bad magic", errCorruptPlan)
		}
	}
	ver := r.u32()
	if r.err != nil || ver != planCodecVersion {
		return nil, fmt.Errorf("%w: unsupported version %d", errCorruptPlan, ver)
	}
	r.readStringTable()
	if r.err != nil {
		return nil, r.err
	}

	p := &ProgramFacts{}
	hdrFlags := r.uvar()
	if r.err == nil && hdrFlags & ^uint64(0xfff) != 0 {
		r.failf("invalid header flags 0x%x", hdrFlags)
	}
	p.hasCCallback = hdrFlags&(1<<0) != 0
	p.closedTypeDomain = hdrFlags&(1<<1) != 0
	p.caps.UsesReflect = hdrFlags&(1<<2) != 0
	p.caps.UsesMethodMetadata = hdrFlags&(1<<3) != 0
	p.caps.UsesDynamicIfaceAssert = hdrFlags&(1<<4) != 0
	p.caps.UnboundedDynamicIfaceAssert = hdrFlags&(1<<5) != 0
	p.caps.PluginHostOpenWorld = hdrFlags&(1<<6) != 0
	p.caps.NeedsTypeLinks = hdrFlags&(1<<7) != 0
	p.caps.UsesStructOf = hdrFlags&(1<<8) != 0
	p.caps.UsesDirectTypeLinks = hdrFlags&(1<<9) != 0
	p.caps.UsesReflectTypeSynth = hdrFlags&(1<<10) != 0
	p.loopPreemptActive = hdrFlags&(1<<11) != 0
	p.caps.RuntimeInitFlags = goir.RuntimeInitFlags(r.u8())

	if visTypes := r.strSlice(); len(visTypes) > 0 {
		p.visibleTypes = make(map[string]bool, len(visTypes))
		for _, tk := range visTypes {
			p.visibleTypes[tk] = true
		}
	}
	p.liveMethodNames = r.strSlice()
	if len(p.liveMethodNames) > 0 {
		p.liveMethodNamesHash = computeLiveMethodNamesHash(p.liveMethodNames)
	}

	if nPkgs := r.countMinBytes(4); r.err == nil {
		p.packages = make(map[string]PkgFacts, nPkgs)
		for range nPkgs {
			k := r.str()
			pfFlags := r.u8()
			if r.err == nil && pfFlags & ^uint8(0x0f) != 0 {
				r.failf("invalid PkgFacts flags 0x%x", pfFlags)
			}
			pf := PkgFacts{
				Reachable:      pfFlags&(1<<0) != 0,
				ReachableInit:  pfFlags&(1<<1) != 0,
				InitPure:       pfFlags&(1<<2) != 0,
				KeepAllSafeStd: pfFlags&(1<<3) != 0,
			}
			if nStmts := r.countMinBytes(1); r.err == nil && nStmts > 0 {
				pf.PrunedInitStmts = make([]uint32, nStmts)
				for i := range nStmts {
					v := r.uvar()
					if r.err == nil && v > 0xffffffff {
						r.failf("stmt index %d overflows uint32", v)
					}
					pf.PrunedInitStmts[i] = uint32(v)
				}
			}
			pf.InitCalls = r.strSlice()
			if r.err != nil {
				break
			}
			p.packages[k] = pf
		}
	}

	if nFuncs := r.countMinBytes(3); r.err == nil {
		p.funcs = make(map[string]FuncFacts, nFuncs)
		for range nFuncs {
			k := r.str()
			ffFlags := r.u8()
			if r.err == nil && ffFlags & ^uint8(0x1f) != 0 {
				r.failf("invalid FuncFacts flags 0x%x", ffFlags)
			}
			ff := FuncFacts{
				reachable:         ffFlags&(1<<0) != 0,
				maySuspend:        ffFlags&(1<<1) != 0,
				maySafepoint:      ffFlags&(1<<2) != 0,
				mayPanic:          ffFlags&(1<<3) != 0,
				noNormalSafepoint: ffFlags&(1<<4) != 0,
				escape:            r.escapeSummary(),
			}
			if r.err != nil {
				break
			}
			p.funcs[k] = ff
		}
	}

	if nSlots := r.countMinBytes(4); r.err == nil {
		p.ifaceSlots = make(map[string]IfaceSlotFacts, nSlots)
		for range nSlots {
			k := r.str()
			sf := IfaceSlotFacts{monoTarget: r.str()}
			sfFlags := r.u8()
			if r.err == nil && sfFlags & ^uint8(0x07) != 0 {
				r.failf("invalid IfaceSlotFacts flags 0x%x", sfFlags)
			}
			sf.hasBi = sfFlags&(1<<0) != 0
			sf.noSuspend = sfFlags&(1<<1) != 0
			sf.noPanic = sfFlags&(1<<2) != 0
			if sf.hasBi {
				sf.biTargets[0] = r.str()
				sf.biTargets[1] = r.str()
			}
			sf.escape = r.escapeSummary()
			if r.err != nil {
				break
			}
			p.ifaceSlots[k] = sf
		}
	}

	if noSuspSigs := r.strSlice(); len(noSuspSigs) > 0 {
		p.funcSigNoSuspend = make(map[string]bool, len(noSuspSigs))
		for _, sk := range noSuspSigs {
			p.funcSigNoSuspend[sk] = true
		}
	}
	if noPanicSigs := r.strSlice(); len(noPanicSigs) > 0 {
		p.funcSigNoPanic = make(map[string]bool, len(noPanicSigs))
		for _, sk := range noPanicSigs {
			p.funcSigNoPanic[sk] = true
		}
	}

	if nFact := r.countMinBytes(3); r.err == nil && nFact > 0 {
		p.factoryMethods = make(map[FactoryKey]string, nFact)
		for range nFact {
			callSym, slotKey, target := r.str(), r.str(), r.str()
			if r.err != nil {
				break
			}
			p.factoryMethods[FactoryKey{CallSym: callSym, SlotKey: slotKey}] = target
		}
	}

	if nInl := r.countMinBytes(15); r.err == nil && nInl > 0 {
		p.inlineSummaries = make(map[string]goir.FuncSummary, nInl)
		for range nInl {
			k := r.str()
			fs := r.funcSummary()
			if r.err != nil {
				break
			}
			p.inlineSummaries[k] = fs
		}
	}

	if nSH := r.countMinBytes(33); r.err == nil {
		p.pkgSliceHash = make(map[string][32]byte, nSH)
		for range nSH {
			k := r.str()
			raw := r.take(32)
			if r.err != nil {
				break
			}
			var h [32]byte
			copy(h[:], raw)
			p.pkgSliceHash[k] = h
		}
	}

	if r.err != nil {
		return nil, r.err
	}
	if r.pos != len(r.buf) {
		return nil, fmt.Errorf("%w: trailing bytes (%d)", errCorruptPlan, len(r.buf)-r.pos)
	}
	return p, nil
}
