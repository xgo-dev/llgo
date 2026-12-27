package summary

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"slices"
)

// Digest identifies the metadata read by IPA. Store it in the L2 index
// beside the encoded summary so looking up a plan never decodes GoIR.
// The zero digest denotes a missing summary. Hash identifies the enclosing
// artifact and is excluded. Initializer order is significant. References
// and interface implementations are sets.
func (s *RawSummary) Digest() [32]byte {
	if s == nil {
		return [32]byte{}
	}
	h := sha256.New()
	var buf [8]byte
	writeU8 := func(v uint8) {
		buf[0] = v
		h.Write(buf[:1])
	}
	writeBool := func(b bool) {
		if b {
			writeU8(1)
		} else {
			writeU8(0)
		}
	}
	writeU32 := func(v uint32) {
		binary.LittleEndian.PutUint32(buf[:4], v)
		h.Write(buf[:4])
	}
	writeU64 := func(v uint64) {
		binary.LittleEndian.PutUint64(buf[:8], v)
		h.Write(buf[:8])
	}
	writeStr := func(str string) {
		writeU64(uint64(len(str)))
		h.Write([]byte(str))
	}
	writeReachUses := func(u ReachUses) {
		writeBool(u.UsesReflect)
		writeBool(u.UsesMethodMetadata)
		writeBool(u.UsesDynamicIfaceAssert)
		writeBool(u.UsesTypeLinks)
		writeBool(u.UsesStructOf)
		writeBool(u.UsesDirectTypeLinks)
		writeBool(u.UsesReflectTypeSynth)
		writeU8(uint8(u.RuntimeInit))
	}
	var scratch []string
	writeStrSet := func(names []string) {
		if len(names) == 0 {
			writeU64(0)
			return
		}
		scratch = append(scratch[:0], names...)
		slices.Sort(scratch)
		scratch = slices.Compact(scratch)
		writeU64(uint64(len(scratch)))
		for _, name := range scratch {
			writeStr(name)
		}
	}
	writeStrSliceMap := func(m map[string][]string) {
		if len(m) == 0 {
			writeU64(0)
			return
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		writeU64(uint64(len(keys)))
		for _, k := range keys {
			writeStr(k)
			writeStrSet(m[k])
		}
	}
	writeFuncSigTargets := func(raw []FuncSigTarget) {
		if len(raw) == 0 {
			writeU64(0)
			return
		}
		fvts := slices.Clone(raw)
		slices.SortFunc(fvts, func(a, b FuncSigTarget) int {
			return cmp.Or(cmp.Compare(a.SigKey, b.SigKey), cmp.Compare(a.TargetSym, b.TargetSym))
		})
		fvts = slices.Compact(fvts)
		writeU64(uint64(len(fvts)))
		for _, fvt := range fvts {
			writeStr(fvt.SigKey)
			writeStr(fvt.TargetSym)
		}
	}
	writeTrimmedU64Slice := func(vals []uint64) {
		end := len(vals)
		for end > 0 && vals[end-1] == 0 {
			end--
		}
		writeU64(uint64(end))
		for i := range end {
			writeU64(vals[i])
		}
	}
	writeBoxedImpls := func(rawImpls []IfaceImpl) {
		if len(rawImpls) == 0 {
			writeU64(0)
			return
		}
		impls := slices.Clone(rawImpls)
		slices.SortFunc(impls, func(a, b IfaceImpl) int {
			return cmp.Or(
				cmp.Compare(a.SlotKey, b.SlotKey),
				cmp.Compare(a.ConcreteMethod, b.ConcreteMethod),
				cmp.Compare(a.Receiver, b.Receiver),
			)
		})
		impls = slices.Compact(impls)
		writeU64(uint64(len(impls)))
		for _, bi := range impls {
			writeStr(bi.SlotKey)
			writeStr(bi.ConcreteMethod)
			writeStr(bi.Receiver)
		}
	}

	h.Write([]byte("llgo-goir-raw-summary-v10\x00"))
	writeStr(s.PkgPath)
	writeBool(s.HasCCallback)
	writeBool(s.HasFuncBoxedImpls)

	if r := s.Reach; r == nil {
		writeU8(0)
	} else {
		writeU8(1)
		writeReachUses(r.ReachUses)
		writeStrSet(r.Imports)
		writeStrSet(r.AsmRefs)
		writeBool(r.InitPure)
		writeStrSliceMap(r.SymbolRefs)
		if len(r.GlobalFuncValSigs) == 0 {
			writeU64(0)
		} else {
			syms := make([]string, 0, len(r.GlobalFuncValSigs))
			for sym := range r.GlobalFuncValSigs {
				syms = append(syms, sym)
			}
			slices.Sort(syms)
			writeU64(uint64(len(syms)))
			for _, sym := range syms {
				writeStr(sym)
				writeFuncSigTargets(r.GlobalFuncValSigs[sym])
			}
		}
		writeU64(uint64(len(r.InitStmts)))
		for i := range r.InitStmts {
			st := &r.InitStmts[i]
			writeReachUses(st.ReachUses)
			writeBool(st.Pure)
			writeStrSet(st.Defines)
			writeStrSet(st.Refs)
		}
	}

	funcOrder := make([]int, len(s.Funcs))
	for i := range funcOrder {
		funcOrder[i] = i
	}
	slices.SortStableFunc(funcOrder, func(a, b int) int {
		return cmp.Compare(s.Funcs[a].Sym, s.Funcs[b].Sym)
	})
	writeU64(uint64(len(funcOrder)))
	for _, idx := range funcOrder {
		f := &s.Funcs[idx]
		writeReachUses(f.ReachUses)
		writeStr(f.Sym)
		writeStr(f.MethodSlotKey)
		writeStrSet(f.DataRefs)
		writeStrSet(f.DirectCalls)
		writeStrSet(f.IfaceCallSlots)
		writeStrSet(f.IfaceMethodNames)
		writeBoxedImpls(f.BoxedImpls)
		writeStrSet(f.BoxedTypes)
		writeStrSet(f.TypeAssertTypes)
		writeFuncSigTargets(f.FuncValSigs)
		writeStrSet(f.IndirectCallSigs)
		writeBool(f.HasIndirectCall)
		writeBool(f.LocalSuspend)
		writeBool(f.LocalSafepoint)
		writeBool(f.LocalMayPanic)
		writeBool(f.HasLoop)
		writeBool(f.LoopsNoSuspend)
		writeBool(f.SuppressLoopPreempt)
		writeBool(f.IsRoot)
		writeBool(f.IsDecl)
		writeBool(f.NoInterface)
		writeU64(f.Escape.NoEscapeParamMask)
		writeU64(f.Escape.ReadOnlyParamMask)
		writeU64(f.Escape.RetAliasParamMask)
		writeTrimmedU64Slice(f.Escape.RetSlotParamMasks)
		writeU64(f.Escape.EnvFieldNoEscapeMask)
		if len(f.Escape.CallEdges) > 0 {
			writeU64(f.Escape.BaseNoEscapeMask)
			writeU64(f.Escape.BaseReadOnlyMask)
			writeU64(f.Escape.BaseRetAliasMask)
			writeTrimmedU64Slice(f.Escape.BaseRetSlotMasks)
			writeU64(uint64(len(f.Escape.CallEdges)))
			for _, ce := range f.Escape.CallEdges {
				writeStr(ce.Callee)
				writeU64(uint64(len(ce.ArgParamMasks)))
				for _, m := range ce.ArgParamMasks {
					writeU64(m)
				}
				writeBool(ce.RetEscapes)
				writeBool(ce.RetMutated)
				writeU64(ce.RetSlotMask)
			}
		} else {
			writeU64(0)
		}
		writeStr(f.FactoryReturnType)
		writeU32(uint32(f.InlineCost))
		writeBool(f.InlineCandidate)
		if f.InlineCandidate {
			h.Write(f.InlineBodyHash[:])
		} else {
			var zero [32]byte
			h.Write(zero[:])
		}
	}

	writeBoxedImpls(s.BoxedImpls)
	writeStrSliceMap(s.IfaceMethodSets)
	writeStrSliceMap(s.TypeChildren)

	if len(s.MethodTypeChildren) == 0 {
		writeU64(0)
	} else {
		edges := make([]MethodTypeEdge, len(s.MethodTypeChildren))
		for i, e := range s.MethodTypeChildren {
			ts := slices.Clone(e.Types)
			slices.Sort(ts)
			ts = slices.Compact(ts)
			edges[i] = MethodTypeEdge{Receiver: e.Receiver, MethodKey: e.MethodKey, Types: ts}
		}
		slices.SortFunc(edges, func(a, b MethodTypeEdge) int {
			return cmp.Or(
				cmp.Compare(a.Receiver, b.Receiver),
				cmp.Compare(a.MethodKey, b.MethodKey),
				slices.Compare(a.Types, b.Types),
			)
		})
		edges = slices.CompactFunc(edges, func(a, b MethodTypeEdge) bool {
			return a.Receiver == b.Receiver && a.MethodKey == b.MethodKey && slices.Equal(a.Types, b.Types)
		})
		writeU64(uint64(len(edges)))
		for _, e := range edges {
			writeStr(e.Receiver)
			writeStr(e.MethodKey)
			writeStrSet(e.Types)
		}
	}

	writeStrSet(s.StructTypes)
	writeStrSet(s.TypelinkLeafTypes)
	writeBool(s.HasTypelinks)

	var out [32]byte
	h.Sum(out[:0])
	return out
}
