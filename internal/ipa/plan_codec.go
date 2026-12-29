package ipa

import (
	"cmp"
	"errors"
	"maps"
	"slices"

	"github.com/xgo-dev/llgo/internal/bincodec"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/goir/summary"
)

var (
	planCodecMagic = [8]byte{'L', 'L', 'G', 'O', 'I', 'P', 'A', '1'}
	errCorruptPlan = errors.New("ipa: corrupt serialized ProgramFacts")
)

const planCodecVersion uint32 = 25

// MarshalBinary deterministically encodes a frozen ProgramFacts snapshot into
// a compact, versioned binary representation with a deduplicated string table
// suitable for cross-process on-disk PlanCache persistence.
func (p *ProgramFacts) MarshalBinary() ([]byte, error) {
	if p == nil {
		return nil, errors.New("ipa: cannot marshal nil ProgramFacts")
	}

	w := binWriter{Encoder: bincodec.NewInternedEncoder(8192, 512)}
	w.WriteUvarint(bincodec.PackBits(
		p.hasCCallback,
		p.closedTypeDomain,
		p.caps.UsesReflect,
		p.caps.UsesMethodMetadata,
		p.caps.UsesDynamicIfaceAssert,
		p.caps.UnboundedDynamicIfaceAssert,
		p.caps.PluginHostOpenWorld,
		p.caps.NeedsTypeLinks,
		p.caps.UsesStructOf,
		p.caps.UsesDirectTypeLinks,
		p.caps.UsesReflectTypeSynth,
		p.hasPanicOnFault,
		p.loopPreemptActive,
		p.usesMemProfile,
		p.usesNumCgoCall,
		p.caps.UsesDynamicIfaceMethod,
	))
	w.WriteUint8(uint8(p.caps.RuntimeInitFlags))

	w.WriteInternedStrings(slices.Sorted(maps.Keys(p.visibleTypes)))
	w.WriteInternedStrings(p.liveMethodNames)

	pkgKeys := slices.Sorted(maps.Keys(p.packages))
	w.WriteCount(len(pkgKeys))
	for _, k := range pkgKeys {
		pf := p.packages[k]
		w.WriteInternedString(k)
		w.WriteUint8(bincodec.PackBits8(pf.Reachable, pf.ReachableInit, pf.InitPure, pf.KeepAllSafeStd))
		w.WriteCount(len(pf.PrunedInitStmts))
		for _, idx := range pf.PrunedInitStmts {
			w.WriteUvarint(uint64(idx))
		}
		w.WriteInternedStrings(pf.InitCalls)
	}

	fnKeys := slices.Sorted(maps.Keys(p.funcs))
	w.WriteCount(len(fnKeys))
	for _, k := range fnKeys {
		ff := p.funcs[k]
		w.WriteInternedString(k)
		w.WriteUvarint(bincodec.PackBits(
			ff.reachable,
			ff.maySuspend,
			ff.maySafepoint,
			ff.mayPanic,
			ff.noNormalSafepoint,
			ff.baseMaySuspend,
			ff.paramSuspendMask != 0,
			ff.mayAlloc,
			ff.paramCount != 0,
			ff.mayRecover,
		))
		if ff.paramSuspendMask != 0 {
			w.WriteUvarint(ff.paramSuspendMask)
		}
		if ff.paramCount != 0 {
			w.WriteUint8(ff.paramCount)
		}
		w.escapeSummary(ff.escape)
	}

	slotKeys := slices.Sorted(maps.Keys(p.ifaceSlots))
	w.WriteCount(len(slotKeys))
	for _, k := range slotKeys {
		sf := p.ifaceSlots[k]
		w.WriteInternedString(k)
		w.WriteInternedString(sf.monoTarget)
		w.WriteUint8(bincodec.PackBits8(sf.hasBi, sf.noSuspend, sf.noPanic, sf.noRecover))
		if sf.hasBi {
			w.WriteInternedString(sf.biTargets[0])
			w.WriteInternedString(sf.biTargets[1])
		}
		w.escapeSummary(sf.escape)
	}

	w.WriteInternedStrings(slices.Sorted(maps.Keys(p.funcSigNoSuspend)))
	w.WriteInternedStrings(slices.Sorted(maps.Keys(p.funcSigNoPanic)))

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
	w.WriteCount(len(fkList))
	for _, k := range fkList {
		w.WriteInternedString(k.CallSym)
		w.WriteInternedString(k.SlotKey)
		w.WriteInternedString(p.factoryMethods[k])
	}

	inlKeys := slices.Sorted(maps.Keys(p.inlineSummaries))
	w.WriteCount(len(inlKeys))
	for _, k := range inlKeys {
		w.WriteInternedString(k)
		fs := p.inlineSummaries[k]
		summary.EncodeFuncSummary(w.Encoder, &fs)
	}

	shKeys := slices.Sorted(maps.Keys(p.pkgSliceHash))
	w.WriteCount(len(shKeys))
	for _, k := range shKeys {
		h := p.pkgSliceHash[k]
		w.WriteInternedString(k)
		w.WriteRaw(h[:])
	}

	return w.FinishEnvelope(planCodecMagic[:], planCodecVersion)
}

// UnmarshalProgramFacts decodes a serialized ProgramFacts snapshot produced by
// MarshalBinary into a frozen read-only ProgramFacts.
func UnmarshalProgramFacts(data []byte) (*ProgramFacts, error) {
	d := bincodec.NewDecoder(data, errCorruptPlan)
	if !d.ReadEnvelopeHeader(planCodecMagic[:], planCodecVersion) {
		return nil, d.Err()
	}
	r := binReader{Decoder: d}

	p := &ProgramFacts{}
	hdrFlags := r.ReadUvarint()
	if r.Err() == nil && hdrFlags & ^uint64(0xffff) != 0 {
		r.Failf("invalid header flags 0x%x", hdrFlags)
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
	p.hasPanicOnFault = hdrFlags&(1<<11) != 0
	p.loopPreemptActive = hdrFlags&(1<<12) != 0
	p.usesMemProfile = hdrFlags&(1<<13) != 0
	p.usesNumCgoCall = hdrFlags&(1<<14) != 0
	p.caps.UsesDynamicIfaceMethod = hdrFlags&(1<<15) != 0
	p.caps.RuntimeInitFlags = goir.RuntimeInitFlags(r.ReadUint8())

	p.visibleTypes = r.readStringSet()
	p.liveMethodNames = r.ReadInternedStrings()
	if len(p.liveMethodNames) > 0 {
		p.liveMethodNamesHash = computeLiveMethodNamesHash(p.liveMethodNames)
	}

	if nPkgs := r.ReadCountMin(4); r.Err() == nil {
		p.packages = make(map[string]PkgFacts, nPkgs)
		for range nPkgs {
			k := r.ReadInternedString()
			pfFlags := r.ReadUint8()
			if r.Err() == nil && pfFlags & ^uint8(0x0f) != 0 {
				r.Failf("invalid PkgFacts flags 0x%x", pfFlags)
			}
			pf := PkgFacts{
				Reachable:      pfFlags&(1<<0) != 0,
				ReachableInit:  pfFlags&(1<<1) != 0,
				InitPure:       pfFlags&(1<<2) != 0,
				KeepAllSafeStd: pfFlags&(1<<3) != 0,
			}
			if nStmts := r.ReadCountMin(1); r.Err() == nil && nStmts > 0 {
				pf.PrunedInitStmts = make([]uint32, nStmts)
				for i := range nStmts {
					v := r.ReadUvarint()
					if r.Err() == nil && v > 0xffffffff {
						r.Failf("stmt index %d overflows uint32", v)
					}
					pf.PrunedInitStmts[i] = uint32(v)
				}
			}
			pf.InitCalls = r.ReadInternedStrings()
			if r.Err() != nil {
				break
			}
			p.packages[k] = pf
		}
	}

	if nFuncs := r.ReadCountMin(3); r.Err() == nil {
		p.funcs = make(map[string]FuncFacts, nFuncs)
		for range nFuncs {
			k := r.ReadInternedString()
			ffFlags := r.ReadUvarint()
			if r.Err() == nil && ffFlags & ^uint64(0x3ff) != 0 {
				r.Failf("invalid FuncFacts flags 0x%x", ffFlags)
			}
			var psm uint64
			if ffFlags&(1<<6) != 0 {
				psm = r.ReadUvarint()
			}
			var pc uint8
			if ffFlags&(1<<8) != 0 {
				pc = r.ReadUint8()
			}
			ff := FuncFacts{
				reachable:         ffFlags&(1<<0) != 0,
				maySuspend:        ffFlags&(1<<1) != 0,
				maySafepoint:      ffFlags&(1<<2) != 0,
				mayPanic:          ffFlags&(1<<3) != 0,
				mayRecover:        ffFlags&(1<<9) != 0,
				noNormalSafepoint: ffFlags&(1<<4) != 0,
				baseMaySuspend:    ffFlags&(1<<5) != 0,
				mayAlloc:          ffFlags&(1<<7) != 0,
				paramCount:        pc,
				paramSuspendMask:  psm,
				escape:            r.escapeSummary(),
			}
			if r.Err() != nil {
				break
			}
			p.funcs[k] = ff
		}
	}

	if nSlots := r.ReadCountMin(4); r.Err() == nil {
		p.ifaceSlots = make(map[string]IfaceSlotFacts, nSlots)
		for range nSlots {
			k := r.ReadInternedString()
			sf := IfaceSlotFacts{monoTarget: r.ReadInternedString()}
			sfFlags := r.ReadUint8()
			if r.Err() == nil && sfFlags & ^uint8(0x0f) != 0 {
				r.Failf("invalid IfaceSlotFacts flags 0x%x", sfFlags)
			}
			sf.hasBi = sfFlags&(1<<0) != 0
			sf.noSuspend = sfFlags&(1<<1) != 0
			sf.noPanic = sfFlags&(1<<2) != 0
			sf.noRecover = sfFlags&(1<<3) != 0
			if sf.hasBi {
				sf.biTargets[0] = r.ReadInternedString()
				sf.biTargets[1] = r.ReadInternedString()
			}
			sf.escape = r.escapeSummary()
			if r.Err() != nil {
				break
			}
			p.ifaceSlots[k] = sf
		}
	}

	p.funcSigNoSuspend = r.readStringSet()
	p.funcSigNoPanic = r.readStringSet()

	if nFact := r.ReadCountMin(3); r.Err() == nil && nFact > 0 {
		p.factoryMethods = make(map[FactoryKey]string, nFact)
		for range nFact {
			callSym, slotKey, target := r.ReadInternedString(), r.ReadInternedString(), r.ReadInternedString()
			if r.Err() != nil {
				break
			}
			p.factoryMethods[FactoryKey{CallSym: callSym, SlotKey: slotKey}] = target
		}
	}

	if nInl := r.ReadCountMin(15); r.Err() == nil && nInl > 0 {
		p.inlineSummaries = make(map[string]goir.FuncSummary, nInl)
		for range nInl {
			k := r.ReadInternedString()
			var fs goir.FuncSummary
			summary.DecodeFuncSummary(r.Decoder, &fs)
			if r.Err() != nil {
				break
			}
			p.inlineSummaries[k] = fs
		}
	}

	if nSH := r.ReadCountMin(33); r.Err() == nil {
		p.pkgSliceHash = make(map[string][32]byte, nSH)
		for range nSH {
			k := r.ReadInternedString()
			raw := r.ReadRaw(32)
			if r.Err() != nil {
				break
			}
			var h [32]byte
			copy(h[:], raw)
			p.pkgSliceHash[k] = h
		}
	}

	if err := r.ExpectEOF(); err != nil {
		return nil, err
	}
	return p, nil
}
