package goir

import (
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"slices"
)

var (
	rawSummaryCodecMagic = [8]byte{'L', 'L', 'G', 'O', 'S', 'U', 'M', '1'}
	errCorruptSummary    = errors.New("goir: corrupt serialized RawSummary")
)

const (
	rawSummaryCodecVersion uint32 = 3
	maxSummaryCodecItems          = 1 << 20 // 1M items safety bound
	maxSummaryStringBytes         = 64 << 20
)

func packBits(bs ...bool) uint64 {
	var m uint64
	for i, b := range bs {
		if b {
			m |= 1 << uint(i)
		}
	}
	return m
}

func packReachUses(u ReachUses, extraBit7 bool) uint8 {
	return uint8(packBits(
		u.UsesReflect,
		u.UsesMethodMetadata,
		u.UsesDynamicIfaceAssert,
		u.UsesTypeLinks,
		u.UsesStructOf,
		u.UsesDirectTypeLinks,
		u.UsesReflectTypeSynth,
		extraBit7,
	))
}

func unpackReachUses(b, rt uint8) (ReachUses, bool) {
	return ReachUses{
		UsesReflect:            b&(1<<0) != 0,
		UsesMethodMetadata:     b&(1<<1) != 0,
		UsesDynamicIfaceAssert: b&(1<<2) != 0,
		UsesTypeLinks:          b&(1<<3) != 0,
		UsesStructOf:           b&(1<<4) != 0,
		UsesDirectTypeLinks:    b&(1<<5) != 0,
		UsesReflectTypeSynth:   b&(1<<6) != 0,
		RuntimeInit:            RuntimeInitFlags(rt),
	}, b&(1<<7) != 0
}

// EncodeRawSummary deterministically encodes a frozen RawSummary into a
// compact, versioned binary representation with a deduplicated string table so
// repeated package, symbol, and canonical type strings are stored once.
func EncodeRawSummary(s *RawSummary) ([]byte, error) {
	if s == nil {
		return nil, errors.New("goir: cannot encode nil RawSummary")
	}

	var w sumWriter
	w.init()
	w.str(s.PkgPath)
	w.raw(s.Hash[:])
	w.u8(uint8(packBits(s.Reach != nil, s.HasFuncBoxedImpls, s.HasCCallback, s.HasTypelinks)))

	if s.Reach != nil {
		w.reachSummary(s.Reach)
	}

	w.count(len(s.Funcs))
	for i := range s.Funcs {
		w.funcSummary(&s.Funcs[i])
	}

	w.ifaceImpls(s.BoxedImpls)
	w.strSliceMap(s.IfaceMethodSets)
	w.strSliceMap(s.TypeChildren)

	w.count(len(s.MethodTypeChildren))
	for i := range s.MethodTypeChildren {
		e := &s.MethodTypeChildren[i]
		w.str(e.Receiver)
		w.str(e.MethodKey)
		w.strSlice(e.Types)
	}

	w.strSlice(s.StructTypes)
	w.strSlice(s.TypelinkLeafTypes)
	return w.finish()
}

// DecodeRawSummary decodes a binary RawSummary produced by EncodeRawSummary.
func DecodeRawSummary(data []byte) (*RawSummary, error) {
	r := sumReader{buf: data}
	magic := r.take(len(rawSummaryCodecMagic))
	if r.err != nil {
		return nil, fmt.Errorf("%w: truncated header", errCorruptSummary)
	}
	for i := range rawSummaryCodecMagic {
		if magic[i] != rawSummaryCodecMagic[i] {
			return nil, fmt.Errorf("%w: bad magic", errCorruptSummary)
		}
	}
	ver := r.u32()
	if r.err != nil || ver != rawSummaryCodecVersion {
		return nil, fmt.Errorf("%w: unsupported version %d", errCorruptSummary, ver)
	}
	r.readStringTable()
	if r.err != nil {
		return nil, r.err
	}

	s := &RawSummary{PkgPath: r.str()}
	if rawHash := r.take(32); r.err == nil {
		copy(s.Hash[:], rawHash)
	}

	topFlags := r.u8()
	if r.err == nil && topFlags & ^uint8(0x0f) != 0 {
		r.failf("invalid top flags 0x%x", topFlags)
	}
	s.HasFuncBoxedImpls = topFlags&(1<<1) != 0
	s.HasCCallback = topFlags&(1<<2) != 0
	s.HasTypelinks = topFlags&(1<<3) != 0

	if r.err == nil && topFlags&(1<<0) != 0 {
		s.Reach = r.reachSummary()
	}

	// Each FuncSummary needs at least 12 bytes (flags + varint fields).
	if nFuncs := r.countMinBytes(12); r.err == nil && nFuncs > 0 {
		s.Funcs = make([]FuncSummary, nFuncs)
		for i := range nFuncs {
			r.funcSummary(&s.Funcs[i])
			if r.err != nil {
				break
			}
		}
	}

	s.BoxedImpls = r.ifaceImpls()
	s.IfaceMethodSets = r.strSliceMap()
	s.TypeChildren = r.strSliceMap()

	if nMTC := r.countMinBytes(3); r.err == nil && nMTC > 0 {
		s.MethodTypeChildren = make([]MethodTypeEdge, nMTC)
		for i := range nMTC {
			s.MethodTypeChildren[i] = MethodTypeEdge{
				Receiver:  r.str(),
				MethodKey: r.str(),
				Types:     r.strSlice(),
			}
			if r.err != nil {
				break
			}
		}
	}

	s.StructTypes = r.strSlice()
	s.TypelinkLeafTypes = r.strSlice()
	if r.err != nil {
		return nil, r.err
	}
	if r.pos != len(r.buf) {
		return nil, fmt.Errorf("%w: trailing bytes (%d)", errCorruptSummary, len(r.buf)-r.pos)
	}
	return s, nil
}

type sumWriter struct {
	body    []byte
	strMap  map[string]uint32
	strLens []uint32
	strBlob []byte
	err     error
}

func (w *sumWriter) init() {
	w.body = make([]byte, 0, 4096)
	w.strMap = make(map[string]uint32, 256)
	w.strLens = make([]uint32, 0, 256)
	w.strBlob = make([]byte, 0, 4096)
}

func (w *sumWriter) failf(format string, args ...any) {
	if w.err == nil {
		w.err = fmt.Errorf("goir: "+format, args...)
	}
}

func (w *sumWriter) raw(p []byte)  { w.body = append(w.body, p...) }
func (w *sumWriter) u8(v uint8)    { w.body = append(w.body, v) }
func (w *sumWriter) uvar(v uint64) { w.body = binary.AppendUvarint(w.body, v) }
func (w *sumWriter) svar(v int64)  { w.body = binary.AppendVarint(w.body, v) }

func (w *sumWriter) count(n int) {
	if n < 0 || n > maxSummaryCodecItems {
		w.failf("summary count %d exceeds codec limit %d", n, maxSummaryCodecItems)
		return
	}
	w.uvar(uint64(n))
}

func (w *sumWriter) str(s string) {
	if s == "" {
		w.uvar(0)
		return
	}
	if id, ok := w.strMap[s]; ok {
		w.uvar(uint64(id))
		return
	}
	if len(w.strLens) >= maxSummaryCodecItems || len(w.strBlob)+len(s) > maxSummaryStringBytes {
		w.failf("summary string table exceeds codec limits")
		return
	}
	id := uint32(len(w.strLens) + 1)
	w.strMap[s] = id
	w.strLens = append(w.strLens, uint32(len(s)))
	w.strBlob = append(w.strBlob, s...)
	w.uvar(uint64(id))
}

func (w *sumWriter) strSlice(ss []string) {
	w.count(len(ss))
	for _, s := range ss {
		w.str(s)
	}
}

func (w *sumWriter) u64Slice(vs []uint64) {
	w.count(len(vs))
	for _, v := range vs {
		w.uvar(v)
	}
}

func (w *sumWriter) strSliceMap(m map[string][]string) {
	if len(m) == 0 {
		w.uvar(0)
		return
	}
	keys := slices.Sorted(maps.Keys(m))
	w.count(len(keys))
	for _, k := range keys {
		w.str(k)
		w.strSlice(m[k])
	}
}

func (w *sumWriter) ifaceImpls(impls []IfaceImpl) {
	w.count(len(impls))
	for i := range impls {
		w.str(impls[i].SlotKey)
		w.str(impls[i].ConcreteMethod)
		w.str(impls[i].Receiver)
	}
}

func (w *sumWriter) funcSigTargets(fvts []FuncSigTarget) {
	w.count(len(fvts))
	for i := range fvts {
		w.str(fvts[i].SigKey)
		w.str(fvts[i].TargetSym)
	}
}

func (w *sumWriter) reachSummary(r *ReachSummary) {
	w.u8(packReachUses(r.ReachUses, r.InitPure))
	w.u8(uint8(r.RuntimeInit))
	w.strSlice(r.Imports)
	w.strSlice(r.AsmRefs)
	w.strSliceMap(r.SymbolRefs)
	if len(r.GlobalFuncValSigs) == 0 {
		w.uvar(0)
	} else {
		keys := slices.Sorted(maps.Keys(r.GlobalFuncValSigs))
		w.count(len(keys))
		for _, k := range keys {
			w.str(k)
			w.funcSigTargets(r.GlobalFuncValSigs[k])
		}
	}
	w.count(len(r.InitStmts))
	for i := range r.InitStmts {
		st := &r.InitStmts[i]
		w.u8(packReachUses(st.ReachUses, st.Pure))
		w.u8(uint8(st.RuntimeInit))
		w.strSlice(st.Defines)
		w.strSlice(st.Refs)
	}
}

func (w *sumWriter) optUvar(v uint64) {
	if v != 0 {
		w.uvar(v)
	}
}

func (w *sumWriter) optU64Slice(vs []uint64) {
	if len(vs) > 0 {
		w.u64Slice(vs)
	}
}

func (w *sumWriter) localEscape(le *LocalEscape) {
	mask := packBits(
		le.NoEscapeParamMask != 0,
		le.ReadOnlyParamMask != 0,
		le.RetAliasParamMask != 0,
		len(le.RetSlotParamMasks) > 0,
		le.EnvFieldNoEscapeMask != 0,
		le.BaseNoEscapeMask != 0,
		le.BaseReadOnlyMask != 0,
		le.BaseRetAliasMask != 0,
		len(le.BaseRetSlotMasks) > 0,
		len(le.CallEdges) > 0,
	)
	w.uvar(mask)
	w.optUvar(le.NoEscapeParamMask)
	w.optUvar(le.ReadOnlyParamMask)
	w.optUvar(le.RetAliasParamMask)
	w.optU64Slice(le.RetSlotParamMasks)
	w.optUvar(le.EnvFieldNoEscapeMask)
	w.optUvar(le.BaseNoEscapeMask)
	w.optUvar(le.BaseReadOnlyMask)
	w.optUvar(le.BaseRetAliasMask)
	w.optU64Slice(le.BaseRetSlotMasks)
	if mask&(1<<9) != 0 {
		w.count(len(le.CallEdges))
		for i := range le.CallEdges {
			ce := &le.CallEdges[i]
			w.str(ce.Callee)
			w.u64Slice(ce.ArgParamMasks)
			w.u8(uint8(packBits(ce.RetEscapes, ce.RetMutated, ce.RetSlotMask != 0)))
			w.optUvar(ce.RetSlotMask)
		}
	}
}

func (w *sumWriter) funcSummary(fs *FuncSummary) {
	hasBodyHash := fs.InlineBodyHash != ([32]byte{})
	w.u8(packReachUses(fs.ReachUses, hasBodyHash))
	w.u8(uint8(fs.RuntimeInit))
	w.uvar(packBits(fs.HasIndirectCall, fs.LocalSuspend, fs.LocalSafepoint, fs.LocalMayPanic,
		fs.HasLoop, fs.IsRoot, fs.IsDecl, fs.InlineCandidate, fs.SuppressLoopPreempt, fs.LoopsNoSuspend))

	w.str(fs.Sym)
	w.str(fs.MethodSlotKey)
	w.strSlice(fs.DataRefs)
	w.strSlice(fs.DirectCalls)
	w.strSlice(fs.IfaceCallSlots)
	w.strSlice(fs.IfaceMethodNames)
	w.ifaceImpls(fs.BoxedImpls)
	w.strSlice(fs.BoxedTypes)
	w.strSlice(fs.TypeAssertTypes)
	w.funcSigTargets(fs.FuncValSigs)
	w.strSlice(fs.IndirectCallSigs)
	w.localEscape(&fs.Escape)
	w.str(fs.FactoryReturnType)
	w.svar(int64(fs.InlineCost))
	if hasBodyHash {
		w.raw(fs.InlineBodyHash[:])
	}
}

func (w *sumWriter) finish() ([]byte, error) {
	if w.err != nil {
		return nil, w.err
	}
	out := make([]byte, 0, 16+len(w.strLens)*2+len(w.strBlob)+len(w.body))
	out = append(out, rawSummaryCodecMagic[:]...)
	out = binary.LittleEndian.AppendUint32(out, rawSummaryCodecVersion)
	out = binary.AppendUvarint(out, uint64(len(w.strLens)))
	out = binary.AppendUvarint(out, uint64(len(w.strBlob)))
	for _, n := range w.strLens {
		out = binary.AppendUvarint(out, uint64(n))
	}
	out = append(out, w.strBlob...)
	out = append(out, w.body...)
	return out, nil
}

type sumReader struct {
	buf  []byte
	pos  int
	strs []string
	err  error
}

func (r *sumReader) failf(format string, args ...any) {
	if r.err == nil {
		r.err = fmt.Errorf("%w: "+format, append([]any{errCorruptSummary}, args...)...)
	}
}

func (r *sumReader) take(n int) []byte {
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

func (r *sumReader) u8() uint8 {
	if b := r.take(1); len(b) == 1 {
		return b[0]
	}
	return 0
}

func (r *sumReader) u32() uint32 {
	if b := r.take(4); len(b) == 4 {
		return binary.LittleEndian.Uint32(b)
	}
	return 0
}

func (r *sumReader) uvar() uint64 {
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

func (r *sumReader) svar() int64 {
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

func (r *sumReader) countMinBytes(minBytesPerItem int) int {
	v := r.uvar()
	if r.err != nil {
		return 0
	}
	if v > maxSummaryCodecItems {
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

func (r *sumReader) readStringTable() {
	nStrs := r.countMinBytes(2)
	blobLen := r.uvar()
	if r.err != nil {
		return
	}
	rem := uint64(len(r.buf) - r.pos)
	if blobLen > maxSummaryStringBytes || blobLen > rem {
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
			r.failf("invalid string entry length %d", l)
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
	// Single allocation for all interned strings in this summary.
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

func (r *sumReader) str() string {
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

func (r *sumReader) strSlice() []string {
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

func (r *sumReader) u64Slice() []uint64 {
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

func (r *sumReader) strSliceMap() map[string][]string {
	n := r.countMinBytes(2)
	if r.err != nil || n == 0 {
		return nil
	}
	out := make(map[string][]string, n)
	for range n {
		k, v := r.str(), r.strSlice()
		if r.err != nil {
			return nil
		}
		out[k] = v
	}
	return out
}

func (r *sumReader) ifaceImpls() []IfaceImpl {
	n := r.countMinBytes(3)
	if r.err != nil || n == 0 {
		return nil
	}
	out := make([]IfaceImpl, n)
	for i := range n {
		out[i] = IfaceImpl{SlotKey: r.str(), ConcreteMethod: r.str(), Receiver: r.str()}
		if r.err != nil {
			return nil
		}
	}
	return out
}

func (r *sumReader) funcSigTargets() []FuncSigTarget {
	n := r.countMinBytes(2)
	if r.err != nil || n == 0 {
		return nil
	}
	out := make([]FuncSigTarget, n)
	for i := range n {
		out[i] = FuncSigTarget{SigKey: r.str(), TargetSym: r.str()}
		if r.err != nil {
			return nil
		}
	}
	return out
}

func (r *sumReader) reachSummary() *ReachSummary {
	ru, initPure := unpackReachUses(r.u8(), r.u8())
	out := &ReachSummary{
		ReachUses:  ru,
		InitPure:   initPure,
		Imports:    r.strSlice(),
		AsmRefs:    r.strSlice(),
		SymbolRefs: r.strSliceMap(),
	}
	if nGFV := r.countMinBytes(2); r.err == nil && nGFV > 0 {
		out.GlobalFuncValSigs = make(map[string][]FuncSigTarget, nGFV)
		for range nGFV {
			k, v := r.str(), r.funcSigTargets()
			if r.err != nil {
				return nil
			}
			out.GlobalFuncValSigs[k] = v
		}
	}
	if nStmts := r.countMinBytes(4); r.err == nil && nStmts > 0 {
		out.InitStmts = make([]InitStmtSummary, nStmts)
		for i := range nStmts {
			sru, pure := unpackReachUses(r.u8(), r.u8())
			out.InitStmts[i] = InitStmtSummary{
				ReachUses: sru,
				Pure:      pure,
				Defines:   r.strSlice(),
				Refs:      r.strSlice(),
			}
			if r.err != nil {
				return nil
			}
		}
	}
	return out
}

func (r *sumReader) optUvar(mask uint64, bit uint) uint64 {
	if mask&(1<<bit) != 0 {
		return r.uvar()
	}
	return 0
}

func (r *sumReader) optU64Slice(mask uint64, bit uint) []uint64 {
	if mask&(1<<bit) != 0 {
		return r.u64Slice()
	}
	return nil
}

func (r *sumReader) localEscape() LocalEscape {
	var le LocalEscape
	mask := r.uvar()
	if r.err != nil {
		return le
	}
	if mask & ^uint64(0x3ff) != 0 {
		r.failf("invalid escape mask 0x%x", mask)
		return le
	}
	le.NoEscapeParamMask = r.optUvar(mask, 0)
	le.ReadOnlyParamMask = r.optUvar(mask, 1)
	le.RetAliasParamMask = r.optUvar(mask, 2)
	le.RetSlotParamMasks = r.optU64Slice(mask, 3)
	le.EnvFieldNoEscapeMask = r.optUvar(mask, 4)
	le.BaseNoEscapeMask = r.optUvar(mask, 5)
	le.BaseReadOnlyMask = r.optUvar(mask, 6)
	le.BaseRetAliasMask = r.optUvar(mask, 7)
	le.BaseRetSlotMasks = r.optU64Slice(mask, 8)
	if mask&(1<<9) != 0 {
		if nEdges := r.countMinBytes(3); r.err == nil && nEdges > 0 {
			le.CallEdges = make([]EscapeCallEdge, nEdges)
			for i := range nEdges {
				ce := &le.CallEdges[i]
				ce.Callee = r.str()
				ce.ArgParamMasks = r.u64Slice()
				cf := r.u8()
				if r.err == nil && cf & ^uint8(0x07) != 0 {
					r.failf("invalid call edge flags 0x%x", cf)
					return le
				}
				ce.RetEscapes = cf&(1<<0) != 0
				ce.RetMutated = cf&(1<<1) != 0
				ce.RetSlotMask = r.optUvar(uint64(cf), 2)
				if r.err != nil {
					return le
				}
			}
		}
	}
	return le
}

func (r *sumReader) funcSummary(fs *FuncSummary) {
	b, rt := r.u8(), r.u8()
	flags := r.uvar()
	if r.err == nil && flags & ^uint64(0x3ff) != 0 {
		r.failf("invalid func summary flags 0x%x", flags)
		return
	}
	ru, hasBodyHash := unpackReachUses(b, rt)
	fs.ReachUses = ru
	fs.HasIndirectCall = flags&(1<<0) != 0
	fs.LocalSuspend = flags&(1<<1) != 0
	fs.LocalSafepoint = flags&(1<<2) != 0
	fs.LocalMayPanic = flags&(1<<3) != 0
	fs.HasLoop = flags&(1<<4) != 0
	fs.IsRoot = flags&(1<<5) != 0
	fs.IsDecl = flags&(1<<6) != 0
	fs.InlineCandidate = flags&(1<<7) != 0
	fs.SuppressLoopPreempt = flags&(1<<8) != 0
	fs.LoopsNoSuspend = flags&(1<<9) != 0

	fs.Sym = r.str()
	fs.MethodSlotKey = r.str()
	fs.DataRefs = r.strSlice()
	fs.DirectCalls = r.strSlice()
	fs.IfaceCallSlots = r.strSlice()
	fs.IfaceMethodNames = r.strSlice()
	fs.BoxedImpls = r.ifaceImpls()
	fs.BoxedTypes = r.strSlice()
	fs.TypeAssertTypes = r.strSlice()
	fs.FuncValSigs = r.funcSigTargets()
	fs.IndirectCallSigs = r.strSlice()
	fs.Escape = r.localEscape()
	fs.FactoryReturnType = r.str()
	ic := r.svar()
	if r.err == nil && (ic < -1<<31 || ic > 1<<31-1) {
		r.failf("inline cost %d overflows int32", ic)
		return
	}
	fs.InlineCost = int32(ic)
	if hasBodyHash {
		if rawHash := r.take(32); r.err == nil {
			copy(fs.InlineBodyHash[:], rawHash)
		}
	}
}
