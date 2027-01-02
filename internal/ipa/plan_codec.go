package ipa

import (
	"cmp"
	"encoding/binary"
	"errors"
	"maps"
	"slices"

	"github.com/xgo-dev/llgo/internal/bincodec"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/goir/summary"
)

var (
	planCodecMagic  = [8]byte{'L', 'L', 'G', 'O', 'I', 'P', 'A', '1'}
	planDetailMagic = [8]byte{'L', 'L', 'G', 'O', 'I', 'P', 'D', '1'}
	errCorruptPlan  = errors.New("ipa: corrupt serialized ProgramFacts")
)

const planCodecVersion uint32 = 36

// MarshalBinary deterministically encodes a frozen ProgramFacts snapshot into
// a two-envelope binary format: a compact summary envelope (header flags,
// package reachability/init facts, and SliceHashes) followed by a detail
// envelope (per-function, interface-slot, factory, and inline tables) so warm
// cache hits can decode only the summary envelope without unpacking large
// per-function maps unless a package actually misses codegen cache.
func (p *ProgramFacts) MarshalBinary() ([]byte, error) {
	if p == nil {
		return nil, errors.New("ipa: cannot marshal nil ProgramFacts")
	}
	p.ensureDetails()

	reflectCallReflectReach := p.funcs["reflect.callReflect"].reachable
	reflectCallMethodReach := p.funcs["reflect.callMethod"].reachable
	mainFF, mainPresent := p.funcs["main.main"]
	mainMaySuspend := !mainPresent || mainFF.maySuspend

	sw := binWriter{Encoder: bincodec.NewInternedEncoder(2048, 128)}
	sw.WriteUvarint(bincodec.PackBits(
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
		reflectCallReflectReach,
		reflectCallMethodReach,
		mainMaySuspend,
	))
	sw.WriteUint8(uint8(p.caps.RuntimeInitFlags))

	pkgKeys := slices.Sorted(maps.Keys(p.packages))
	sw.WriteCount(len(pkgKeys))
	for _, k := range pkgKeys {
		pf := p.packages[k]
		sw.WriteInternedString(k)
		sw.WriteUint8(bincodec.PackBits8(pf.Reachable, pf.ReachableInit, pf.InitPure, pf.KeepAllSafeStd))
		sw.WriteCount(len(pf.PrunedInitStmts))
		for _, idx := range pf.PrunedInitStmts {
			sw.WriteUvarint(uint64(idx))
		}
		sw.WriteInternedStrings(pf.InitCalls)
	}

	shKeys := slices.Sorted(maps.Keys(p.pkgSliceHash))
	sw.WriteCount(len(shKeys))
	for _, k := range shKeys {
		h := p.pkgSliceHash[k]
		sw.WriteInternedString(k)
		sw.WriteRaw(h[:])
	}

	sumRaw, err := sw.FinishEnvelope(planCodecMagic[:], planCodecVersion)
	if err != nil {
		return nil, err
	}

	dw := binWriter{Encoder: bincodec.NewInternedEncoder(8192, 512)}
	dw.WriteInternedStrings(slices.Sorted(maps.Keys(p.visibleTypes)))
	dw.WriteInternedStrings(p.liveMethodNames)

	fnKeys := slices.Sorted(maps.Keys(p.funcs))
	dw.WriteCount(len(fnKeys))
	for _, k := range fnKeys {
		ff := p.funcs[k]
		dw.WriteInternedString(k)
		dw.WriteUvarint(bincodec.PackBits(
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
			ff.pkgInternal,
			ff.mayNilFault,
			ff.mayBareRecover,
			ff.deferBareRecover,
		))
		if ff.paramSuspendMask != 0 {
			dw.WriteUvarint(ff.paramSuspendMask)
		}
		if ff.paramCount != 0 {
			dw.WriteUint8(ff.paramCount)
		}
		dw.escapeSummary(ff.escape)
	}

	slotKeys := slices.Sorted(maps.Keys(p.ifaceSlots))
	dw.WriteCount(len(slotKeys))
	for _, k := range slotKeys {
		sf := p.ifaceSlots[k]
		dw.WriteInternedString(k)
		dw.WriteInternedString(sf.monoTarget)
		dw.WriteUint8(bincodec.PackBits8(sf.hasBi, sf.noSuspend, sf.noPanic, sf.noRecover, sf.noSafepoint, sf.noBareRecover))
		if sf.hasBi {
			dw.WriteInternedString(sf.biTargets[0])
			dw.WriteInternedString(sf.biTargets[1])
		}
		dw.escapeSummary(sf.escape)
	}

	dw.WriteInternedStrings(slices.Sorted(maps.Keys(p.funcSigNoSuspend)))
	dw.WriteInternedStrings(slices.Sorted(maps.Keys(p.funcSigNoPanic)))

	piKeys := slices.Sorted(maps.Keys(p.paramIfaceSlots))
	dw.WriteCount(len(piKeys))
	for _, k := range piKeys {
		dw.WriteInternedString(k)
		list := p.paramIfaceSlots[k]
		dw.WriteCount(len(list))
		for _, sf := range list {
			dw.WriteUint8(bincodec.PackBits8(sf.ViaTypeAssert, sf.ViaSliceElem, sf.FieldIdxPlus1 != 0))
			dw.WriteUint8(sf.ParamIdx)
			if sf.FieldIdxPlus1 != 0 {
				dw.WriteUvarint(uint64(sf.FieldIdxPlus1))
			}
			dw.WriteInternedString(sf.SlotKey)
		}
	}
	ssrKeys := slices.Sorted(maps.Keys(p.slotSuspRecvs))
	dw.WriteCount(len(ssrKeys))
	for _, k := range ssrKeys {
		dw.WriteInternedString(k)
		dw.WriteInternedStrings(p.slotSuspRecvs[k])
	}
	safeKeys := slices.Sorted(maps.Keys(p.slotSafeRecvs))
	dw.WriteCount(len(safeKeys))
	for _, k := range safeKeys {
		dw.WriteInternedString(k)
		dw.WriteInternedStrings(p.slotSafeRecvs[k])
	}
	fcKeys := slices.Sorted(maps.Keys(p.factoryClosures))
	dw.WriteCount(len(fcKeys))
	for _, k := range fcKeys {
		dw.WriteInternedString(k)
		dw.WriteInternedString(p.factoryClosures[k])
	}
	ppiKeys := slices.Sorted(maps.Keys(p.paramPureInvoke))
	dw.WriteCount(len(ppiKeys))
	for _, k := range ppiKeys {
		dw.WriteInternedString(k)
		dw.WriteUvarint(p.paramPureInvoke[k])
	}
	pffKeys := slices.Sorted(maps.Keys(p.paramFuncFields))
	dw.WriteCount(len(pffKeys))
	for _, k := range pffKeys {
		dw.WriteInternedString(k)
		list := p.paramFuncFields[k]
		dw.WriteCount(len(list))
		for _, pf := range list {
			dw.WriteUint8(bincodec.PackBits8(pf.FieldMaySuspend))
			dw.WriteUint8(pf.ParamIdx)
			dw.WriteUvarint(uint64(pf.FieldIdxPlus1))
		}
	}
	gftKeys := slices.Sorted(maps.Keys(p.globalFuncTargets))
	dw.WriteCount(len(gftKeys))
	for _, k := range gftKeys {
		dw.WriteInternedString(k)
		dw.WriteInternedStrings(p.globalFuncTargets[k])
	}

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
	dw.WriteCount(len(fkList))
	for _, k := range fkList {
		dw.WriteInternedString(k.CallSym)
		dw.WriteInternedString(k.SlotKey)
		dw.WriteInternedString(p.factoryMethods[k])
	}

	inlKeys := slices.Sorted(maps.Keys(p.inlineSummaries))
	dw.WriteCount(len(inlKeys))
	for _, k := range inlKeys {
		dw.WriteInternedString(k)
		fs := p.inlineSummaries[k]
		summary.EncodeFuncSummary(dw.Encoder, &fs)
	}

	detRaw, err := dw.FinishEnvelope(planDetailMagic[:], planCodecVersion)
	if err != nil {
		return nil, err
	}

	out := make([]byte, 16+len(sumRaw)+len(detRaw))
	copy(out[0:8], planCodecMagic[:])
	binary.LittleEndian.PutUint32(out[8:12], planCodecVersion)
	binary.LittleEndian.PutUint32(out[12:16], uint32(len(sumRaw)))
	copy(out[16:16+len(sumRaw)], sumRaw)
	copy(out[16+len(sumRaw):], detRaw)
	return out, nil
}

// UnmarshalProgramFacts decodes and fully validates a serialized ProgramFacts
// snapshot produced by MarshalBinary.
func UnmarshalProgramFacts(data []byte) (*ProgramFacts, error) {
	p, err := UnmarshalProgramFactsLazy(data)
	if err != nil {
		return nil, err
	}
	if err := p.decodeDetails(); err != nil {
		return nil, err
	}
	return p, nil
}

// UnmarshalProgramFactsLazy decodes only the compact summary envelope (header
// flags, package reachability/init facts, and SliceHashes) upfront and defers
// unpacking per-function, interface-slot, factory, and inline tables until the
// first query that requires them.
func UnmarshalProgramFactsLazy(data []byte) (*ProgramFacts, error) {
	if len(data) < 16 {
		return nil, errCorruptPlan
	}
	if !slices.Equal(data[0:8], planCodecMagic[:]) {
		return nil, errCorruptPlan
	}
	if binary.LittleEndian.Uint32(data[8:12]) != planCodecVersion {
		return nil, errCorruptPlan
	}
	sumLen := int(binary.LittleEndian.Uint32(data[12:16]))
	if sumLen <= 0 || 16+sumLen > len(data) {
		return nil, errCorruptPlan
	}
	sumRaw := data[16 : 16+sumLen]
	detRaw := data[16+sumLen:]
	if len(detRaw) < 12 || !slices.Equal(detRaw[0:8], planDetailMagic[:]) || binary.LittleEndian.Uint32(detRaw[8:12]) != planCodecVersion {
		return nil, errCorruptPlan
	}

	d := bincodec.NewDecoder(sumRaw, errCorruptPlan)
	if !d.ReadEnvelopeHeader(planCodecMagic[:], planCodecVersion) {
		return nil, d.Err()
	}
	r := binReader{Decoder: d}

	p := &ProgramFacts{}
	hdrFlags := r.ReadUvarint()
	if r.Err() == nil && hdrFlags & ^uint64(0x7ffff) != 0 {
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
	p.reflectCallReflectReach = hdrFlags&(1<<16) != 0
	p.reflectCallMethodReach = hdrFlags&(1<<17) != 0
	p.mainMaySuspend = hdrFlags&(1<<18) != 0
	p.summaryQuickFlagsSet = true
	p.caps.RuntimeInitFlags = goir.RuntimeInitFlags(r.ReadUint8())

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
	p.detailRaw = detRaw
	p.detailRawLen = int64(len(detRaw))
	p.hasLazyDetails = len(detRaw) > 0
	return p, nil
}

func (p *ProgramFacts) decodeDetails() error {
	if len(p.detailRaw) == 0 {
		return nil
	}
	d := bincodec.NewDecoder(p.detailRaw, errCorruptPlan)
	if !d.ReadEnvelopeHeader(planDetailMagic[:], planCodecVersion) {
		return d.Err()
	}
	r := binReader{Decoder: d}

	p.visibleTypes = r.readStringSet()
	p.liveMethodNames = r.ReadInternedStrings()
	if len(p.liveMethodNames) > 0 {
		p.liveMethodNamesHash = computeLiveMethodNamesHash(p.liveMethodNames)
	}

	if nFuncs := r.ReadCountMin(3); r.Err() == nil {
		p.funcs = make(map[string]FuncFacts, nFuncs)
		for range nFuncs {
			k := r.ReadInternedString()
			ffFlags := r.ReadUvarint()
			if r.Err() == nil && ffFlags & ^uint64(0x3fff) != 0 {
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
				mayNilFault:       ffFlags&(1<<11) != 0,
				mayRecover:        ffFlags&(1<<9) != 0,
				mayBareRecover:    ffFlags&(1<<12) != 0,
				deferBareRecover:  ffFlags&(1<<13) != 0,
				noNormalSafepoint: ffFlags&(1<<4) != 0,
				baseMaySuspend:    ffFlags&(1<<5) != 0,
				mayAlloc:          ffFlags&(1<<7) != 0,
				pkgInternal:       ffFlags&(1<<10) != 0,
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
			if r.Err() == nil && sfFlags & ^uint8(0x3f) != 0 {
				r.Failf("invalid IfaceSlotFacts flags 0x%x", sfFlags)
			}
			sf.hasBi = sfFlags&(1<<0) != 0
			sf.noSuspend = sfFlags&(1<<1) != 0
			sf.noPanic = sfFlags&(1<<2) != 0
			sf.noRecover = sfFlags&(1<<3) != 0
			sf.noSafepoint = sfFlags&(1<<4) != 0
			sf.noBareRecover = sfFlags&(1<<5) != 0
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

	if nPI := r.ReadCountMin(2); r.Err() == nil && nPI > 0 {
		p.paramIfaceSlots = make(map[string][]ParamIfaceSlotFact, nPI)
		for range nPI {
			k := r.ReadInternedString()
			nList := r.ReadCountMin(3)
			if r.Err() != nil {
				break
			}
			list := make([]ParamIfaceSlotFact, nList)
			for i := range nList {
				f := r.ReadUint8()
				if r.Err() == nil && f & ^uint8(0x07) != 0 {
					r.Failf("invalid ParamIfaceSlotFact flags 0x%x", f)
					break
				}
				sf := ParamIfaceSlotFact{
					ParamIdx:      r.ReadUint8(),
					ViaTypeAssert: f&(1<<0) != 0,
					ViaSliceElem:  f&(1<<1) != 0,
				}
				if f&(1<<2) != 0 {
					v := r.ReadUvarint()
					if r.Err() == nil && v > 0xffff {
						r.Failf("FieldIdxPlus1 overflow %d", v)
						break
					}
					sf.FieldIdxPlus1 = uint16(v)
				}
				sf.SlotKey = r.ReadInternedString()
				list[i] = sf
			}
			if r.Err() != nil {
				break
			}
			p.paramIfaceSlots[k] = list
		}
	}
	if nSSR := r.ReadCountMin(2); r.Err() == nil && nSSR > 0 {
		p.slotSuspRecvs = make(map[string][]string, nSSR)
		for range nSSR {
			k := r.ReadInternedString()
			recvs := r.ReadInternedStrings()
			if r.Err() != nil {
				break
			}
			p.slotSuspRecvs[k] = recvs
		}
	}
	if nSafe := r.ReadCountMin(2); r.Err() == nil && nSafe > 0 {
		p.slotSafeRecvs = make(map[string][]string, nSafe)
		for range nSafe {
			k := r.ReadInternedString()
			recvs := r.ReadInternedStrings()
			if r.Err() != nil {
				break
			}
			p.slotSafeRecvs[k] = recvs
		}
	}
	if nFC := r.ReadCountMin(2); r.Err() == nil && nFC > 0 {
		p.factoryClosures = make(map[string]string, nFC)
		for range nFC {
			k, v := r.ReadInternedString(), r.ReadInternedString()
			if r.Err() != nil {
				break
			}
			p.factoryClosures[k] = v
		}
	}
	if nPPI := r.ReadCountMin(2); r.Err() == nil && nPPI > 0 {
		p.paramPureInvoke = make(map[string]uint64, nPPI)
		for range nPPI {
			k, v := r.ReadInternedString(), r.ReadUvarint()
			if r.Err() != nil {
				break
			}
			p.paramPureInvoke[k] = v
		}
	}
	if nPFF := r.ReadCountMin(2); r.Err() == nil && nPFF > 0 {
		p.paramFuncFields = make(map[string][]ParamFuncFieldFact, nPFF)
		for range nPFF {
			k := r.ReadInternedString()
			nList := r.ReadCountMin(3)
			if r.Err() != nil {
				break
			}
			list := make([]ParamFuncFieldFact, nList)
			for i := range nList {
				f := r.ReadUint8()
				if r.Err() == nil && f & ^uint8(0x01) != 0 {
					r.Failf("invalid ParamFuncFieldFact flags 0x%x", f)
					break
				}
				pIdx := r.ReadUint8()
				fp1 := r.ReadUvarint()
				if r.Err() == nil && fp1 > 0xffff {
					r.Failf("ParamFuncFieldFact FieldIdxPlus1 overflow %d", fp1)
					break
				}
				list[i] = ParamFuncFieldFact{
					ParamIdx:        pIdx,
					FieldIdxPlus1:   uint16(fp1),
					FieldMaySuspend: f&(1<<0) != 0,
				}
			}
			if r.Err() != nil {
				break
			}
			p.paramFuncFields[k] = list
		}
	}
	if nGFT := r.ReadCountMin(2); r.Err() == nil && nGFT > 0 {
		p.globalFuncTargets = make(map[string][]string, nGFT)
		for range nGFT {
			k := r.ReadInternedString()
			ts := r.ReadInternedStrings()
			if r.Err() != nil {
				break
			}
			if ts == nil {
				ts = []string{}
			}
			p.globalFuncTargets[k] = ts
		}
	}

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

	if err := r.ExpectEOF(); err != nil {
		return err
	}
	p.detailRaw = nil
	p.detailDecoded.Store(true)
	return nil
}
