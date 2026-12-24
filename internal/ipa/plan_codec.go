package ipa

import (
	"cmp"
	"encoding/binary"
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
	planCodecVersion uint32 = 3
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

	// ProgramCaps.
	w.bool(p.caps.UsesReflect)
	w.bool(p.caps.UsesDynamicIfaceAssert)
	w.bool(p.caps.PluginHostOpenWorld)
	w.u8(uint8(p.caps.RuntimeInitFlags))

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
		if err := w.escapeSummary(sf.escape); err != nil {
			return nil, err
		}
	}

	// funcSigNoSuspend (sorted slice of proven non-suspending canonical func sigs).
	noSuspSigs := slices.Sorted(maps.Keys(p.funcSigNoSuspend))
	if err := w.strSlice(noSuspSigs); err != nil {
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
	if p.caps.UsesReflect, err = r.bool(); err != nil {
		return nil, err
	}
	if p.caps.UsesDynamicIfaceAssert, err = r.bool(); err != nil {
		return nil, err
	}
	if p.caps.PluginHostOpenWorld, err = r.bool(); err != nil {
		return nil, err
	}
	rtFlags, err := r.u8()
	if err != nil {
		return nil, err
	}
	p.caps.RuntimeInitFlags = goir.RuntimeInitFlags(rtFlags)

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

	// funcs (each entry >= 4B key + 4 bools + 37B escapeSummary = 45B).
	nFuncs, err := r.countMinBytes(45)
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
		if ff.noNormalSafepoint, err = r.bool(); err != nil {
			return nil, err
		}
		if ff.escape, err = r.escapeSummary(); err != nil {
			return nil, err
		}
		p.funcs[k] = ff
	}

	// ifaceSlots (each entry >= 4B key + 4B mono + 2 bools + 37B escape = 47B).
	nSlots, err := r.countMinBytes(47)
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
		if sf.escape, err = r.escapeSummary(); err != nil {
			return nil, err
		}
		p.ifaceSlots[k] = sf
	}

	// funcSigNoSuspend.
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

	// inlineSummaries (each entry >= 4B key + 96B funcSummary = 100B).
	nInl, err := r.countMinBytes(100)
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

type binWriter struct {
	buf []byte
}

func (w *binWriter) raw(p []byte) { w.buf = append(w.buf, p...) }
func (w *binWriter) u8(v uint8)   { w.buf = append(w.buf, v) }
func (w *binWriter) bool(v bool) {
	if v {
		w.buf = append(w.buf, 1)
	} else {
		w.buf = append(w.buf, 0)
	}
}
func (w *binWriter) u32(v uint32) { w.buf = binary.LittleEndian.AppendUint32(w.buf, v) }
func (w *binWriter) u64(v uint64) { w.buf = binary.LittleEndian.AppendUint64(w.buf, v) }
func (w *binWriter) count(n int) error {
	if n < 0 || n > maxCodecItems {
		return fmt.Errorf("ipa: serialized count %d exceeds codec limit %d", n, maxCodecItems)
	}
	w.u32(uint32(n))
	return nil
}
func (w *binWriter) str(s string) error {
	if err := w.count(len(s)); err != nil {
		return err
	}
	w.buf = append(w.buf, s...)
	return nil
}
func (w *binWriter) strSlice(ss []string) error {
	if err := w.count(len(ss)); err != nil {
		return err
	}
	for _, s := range ss {
		if err := w.str(s); err != nil {
			return err
		}
	}
	return nil
}
func (w *binWriter) u64Slice(vs []uint64) error {
	if err := w.count(len(vs)); err != nil {
		return err
	}
	for _, v := range vs {
		w.u64(v)
	}
	return nil
}
func (w *binWriter) escapeSummary(es EscapeSummary) error {
	w.bool(es.known)
	w.u64(es.noEscapeParamMask)
	w.u64(es.readOnlyParamMask)
	w.u64(es.retAliasParamMask)
	w.u64(es.envFieldNoEscapeMask)
	return w.u64Slice(es.retSlotParamMasks)
}
func (w *binWriter) funcSummary(fs goir.FuncSummary) error {
	w.bool(fs.UsesReflect)
	w.bool(fs.UsesDynamicIfaceAssert)
	w.u8(uint8(fs.RuntimeInit))
	if err := w.str(fs.Sym); err != nil {
		return err
	}
	if err := w.strSlice(fs.DataRefs); err != nil {
		return err
	}
	if err := w.strSlice(fs.DirectCalls); err != nil {
		return err
	}
	if err := w.strSlice(fs.IfaceCallSlots); err != nil {
		return err
	}
	if err := w.count(len(fs.FuncValSigs)); err != nil {
		return err
	}
	for _, fvt := range fs.FuncValSigs {
		if err := w.str(fvt.SigKey); err != nil {
			return err
		}
		if err := w.str(fvt.TargetSym); err != nil {
			return err
		}
	}
	if err := w.strSlice(fs.IndirectCallSigs); err != nil {
		return err
	}
	w.bool(fs.HasIndirectCall)
	w.bool(fs.LocalSuspend)
	w.bool(fs.LocalSafepoint)
	w.bool(fs.HasLoop)
	w.bool(fs.IsRoot)
	w.u64(fs.Escape.NoEscapeParamMask)
	w.u64(fs.Escape.ReadOnlyParamMask)
	w.u64(fs.Escape.RetAliasParamMask)
	w.u64(fs.Escape.EnvFieldNoEscapeMask)
	if err := w.u64Slice(fs.Escape.RetSlotParamMasks); err != nil {
		return err
	}
	if err := w.str(fs.FactoryReturnType); err != nil {
		return err
	}
	w.u32(uint32(fs.InlineCost))
	w.bool(fs.InlineCandidate)
	w.raw(fs.InlineBodyHash[:])
	return nil
}

type binReader struct {
	buf []byte
	pos int
}

func (r *binReader) take(n int) ([]byte, error) {
	if n < 0 || n > len(r.buf)-r.pos {
		return nil, fmt.Errorf("%w: unexpected EOF", errCorruptPlan)
	}
	out := r.buf[r.pos : r.pos+n]
	r.pos += n
	return out, nil
}
func (r *binReader) u8() (uint8, error) {
	b, err := r.take(1)
	if err != nil {
		return 0, err
	}
	return b[0], nil
}
func (r *binReader) bool() (bool, error) {
	v, err := r.u8()
	if err != nil {
		return false, err
	}
	if v > 1 {
		return false, fmt.Errorf("%w: invalid bool byte %d", errCorruptPlan, v)
	}
	return v == 1, nil
}
func (r *binReader) u32() (uint32, error) {
	b, err := r.take(4)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(b), nil
}
func (r *binReader) u64() (uint64, error) {
	b, err := r.take(8)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(b), nil
}
func (r *binReader) countMinBytes(minBytesPerItem int) (int, error) {
	v, err := r.u32()
	if err != nil {
		return 0, err
	}
	if v > maxCodecItems {
		return 0, fmt.Errorf("%w: count %d exceeds limit", errCorruptPlan, v)
	}
	rem := uint64(len(r.buf) - r.pos)
	if minBytesPerItem > 0 && uint64(v)*uint64(minBytesPerItem) > rem {
		return 0, fmt.Errorf("%w: count %d exceeds remaining %d bytes", errCorruptPlan, v, rem)
	}
	return int(v), nil
}
func (r *binReader) str() (string, error) {
	n, err := r.countMinBytes(1)
	if err != nil {
		return "", err
	}
	b, err := r.take(n)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
func (r *binReader) strSlice() ([]string, error) {
	n, err := r.countMinBytes(4)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	out := make([]string, n)
	for i := range n {
		s, err := r.str()
		if err != nil {
			return nil, err
		}
		out[i] = s
	}
	return out, nil
}
func (r *binReader) u64Slice() ([]uint64, error) {
	n, err := r.countMinBytes(8)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	out := make([]uint64, n)
	for i := range n {
		v, err := r.u64()
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}
func (r *binReader) escapeSummary() (EscapeSummary, error) {
	var es EscapeSummary
	var err error
	if es.known, err = r.bool(); err != nil {
		return es, err
	}
	if es.noEscapeParamMask, err = r.u64(); err != nil {
		return es, err
	}
	if es.readOnlyParamMask, err = r.u64(); err != nil {
		return es, err
	}
	if es.retAliasParamMask, err = r.u64(); err != nil {
		return es, err
	}
	if es.envFieldNoEscapeMask, err = r.u64(); err != nil {
		return es, err
	}
	if es.retSlotParamMasks, err = r.u64Slice(); err != nil {
		return es, err
	}
	return es, nil
}
func (r *binReader) funcSummary() (goir.FuncSummary, error) {
	var fs goir.FuncSummary
	var err error
	if fs.UsesReflect, err = r.bool(); err != nil {
		return fs, err
	}
	if fs.UsesDynamicIfaceAssert, err = r.bool(); err != nil {
		return fs, err
	}
	rtFlags, err := r.u8()
	if err != nil {
		return fs, err
	}
	fs.RuntimeInit = goir.RuntimeInitFlags(rtFlags)
	if fs.Sym, err = r.str(); err != nil {
		return fs, err
	}
	if fs.DataRefs, err = r.strSlice(); err != nil {
		return fs, err
	}
	if fs.DirectCalls, err = r.strSlice(); err != nil {
		return fs, err
	}
	if fs.IfaceCallSlots, err = r.strSlice(); err != nil {
		return fs, err
	}
	nFVT, err := r.countMinBytes(8)
	if err != nil {
		return fs, err
	}
	if nFVT > 0 {
		fs.FuncValSigs = make([]goir.FuncSigTarget, nFVT)
		for i := range nFVT {
			if fs.FuncValSigs[i].SigKey, err = r.str(); err != nil {
				return fs, err
			}
			if fs.FuncValSigs[i].TargetSym, err = r.str(); err != nil {
				return fs, err
			}
		}
	}
	if fs.IndirectCallSigs, err = r.strSlice(); err != nil {
		return fs, err
	}
	if fs.HasIndirectCall, err = r.bool(); err != nil {
		return fs, err
	}
	if fs.LocalSuspend, err = r.bool(); err != nil {
		return fs, err
	}
	if fs.LocalSafepoint, err = r.bool(); err != nil {
		return fs, err
	}
	if fs.HasLoop, err = r.bool(); err != nil {
		return fs, err
	}
	if fs.IsRoot, err = r.bool(); err != nil {
		return fs, err
	}
	if fs.Escape.NoEscapeParamMask, err = r.u64(); err != nil {
		return fs, err
	}
	if fs.Escape.ReadOnlyParamMask, err = r.u64(); err != nil {
		return fs, err
	}
	if fs.Escape.RetAliasParamMask, err = r.u64(); err != nil {
		return fs, err
	}
	if fs.Escape.EnvFieldNoEscapeMask, err = r.u64(); err != nil {
		return fs, err
	}
	if fs.Escape.RetSlotParamMasks, err = r.u64Slice(); err != nil {
		return fs, err
	}
	if fs.FactoryReturnType, err = r.str(); err != nil {
		return fs, err
	}
	ic, err := r.u32()
	if err != nil {
		return fs, err
	}
	fs.InlineCost = int32(ic)
	if fs.InlineCandidate, err = r.bool(); err != nil {
		return fs, err
	}
	rawHash, err := r.take(32)
	if err != nil {
		return fs, err
	}
	copy(fs.InlineBodyHash[:], rawHash)
	return fs, nil
}
