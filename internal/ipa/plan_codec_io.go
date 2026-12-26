package ipa

import (
	"encoding/binary"
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
)

type binWriter struct {
	buf     []byte
	strMap  map[string]uint32
	strLens []uint32
	strBlob []byte
	err     error
}

func (w *binWriter) init() {
	w.buf = make([]byte, 0, 8192)
	w.strMap = make(map[string]uint32, 512)
	w.strLens = make([]uint32, 0, 512)
	w.strBlob = make([]byte, 0, 8192)
}

func (w *binWriter) failf(format string, args ...any) {
	if w.err == nil {
		w.err = fmt.Errorf("ipa: "+format, args...)
	}
}

func (w *binWriter) raw(p []byte)  { w.buf = append(w.buf, p...) }
func (w *binWriter) u8(v uint8)    { w.buf = append(w.buf, v) }
func (w *binWriter) uvar(v uint64) { w.buf = binary.AppendUvarint(w.buf, v) }
func (w *binWriter) svar(v int64)  { w.buf = binary.AppendVarint(w.buf, v) }

func (w *binWriter) count(n int) {
	if n < 0 || n > maxCodecItems {
		w.failf("serialized count %d exceeds codec limit %d", n, maxCodecItems)
		return
	}
	w.uvar(uint64(n))
}

func (w *binWriter) str(s string) {
	if s == "" {
		w.uvar(0)
		return
	}
	if id, ok := w.strMap[s]; ok {
		w.uvar(uint64(id))
		return
	}
	if len(w.strLens) >= maxCodecItems || len(w.strBlob)+len(s) > maxCodecStringByte {
		w.failf("serialized string table exceeds codec limits")
		return
	}
	id := uint32(len(w.strLens) + 1)
	w.strMap[s] = id
	w.strLens = append(w.strLens, uint32(len(s)))
	w.strBlob = append(w.strBlob, s...)
	w.uvar(uint64(id))
}

func (w *binWriter) strSlice(ss []string) {
	w.count(len(ss))
	for _, s := range ss {
		w.str(s)
	}
}

func (w *binWriter) u64Slice(vs []uint64) {
	w.count(len(vs))
	for _, v := range vs {
		w.uvar(v)
	}
}

func (w *binWriter) escapeSummary(es EscapeSummary) {
	var mask uint8
	if es.known {
		mask |= 1 << 0
	}
	if es.noEscapeParamMask != 0 {
		mask |= 1 << 1
	}
	if es.readOnlyParamMask != 0 {
		mask |= 1 << 2
	}
	if es.retAliasParamMask != 0 {
		mask |= 1 << 3
	}
	if es.envFieldNoEscapeMask != 0 {
		mask |= 1 << 4
	}
	if len(es.retSlotParamMasks) > 0 {
		mask |= 1 << 5
	}
	w.u8(mask)
	if mask&(1<<1) != 0 {
		w.uvar(es.noEscapeParamMask)
	}
	if mask&(1<<2) != 0 {
		w.uvar(es.readOnlyParamMask)
	}
	if mask&(1<<3) != 0 {
		w.uvar(es.retAliasParamMask)
	}
	if mask&(1<<4) != 0 {
		w.uvar(es.envFieldNoEscapeMask)
	}
	if mask&(1<<5) != 0 {
		w.u64Slice(es.retSlotParamMasks)
	}
}

func (w *binWriter) funcSummary(fs goir.FuncSummary) {
	var rFlags uint8
	if fs.UsesReflect {
		rFlags |= 1 << 0
	}
	if fs.UsesMethodMetadata {
		rFlags |= 1 << 1
	}
	if fs.UsesDynamicIfaceAssert {
		rFlags |= 1 << 2
	}
	if fs.UsesTypeLinks {
		rFlags |= 1 << 3
	}
	if fs.UsesStructOf {
		rFlags |= 1 << 4
	}
	if fs.UsesDirectTypeLinks {
		rFlags |= 1 << 5
	}
	if fs.UsesReflectTypeSynth {
		rFlags |= 1 << 6
	}
	hasBodyHash := fs.InlineBodyHash != ([32]byte{})
	if hasBodyHash {
		rFlags |= 1 << 7
	}
	w.u8(rFlags)
	w.u8(uint8(fs.RuntimeInit))

	var bFlags uint64
	if fs.HasIndirectCall {
		bFlags |= 1 << 0
	}
	if fs.LocalSuspend {
		bFlags |= 1 << 1
	}
	if fs.LocalSafepoint {
		bFlags |= 1 << 2
	}
	if fs.LocalMayPanic {
		bFlags |= 1 << 3
	}
	if fs.HasLoop {
		bFlags |= 1 << 4
	}
	if fs.IsRoot {
		bFlags |= 1 << 5
	}
	if fs.InlineCandidate {
		bFlags |= 1 << 6
	}
	if fs.SuppressLoopPreempt {
		bFlags |= 1 << 7
	}
	if fs.LoopsNoSuspend {
		bFlags |= 1 << 8
	}
	w.uvar(bFlags)

	w.str(fs.Sym)
	w.str(fs.MethodSlotKey)
	w.strSlice(fs.DataRefs)
	w.strSlice(fs.DirectCalls)
	w.strSlice(fs.IfaceCallSlots)
	w.strSlice(fs.IfaceMethodNames)
	w.count(len(fs.BoxedImpls))
	for _, bi := range fs.BoxedImpls {
		w.str(bi.SlotKey)
		w.str(bi.ConcreteMethod)
		w.str(bi.Receiver)
	}
	w.strSlice(fs.BoxedTypes)
	w.strSlice(fs.TypeAssertTypes)
	w.count(len(fs.FuncValSigs))
	for _, fvt := range fs.FuncValSigs {
		w.str(fvt.SigKey)
		w.str(fvt.TargetSym)
	}
	w.strSlice(fs.IndirectCallSigs)
	w.escapeSummary(EscapeSummary{
		noEscapeParamMask:    fs.Escape.NoEscapeParamMask,
		readOnlyParamMask:    fs.Escape.ReadOnlyParamMask,
		retAliasParamMask:    fs.Escape.RetAliasParamMask,
		envFieldNoEscapeMask: fs.Escape.EnvFieldNoEscapeMask,
		retSlotParamMasks:    fs.Escape.RetSlotParamMasks,
	})
	w.str(fs.FactoryReturnType)
	w.svar(int64(fs.InlineCost))
	if hasBodyHash {
		w.raw(fs.InlineBodyHash[:])
	}
}

func (w *binWriter) finish() ([]byte, error) {
	if w.err != nil {
		return nil, w.err
	}
	out := make([]byte, 0, 16+len(w.strLens)*2+len(w.strBlob)+len(w.buf))
	out = append(out, planCodecMagic[:]...)
	out = binary.LittleEndian.AppendUint32(out, planCodecVersion)
	out = binary.AppendUvarint(out, uint64(len(w.strLens)))
	out = binary.AppendUvarint(out, uint64(len(w.strBlob)))
	for _, n := range w.strLens {
		out = binary.AppendUvarint(out, uint64(n))
	}
	out = append(out, w.strBlob...)
	out = append(out, w.buf...)
	return out, nil
}

type binReader struct {
	buf  []byte
	pos  int
	strs []string
	err  error
}

func (r *binReader) failf(format string, args ...any) {
	if r.err == nil {
		r.err = fmt.Errorf("%w: "+format, append([]any{errCorruptPlan}, args...)...)
	}
}

func (r *binReader) take(n int) []byte {
	if r.err != nil {
		return nil
	}
	if n < 0 || n > len(r.buf)-r.pos {
		r.failf("unexpected EOF")
		return nil
	}
	out := r.buf[r.pos : r.pos+n]
	r.pos += n
	return out
}

func (r *binReader) u8() uint8 {
	b := r.take(1)
	if len(b) == 0 {
		return 0
	}
	return b[0]
}

func (r *binReader) u32() uint32 {
	b := r.take(4)
	if len(b) == 0 {
		return 0
	}
	return binary.LittleEndian.Uint32(b)
}

func (r *binReader) uvar() uint64 {
	if r.err != nil {
		return 0
	}
	v, n := binary.Uvarint(r.buf[r.pos:])
	if n <= 0 {
		r.failf("invalid uvarint")
		return 0
	}
	r.pos += n
	return v
}

func (r *binReader) svar() int64 {
	if r.err != nil {
		return 0
	}
	v, n := binary.Varint(r.buf[r.pos:])
	if n <= 0 {
		r.failf("invalid varint")
		return 0
	}
	r.pos += n
	return v
}

func (r *binReader) countMinBytes(minBytesPerItem int) int {
	v := r.uvar()
	if r.err != nil {
		return 0
	}
	if v > maxCodecItems {
		r.failf("count %d exceeds limit", v)
		return 0
	}
	rem := uint64(len(r.buf) - r.pos)
	if minBytesPerItem > 0 && v*uint64(minBytesPerItem) > rem {
		r.failf("count %d exceeds remaining %d bytes", v, rem)
		return 0
	}
	return int(v)
}

func (r *binReader) readStringTable() {
	nStrs := r.countMinBytes(2)
	blobLen := r.uvar()
	if r.err != nil {
		return
	}
	rem := uint64(len(r.buf) - r.pos)
	if blobLen > maxCodecStringByte || blobLen > rem {
		r.failf("string blob length %d invalid", blobLen)
		return
	}
	lens := make([]uint32, nStrs)
	var sum uint64
	for i := range nStrs {
		l := r.uvar()
		if r.err != nil {
			return
		}
		if l == 0 || l > blobLen-sum {
			r.failf("invalid string table entry length %d", l)
			return
		}
		lens[i] = uint32(l)
		sum += l
	}
	if sum != blobLen {
		r.failf("string table length mismatch (%d != %d)", sum, blobLen)
		return
	}
	rawBlob := r.take(int(blobLen))
	if r.err != nil {
		return
	}
	// Single allocation for all interned strings in this Plan.
	blob := string(rawBlob)
	strs := make([]string, nStrs+1)
	off := 0
	for i, l := range lens {
		end := off + int(l)
		strs[i+1] = blob[off:end]
		off = end
	}
	r.strs = strs
}

func (r *binReader) str() string {
	id := r.uvar()
	if r.err != nil {
		return ""
	}
	if id >= uint64(len(r.strs)) {
		r.failf("string id %d out of range (%d)", id, len(r.strs))
		return ""
	}
	return r.strs[id]
}

func (r *binReader) strSlice() []string {
	n := r.countMinBytes(1)
	if r.err != nil || n == 0 {
		return nil
	}
	out := make([]string, n)
	for i := range n {
		out[i] = r.str()
		if r.err != nil {
			return nil
		}
	}
	return out
}

func (r *binReader) u64Slice() []uint64 {
	n := r.countMinBytes(1)
	if r.err != nil || n == 0 {
		return nil
	}
	out := make([]uint64, n)
	for i := range n {
		out[i] = r.uvar()
		if r.err != nil {
			return nil
		}
	}
	return out
}

func (r *binReader) escapeSummary() EscapeSummary {
	var es EscapeSummary
	mask := r.u8()
	if r.err != nil {
		return es
	}
	if mask & ^uint8(0x3f) != 0 {
		r.failf("invalid escape mask 0x%x", mask)
		return es
	}
	es.known = mask&(1<<0) != 0
	if mask&(1<<1) != 0 {
		es.noEscapeParamMask = r.uvar()
	}
	if mask&(1<<2) != 0 {
		es.readOnlyParamMask = r.uvar()
	}
	if mask&(1<<3) != 0 {
		es.retAliasParamMask = r.uvar()
	}
	if mask&(1<<4) != 0 {
		es.envFieldNoEscapeMask = r.uvar()
	}
	if mask&(1<<5) != 0 {
		es.retSlotParamMasks = r.u64Slice()
	}
	return es
}

func (r *binReader) funcSummary() goir.FuncSummary {
	var fs goir.FuncSummary
	rFlags, rtFlags := r.u8(), r.u8()
	bFlags := r.uvar()
	fs.UsesReflect = rFlags&(1<<0) != 0
	fs.UsesMethodMetadata = rFlags&(1<<1) != 0
	fs.UsesDynamicIfaceAssert = rFlags&(1<<2) != 0
	fs.UsesTypeLinks = rFlags&(1<<3) != 0
	fs.UsesStructOf = rFlags&(1<<4) != 0
	fs.UsesDirectTypeLinks = rFlags&(1<<5) != 0
	fs.UsesReflectTypeSynth = rFlags&(1<<6) != 0
	hasBodyHash := rFlags&(1<<7) != 0
	fs.RuntimeInit = goir.RuntimeInitFlags(rtFlags)
	fs.HasIndirectCall = bFlags&(1<<0) != 0
	fs.LocalSuspend = bFlags&(1<<1) != 0
	fs.LocalSafepoint = bFlags&(1<<2) != 0
	fs.LocalMayPanic = bFlags&(1<<3) != 0
	fs.HasLoop = bFlags&(1<<4) != 0
	fs.IsRoot = bFlags&(1<<5) != 0
	fs.InlineCandidate = bFlags&(1<<6) != 0
	fs.SuppressLoopPreempt = bFlags&(1<<7) != 0
	fs.LoopsNoSuspend = bFlags&(1<<8) != 0

	fs.Sym = r.str()
	fs.MethodSlotKey = r.str()
	fs.DataRefs = r.strSlice()
	fs.DirectCalls = r.strSlice()
	fs.IfaceCallSlots = r.strSlice()
	fs.IfaceMethodNames = r.strSlice()
	if nBI := r.countMinBytes(3); r.err == nil && nBI > 0 {
		fs.BoxedImpls = make([]goir.IfaceImpl, nBI)
		for i := range nBI {
			fs.BoxedImpls[i] = goir.IfaceImpl{
				SlotKey:        r.str(),
				ConcreteMethod: r.str(),
				Receiver:       r.str(),
			}
			if r.err != nil {
				return fs
			}
		}
	}
	fs.BoxedTypes = r.strSlice()
	fs.TypeAssertTypes = r.strSlice()
	if nFVT := r.countMinBytes(2); r.err == nil && nFVT > 0 {
		fs.FuncValSigs = make([]goir.FuncSigTarget, nFVT)
		for i := range nFVT {
			fs.FuncValSigs[i] = goir.FuncSigTarget{SigKey: r.str(), TargetSym: r.str()}
			if r.err != nil {
				return fs
			}
		}
	}
	fs.IndirectCallSigs = r.strSlice()
	es := r.escapeSummary()
	fs.Escape.NoEscapeParamMask = es.noEscapeParamMask
	fs.Escape.ReadOnlyParamMask = es.readOnlyParamMask
	fs.Escape.RetAliasParamMask = es.retAliasParamMask
	fs.Escape.EnvFieldNoEscapeMask = es.envFieldNoEscapeMask
	fs.Escape.RetSlotParamMasks = es.retSlotParamMasks
	fs.FactoryReturnType = r.str()
	ic := r.svar()
	if r.err == nil && (ic < -1<<31 || ic > 1<<31-1) {
		r.failf("inline cost %d overflows int32", ic)
		return fs
	}
	fs.InlineCost = int32(ic)
	if hasBodyHash {
		if rawHash := r.take(32); r.err == nil {
			copy(fs.InlineBodyHash[:], rawHash)
		}
	}
	return fs
}
