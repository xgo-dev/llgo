package ipa

import (
	"encoding/binary"
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
)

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
	w.bool(fs.UsesMethodMetadata)
	w.bool(fs.UsesDynamicIfaceAssert)
	w.bool(fs.UsesTypeLinks)
	w.bool(fs.UsesStructOf)
	w.bool(fs.UsesDirectTypeLinks)
	w.bool(fs.UsesReflectTypeSynth)
	w.u8(uint8(fs.RuntimeInit))
	if err := w.str(fs.Sym); err != nil {
		return err
	}
	if err := w.str(fs.MethodSlotKey); err != nil {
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
	if err := w.strSlice(fs.IfaceMethodNames); err != nil {
		return err
	}
	if err := w.count(len(fs.BoxedImpls)); err != nil {
		return err
	}
	for _, bi := range fs.BoxedImpls {
		if err := w.str(bi.SlotKey); err != nil {
			return err
		}
		if err := w.str(bi.ConcreteMethod); err != nil {
			return err
		}
		if err := w.str(bi.Receiver); err != nil {
			return err
		}
	}
	if err := w.strSlice(fs.BoxedTypes); err != nil {
		return err
	}
	if err := w.strSlice(fs.TypeAssertTypes); err != nil {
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
	w.bool(fs.LocalMayPanic)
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
	if fs.UsesMethodMetadata, err = r.bool(); err != nil {
		return fs, err
	}
	if fs.UsesDynamicIfaceAssert, err = r.bool(); err != nil {
		return fs, err
	}
	if fs.UsesTypeLinks, err = r.bool(); err != nil {
		return fs, err
	}
	if fs.UsesStructOf, err = r.bool(); err != nil {
		return fs, err
	}
	if fs.UsesDirectTypeLinks, err = r.bool(); err != nil {
		return fs, err
	}
	if fs.UsesReflectTypeSynth, err = r.bool(); err != nil {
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
	if fs.MethodSlotKey, err = r.str(); err != nil {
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
	if fs.IfaceMethodNames, err = r.strSlice(); err != nil {
		return fs, err
	}
	nBI, err := r.countMinBytes(12)
	if err != nil {
		return fs, err
	}
	if nBI > 0 {
		fs.BoxedImpls = make([]goir.IfaceImpl, nBI)
		for i := range nBI {
			if fs.BoxedImpls[i].SlotKey, err = r.str(); err != nil {
				return fs, err
			}
			if fs.BoxedImpls[i].ConcreteMethod, err = r.str(); err != nil {
				return fs, err
			}
			if fs.BoxedImpls[i].Receiver, err = r.str(); err != nil {
				return fs, err
			}
		}
	}
	if fs.BoxedTypes, err = r.strSlice(); err != nil {
		return fs, err
	}
	if fs.TypeAssertTypes, err = r.strSlice(); err != nil {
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
	if fs.LocalMayPanic, err = r.bool(); err != nil {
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
