package goir

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/token"
	gotypes "go/types"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/directive"
)

// MethodSlotKey returns the canonical signature-qualified method key
// (`<IfaceMethodKey>(params)(results)`) for matching concrete methods against
// reachable interface methods during IPA RTA and RTTI pruning.
// Set skipRecv to true when sig is a concrete method signature whose Param(0)
// is the receiver, and false when sig is an interface method signature.
func MethodSlotKey(name, pkgPath, fallbackPkg string, sig Type, skipRecv bool) string {
	mk := IfaceMethodKey(name, pkgPath, fallbackPkg)
	if mk == "" {
		return ""
	}
	ss := canonicalGoIRSigStringFrom(sig, skipRecv, nil)
	if ss == "" {
		return ""
	}
	return mk + ss
}

func methodSlotKeyForFunc(p *Package, f Func) string {
	sym := f.Sym()
	if !strings.HasPrefix(sym, "(") {
		return ""
	}
	idx := strings.LastIndex(sym, ").")
	if idx <= 1 || idx+2 >= len(sym) {
		return ""
	}
	mname := sym[idx+2:]
	if mname == "" || strings.ContainsAny(mname, "$./()") {
		return ""
	}
	mpkg := p.PkgPath()
	if !token.IsExported(mname) {
		base := strings.TrimPrefix(sym[1:idx], "*")
		if !strings.HasPrefix(base, "struct{") && !strings.HasPrefix(base, "interface{") {
			if br := strings.IndexByte(base, '['); br >= 0 {
				base = base[:br]
			}
			if dot := strings.LastIndexByte(base, '.'); dot > 0 {
				mpkg = base[:dot]
			}
		}
	}
	return MethodSlotKey(mname, mpkg, p.PkgPath(), f.Sig(), true)
}

// IfaceMethodSlots returns the sorted list of canonical bare structural method
// slot keys for a non-empty GoIR interface type, matching canonicalIfaceSlotKey.
func IfaceMethodSlots(ifcT Type) []string {
	if !ifcT.Valid() || ifcT.Kind() != TypeInterface || ifcT.NumMethods() == 0 {
		return nil
	}
	pkgPath := ""
	if ifcT.pkg != nil {
		pkgPath = ifcT.pkg.pkgPath
	}
	out := make([]string, ifcT.NumMethods())
	for i := range ifcT.NumMethods() {
		m := ifcT.Method(i)
		out[i] = MethodSlotKey(m.Name, m.PkgPath, pkgPath, ifcT.MethodSig(i), false)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func canonicalGoIRSigString(sig Type, active []TypeID) string {
	return canonicalGoIRSigStringFrom(sig, false, active)
}

func canonicalGoIRSigStringFrom(sig Type, skipRecv bool, active []TypeID) string {
	if !sig.Valid() || sig.Kind() != TypeFunc {
		return ""
	}
	start := 0
	if skipRecv {
		start = 1
	}
	if start > sig.NumParams() {
		return ""
	}
	var sb strings.Builder
	sb.WriteByte('(')
	for i := start; i < sig.NumParams(); i++ {
		if i > start {
			sb.WriteByte(',')
		}
		pt := sig.Param(i)
		if sig.IsVariadic() && i == sig.NumParams()-1 && pt.Kind() == TypeSlice {
			sb.WriteString("...")
			sb.WriteString(canonicalGoIRTypeName(pt.Elem(), active))
			continue
		}
		sb.WriteString(canonicalGoIRTypeName(pt, active))
	}
	sb.WriteString(")(")
	for i := range sig.NumResults() {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(canonicalGoIRTypeName(sig.Result(i), active))
	}
	sb.WriteByte(')')
	return sb.String()
}

func canonicalGoIRTypeName(ct Type, active []TypeID) string {
	if !ct.Valid() {
		return ""
	}
	if name := ct.Name(); name != "" {
		return name
	}
	for i := len(active) - 1; i >= 0; i-- {
		if active[i] == ct.ID() {
			return fmt.Sprintf("@%d", len(active)-i)
		}
	}
	active = append(active, ct.ID())
	switch ct.Kind() {
	case TypePointer:
		return "*" + canonicalGoIRTypeName(ct.Elem(), active)
	case TypeSlice:
		return "[]" + canonicalGoIRTypeName(ct.Elem(), active)
	case TypeArray:
		return fmt.Sprintf("[%d]%s", ct.ArrayLen(), canonicalGoIRTypeName(ct.Elem(), active))
	case TypeVector:
		return fmt.Sprintf("vec[%d]%s", ct.ArrayLen(), canonicalGoIRTypeName(ct.Elem(), active))
	case TypeMap:
		return fmt.Sprintf("map[%s]%s", canonicalGoIRTypeName(ct.Key(), active), canonicalGoIRTypeName(ct.Elem(), active))
	case TypeChan:
		switch ct.ChanDir() {
		case 1:
			return "<-chan " + canonicalGoIRTypeName(ct.Elem(), active)
		case 2:
			return "chan<- " + canonicalGoIRTypeName(ct.Elem(), active)
		default:
			return "chan " + canonicalGoIRTypeName(ct.Elem(), active)
		}
	case TypeFunc:
		return canonicalGoIRSigString(ct, active)
	case TypeInterface:
		if ct.NumMethods() == 0 {
			return "any"
		}
		pkgPath := ""
		if ct.pkg != nil {
			pkgPath = ct.pkg.pkgPath
		}
		parts := make([]string, ct.NumMethods())
		for i := range ct.NumMethods() {
			m := ct.Method(i)
			name := IfaceMethodKey(m.Name, m.PkgPath, pkgPath)
			parts[i] = name + canonicalGoIRSigString(ct.MethodSig(i), active)
		}
		slices.Sort(parts)
		return "interface{" + strings.Join(parts, ";") + "}"
	case TypeStruct:
		if ct.NumFields() == 0 {
			return "struct{}"
		}
		pkgPath := ""
		if ct.pkg != nil {
			pkgPath = ct.pkg.pkgPath
		}
		parts := make([]string, ct.NumFields())
		for i := range ct.NumFields() {
			f := ct.Field(i)
			name := IfaceMethodKey(f.Name, f.PkgPath, pkgPath)
			parts[i] = name + " " + canonicalGoIRTypeName(ct.FieldType(i), active)
			if f.Tag != "" {
				parts[i] += fmt.Sprintf(" %q", f.Tag)
			}
		}
		return "struct{" + strings.Join(parts, ";") + "}"
	default:
		return ct.Kind().String()
	}
}

// IfaceCallSlotKey returns the canonical IPA interface-slot key for an
// OpIfaceCall value. Single-method interfaces (and synthetic non-structural
// test keys) return v.SymName() directly; multi-method interfaces append a
// deterministic 8-hex digest of the full sorted interface method set so
// distinct interfaces sharing a method signature (such as fmt.State.Write,
// hash.Hash.Write, and net.Conn.Write) do not collide during IPA RTA,
// devirtualization, escape, or coroutine coloring.
func IfaceCallSlotKey(v Value) string {
	slot, _ := ifaceCallSlotInfo(v)
	return slot
}

func hashReqSlots(reqSlots []string) string {
	h := sha256.New()
	for i, s := range reqSlots {
		if i > 0 {
			h.Write([]byte{0})
		}
		h.Write([]byte(s))
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return hex.EncodeToString(sum[:4])
}

func ifaceMethodSetHash(ifcT Type) (string, []string) {
	if !ifcT.Valid() || ifcT.Kind() != TypeInterface || ifcT.NumMethods() <= 1 {
		return "", nil
	}
	reqSlots := IfaceMethodSlots(ifcT)
	if len(reqSlots) <= 1 {
		return "", nil
	}
	return hashReqSlots(reqSlots), reqSlots
}

func ifaceCallSlotInfo(v Value) (string, []string) {
	base := v.SymName()
	if base == "" || v.NumArgs() == 0 {
		return base, nil
	}
	recv := v.Arg(0)
	reqSlots := IfaceMethodSlots(recv.Type())
	// If the receiver comes from an interface type assertion `y, ok := x.(I2)`
	// where x has non-empty static interface type I1 (e.g. `s.(io.ByteWriter)`
	// on `s fmt.State`), any concrete value reaching this call MUST implement
	// all methods of both I1 and I2.
	for cur := recv; cur.Valid(); {
		if cur.Op() == OpSelectN && !cur.IsMemory() && cur.AuxInt() == 0 && cur.NumArgs() == 1 && cur.Arg(0).Op() == OpTypeAssert {
			cur = cur.Arg(0)
		}
		if cur.Op() == OpTypeAssert && cur.NumArgs() >= 1 {
			src := cur.Arg(0)
			if srcT := src.Type(); srcT.Valid() && srcT.Kind() == TypeInterface && srcT.NumMethods() > 0 {
				if extra := IfaceMethodSlots(srcT); len(extra) > 0 {
					reqSlots = append(reqSlots, extra...)
				}
			}
			cur = src
			continue
		}
		break
	}
	if len(reqSlots) > 1 {
		slices.Sort(reqSlots)
		reqSlots = slices.Compact(reqSlots)
	}
	if len(reqSlots) <= 1 || !slices.Contains(reqSlots, base) {
		return base, nil
	}
	return base + "#" + hashReqSlots(reqSlots), reqSlots
}

// collectDirectIfaceMethodNames adds the signature-qualified method keys of
// ifcT itself (without recursing into parameter/return/field types) into dst.
func collectDirectIfaceMethodNames(ifcT Type, dst map[string]struct{}) {
	if !ifcT.Valid() || ifcT.Kind() != TypeInterface {
		return
	}
	pkgPath := ""
	if ifcT.pkg != nil {
		pkgPath = ifcT.pkg.pkgPath
	}
	for i := range ifcT.NumMethods() {
		m := ifcT.Method(i)
		if sk := MethodSlotKey(m.Name, m.PkgPath, pkgPath, ifcT.MethodSig(i), false); sk != "" {
			dst[sk] = struct{}{}
		} else if mk := IfaceMethodKey(m.Name, m.PkgPath, pkgPath); mk != "" {
			dst[mk] = struct{}{}
		}
	}
}

// ifaceCallMethodKey returns the signature-qualified method key for the single
// method invoked by an OpIfaceCall instruction (falling back to bare method key
// only for synthetic tests without a GoIR TypeInterface receiver).
func ifaceCallMethodKey(v Value) string {
	sym := v.SymName()
	if sym == "" {
		return ""
	}
	namePart := sym
	if paren := strings.IndexByte(namePart, '('); paren >= 0 {
		namePart = namePart[:paren]
	}
	if v.NumArgs() > 0 {
		if ifcT := v.Arg(0).Type(); ifcT.Valid() && ifcT.Kind() == TypeInterface && ifcT.NumMethods() > 0 {
			pkgPath := ""
			if ifcT.pkg != nil {
				pkgPath = ifcT.pkg.pkgPath
			}
			for i := range ifcT.NumMethods() {
				m := ifcT.Method(i)
				if sk := MethodSlotKey(m.Name, m.PkgPath, pkgPath, ifcT.MethodSig(i), false); sk == sym {
					return sk
				}
			}
			bare := namePart
			if dot := strings.LastIndexByte(bare, '.'); dot >= 0 && dot+1 < len(bare) {
				bare = bare[dot+1:]
			}
			for i := range ifcT.NumMethods() {
				m := ifcT.Method(i)
				if m.Name == bare || IfaceMethodKey(m.Name, m.PkgPath, pkgPath) == namePart {
					if sk := MethodSlotKey(m.Name, m.PkgPath, pkgPath, ifcT.MethodSig(i), false); sk != "" {
						return sk
					}
				}
			}
		}
	}
	if namePart == "" {
		return ""
	}
	if dot := strings.LastIndexByte(namePart, '.'); dot >= 0 && dot+1 < len(namePart) {
		mname := namePart[dot+1:]
		if token.IsExported(mname) {
			return mname
		}
		return namePart
	}
	return namePart
}

// qualifiedIfaceSlotFromGoType returns the canonical IPA interface-slot key
// matching ifaceCallSlotInfo for an embedded *gotypes.Interface receiver.
func qualifiedIfaceSlotFromGoType(base string, ifc *gotypes.Interface, localNames map[*gotypes.TypeName]string) (string, []string) {
	if base == "" || ifc == nil || ifc.NumMethods() <= 1 {
		return base, nil
	}
	reqSlots := make([]string, 0, ifc.NumMethods())
	for i := range ifc.NumMethods() {
		if m := ifc.Method(i); m != nil {
			reqSlots = append(reqSlots, canonicalIfaceSlotKey(m, localNames))
		}
	}
	slices.Sort(reqSlots)
	reqSlots = slices.Compact(reqSlots)
	if len(reqSlots) <= 1 || !slices.Contains(reqSlots, base) {
		return base, nil
	}
	h := sha256.New()
	for i, s := range reqSlots {
		if i > 0 {
			h.Write([]byte{0})
		}
		h.Write([]byte(s))
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return base + "#" + hex.EncodeToString(sum[:4]), reqSlots
}

// collectFuncBoxedImpls builds per-function BoxedImpls from the concrete Go
// types boxed by OpMakeIface inside fnSym, including reachable component types
// (struct fields, pointer/slice/array/map/chan elements) for reflect.Value.Interface
// soundness. Uses implCache to compute each concrete type's method set once.
func (b *pkgBuilder) collectFuncBoxedImpls(
	fnSym string,
	directCache, compCache map[gotypes.Type][]IfaceImpl,
	embIfaceSets map[string][]string,
) []IfaceImpl {
	roots := b.funcBoxedConcretes[fnSym]
	if len(roots) == 0 {
		return nil
	}
	var out []IfaceImpl
	visited := make(map[gotypes.Type]bool, len(roots)*2)
	addType := func(t gotypes.Type, isDirect bool) {
		if t == nil {
			return
		}
		cache := compCache
		if isDirect {
			cache = directCache
		}
		impls, cached := cache[t]
		if !cached {
			impls = b.computeTypeBoxedImpls(t, isDirect, embIfaceSets)
			cache[t] = impls
		}
		out = append(out, impls...)
	}
	var walk func(t gotypes.Type, isDirect, addressable bool)
	walk = func(t gotypes.Type, isDirect, addressable bool) {
		if t == nil {
			return
		}
		u := gotypes.Unalias(t)
		if visited[u] {
			return
		}
		visited[u] = true
		if _, isIface := u.Underlying().(*gotypes.Interface); !isIface {
			addType(t, isDirect)
		}
		switch x := u.Underlying().(type) {
		case *gotypes.Pointer:
			walk(x.Elem(), false, true)
		case *gotypes.Slice:
			elem := x.Elem()
			walk(elem, false, true)
			walk(gotypes.NewPointer(elem), false, false)
		case *gotypes.Array:
			elem := x.Elem()
			walk(elem, false, addressable)
			if addressable {
				walk(gotypes.NewPointer(elem), false, false)
			}
		case *gotypes.Map:
			walk(x.Key(), false, false)
			walk(x.Elem(), false, false)
		case *gotypes.Chan:
			walk(x.Elem(), false, false)
		case *gotypes.Struct:
			for i := range x.NumFields() {
				ft := x.Field(i).Type()
				walk(ft, false, addressable)
				if addressable {
					walk(gotypes.NewPointer(ft), false, false)
				}
			}
		}
	}
	for _, rt := range roots {
		walk(rt, true, false)
	}
	if len(out) == 0 {
		return nil
	}
	slices.SortFunc(out, func(a, c IfaceImpl) int {
		return cmp.Or(
			cmp.Compare(a.SlotKey, c.SlotKey),
			cmp.Compare(a.ConcreteMethod, c.ConcreteMethod),
			cmp.Compare(a.EmbeddedSlot, c.EmbeddedSlot),
			cmp.Compare(a.Receiver, c.Receiver),
		)
	})
	return slices.Compact(out)
}

func (b *pkgBuilder) computeTypeBoxedImpls(concreteGoT gotypes.Type, isDirect bool, embIfaceSets map[string][]string) []IfaceImpl {
	if concreteGoT == nil || containsUninstantiatedTypeParam(concreteGoT, nil) {
		return nil
	}
	mset := gotypes.NewMethodSet(concreteGoT)
	if mset == nil || mset.Len() == 0 {
		return nil
	}
	recvName := canonicalTypeName(concreteGoT, b.localNamedScope)
	out := make([]IfaceImpl, 0, mset.Len())
	for i := range mset.Len() {
		sel := mset.At(i)
		fn, ok := sel.Obj().(*gotypes.Func)
		if !ok || fn == nil || b.isNoInterfaceFunc(fn) {
			continue
		}
		slotKey := canonicalIfaceSlotKey(fn, b.localNamedScope)
		foreignUnexp := len(sel.Index()) > 1 && !fn.Exported() && fn.Pkg() != nil && fn.Pkg() != b.rawPkg
		if len(sel.Index()) > 1 {
			fnSig, _ := fn.Type().(*gotypes.Signature)
			if fnSig != nil && fnSig.Recv() != nil {
				if recvIface, isIface := gotypes.Unalias(fnSig.Recv().Type()).Underlying().(*gotypes.Interface); isIface {
					wrapSym := "(" + recvName + ")." + fn.Name()
					if !foreignUnexp && b.pkg.Func(wrapSym).IsDefined() {
						out = append(out, IfaceImpl{
							SlotKey:        slotKey,
							ConcreteMethod: wrapSym,
							Receiver:       recvName,
						})
					} else {
						embSlot, reqSlots := qualifiedIfaceSlotFromGoType(slotKey, recvIface, b.localNamedScope)
						if embIfaceSets != nil && len(reqSlots) > 1 {
							if _, exists := embIfaceSets[embSlot]; !exists {
								embIfaceSets[embSlot] = reqSlots
							}
						}
						out = append(out, IfaceImpl{
							SlotKey:      slotKey,
							EmbeddedSlot: embSlot,
							Receiver:     recvName,
						})
					}
					continue
				}
			}
		}
		if foreignUnexp {
			fnSig, _ := fn.Type().(*gotypes.Signature)
			if fnSig == nil || fnSig.Recv() == nil {
				continue
			}
			out = append(out, IfaceImpl{
				SlotKey:        slotKey,
				ConcreteMethod: b.funcSym(fn),
				Receiver:       recvName,
			})
			continue
		}
		var concreteSym string
		if isDirect {
			concreteSym = b.boxedMethodSym(concreteGoT, sel, fn)
		} else if len(sel.Index()) > 1 {
			wrapSym := "(" + recvName + ")." + fn.Name()
			if b.pkg.Func(wrapSym).IsDefined() {
				concreteSym = wrapSym
			} else {
				concreteSym = b.funcSym(fn)
			}
		} else {
			concreteSym = b.funcSym(fn)
		}
		out = append(out, IfaceImpl{
			SlotKey:        slotKey,
			ConcreteMethod: concreteSym,
			Receiver:       recvName,
		})
	}
	return out
}

func compareParamCallEdge(a, b ParamCallEdge) int {
	if c := cmp.Compare(a.Callee, b.Callee); c != 0 {
		return c
	}
	if c := cmp.Compare(len(a.StaticArgs), len(b.StaticArgs)); c != 0 {
		return c
	}
	for i := range a.StaticArgs {
		if c := cmp.Or(
			cmp.Compare(a.StaticArgs[i].ParamIdx, b.StaticArgs[i].ParamIdx),
			cmp.Compare(a.StaticArgs[i].TargetSym, b.StaticArgs[i].TargetSym),
		); c != 0 {
			return c
		}
		if a.StaticArgs[i].IsFactoryRet != b.StaticArgs[i].IsFactoryRet {
			if !a.StaticArgs[i].IsFactoryRet {
				return -1
			}
			return 1
		}
	}
	if c := cmp.Compare(len(a.ForwardParams), len(b.ForwardParams)); c != 0 {
		return c
	}
	for i := range a.ForwardParams {
		if c := cmp.Or(
			cmp.Compare(a.ForwardParams[i].CallerParam, b.ForwardParams[i].CallerParam),
			cmp.Compare(a.ForwardParams[i].CalleeParam, b.ForwardParams[i].CalleeParam),
		); c != 0 {
			return c
		}
	}
	if c := cmp.Compare(len(a.IfaceArgs), len(b.IfaceArgs)); c != 0 {
		return c
	}
	for i := range a.IfaceArgs {
		if c := cmp.Or(
			cmp.Compare(a.IfaceArgs[i].ParamIdx, b.IfaceArgs[i].ParamIdx),
			cmp.Compare(a.IfaceArgs[i].ConcreteRecv, b.IfaceArgs[i].ConcreteRecv),
			cmp.Compare(a.IfaceArgs[i].IfaceSetHash, b.IfaceArgs[i].IfaceSetHash),
		); c != 0 {
			return c
		}
	}
	return 0
}

func sortAndCompactParamCallEdges(edges []ParamCallEdge) []ParamCallEdge {
	if len(edges) == 0 {
		return nil
	}
	slices.SortFunc(edges, compareParamCallEdge)
	return slices.CompactFunc(edges, func(a, b ParamCallEdge) bool {
		return compareParamCallEdge(a, b) == 0
	})
}

func compareFactoryCallSite(a, b FactoryCallSite) int {
	if c := compareParamCallEdge(a.FactoryEdge, b.FactoryEdge); c != 0 {
		return c
	}
	return compareParamCallEdge(a.CallArgs, b.CallArgs)
}

func sortAndCompactFactoryCallSites(sites []FactoryCallSite) []FactoryCallSite {
	if len(sites) == 0 {
		return nil
	}
	slices.SortFunc(sites, compareFactoryCallSite)
	return slices.CompactFunc(sites, func(a, b FactoryCallSite) bool {
		return compareFactoryCallSite(a, b) == 0
	})
}

func sortAndCompactParamSigs(ps []ParamSig) []ParamSig {
	if len(ps) == 0 {
		return nil
	}
	slices.SortFunc(ps, func(a, b ParamSig) int {
		return cmp.Or(cmp.Compare(a.ParamIdx, b.ParamIdx), cmp.Compare(a.SigKey, b.SigKey))
	})
	return slices.Compact(ps)
}

func sortAndCompactParamIfaceCalls(items []ParamIfaceCall) []ParamIfaceCall {
	if len(items) == 0 {
		return nil
	}
	slices.SortFunc(items, func(a, b ParamIfaceCall) int {
		if c := cmp.Or(cmp.Compare(a.ParamIdx, b.ParamIdx), cmp.Compare(a.SlotKey, b.SlotKey)); c != 0 {
			return c
		}
		if a.ViaTypeAssert == b.ViaTypeAssert {
			return 0
		}
		if !a.ViaTypeAssert {
			return -1
		}
		return 1
	})
	return slices.Compact(items)
}

// callsWasmImport reports whether f directly references a //go:wasmimport
// declaration in p. Such functions must not be exported for cross-package
// inlining because importing packages do not carry the wasm-import-module
// declaration metadata and would default to module "env" in wasm-ld.
func callsWasmImport(p *Package, f Func) bool {
	if p == nil || !f.Valid() || f.IsDecl() {
		return false
	}
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := f.Value(blk.ValueID(vi))
			switch v.Op() {
			case OpCall, OpForeignCall, OpFuncAddr, OpMakeClosure, OpGoSpawn, OpDeferPush:
				if name := v.SymName(); name != "" {
					if callee := p.Func(name); callee.Valid() && callee.WasmImportMod() != "" {
						return true
					}
				}
			}
		}
	}
	return false
}

// isBlockingNativeCallSym reports whether a native C/stdcall call target (or
// indirect native call when rawSym == "") can emit a runtime.exitsyscall slow
// path during lowering.
func isBlockingNativeCallSym(p *Package, rawSym string) bool {
	if rawSym == "" {
		return true
	}
	if callee := p.Func(rawSym); callee.Valid() && callee.Policy()&PolicyNonBlocking != 0 {
		return false
	}
	cSym := rawSym
	if s, ok := strings.CutPrefix(cSym, "C."); ok {
		cSym = s
	} else if s, ok := strings.CutPrefix(cSym, "stdcall."); ok {
		cSym = s
	}
	return !directive.IsAllowlistedNonBlockingC(cSym)
}
