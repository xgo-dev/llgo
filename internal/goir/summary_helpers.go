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

	"github.com/xgo-dev/llgo/internal/ssa"
)

// IfaceMethodKey returns the canonical method-table key matching
// reflectdata.methodKey: exported methods use their bare Name; unexported
// methods are qualified with their declaring package path.
func IfaceMethodKey(name, pkgPath, fallbackPkg string) string {
	if name == "" {
		return ""
	}
	if token.IsExported(name) {
		return name
	}
	if pkgPath == "" {
		pkgPath = fallbackPkg
	}
	if pkgPath == "" {
		return name
	}
	return pkgPath + "." + name
}

// MethodSlotKey returns the canonical signature-qualified method key
// (`<IfaceMethodKey>(params)(results)`) for matching concrete methods against
// reachable interface methods during Stage 3 IPA RTA and Stage 6 RTTI pruning.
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
// hash.Hash.Write, and net.Conn.Write) do not collide during Stage 3 IPA
// RTA, devirtualization, escape, or coroutine coloring.
func IfaceCallSlotKey(v Value) string {
	slot, _ := ifaceCallSlotInfo(v)
	return slot
}

func ifaceCallSlotInfo(v Value) (string, []string) {
	base := v.SymName()
	if base == "" || v.NumArgs() == 0 {
		return base, nil
	}
	ifcT := v.Arg(0).Type()
	if !ifcT.Valid() || ifcT.Kind() != TypeInterface || ifcT.NumMethods() <= 1 {
		return base, nil
	}
	reqSlots := IfaceMethodSlots(ifcT)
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

// isReflectMethodLookupSym reports whether sym performs dynamic reflection
// method lookup (mirroring cmd/compile/internal/walk/expr.go usemethod).
func isReflectMethodLookupSym(sym string) bool {
	switch sym {
	case "(reflect.Value).Method",
		"(reflect.Value).MethodByName",
		"(reflect.Value).Methods",
		"(*reflect.Value).Method",
		"(*reflect.Value).MethodByName",
		"(*reflect.Value).Methods",
		"(*reflect.rtype).Method",
		"(*reflect.rtype).MethodByName",
		"(*reflect.rtype).Methods",
		"(*reflect.interfaceType).Method",
		"(*reflect.interfaceType).MethodByName",
		"(*reflect.interfaceType).Methods",
		"(*internal/reflectlite.rtype).Method",
		"(*internal/reflectlite.rtype).MethodByName":
		return true
	}
	return false
}

// isReflectInternalMethodImpl reports whether sym is one of the reflect
// package's own Method/MethodByName/Methods implementation bodies (matching
// cmd/compile/internal/walk/expr.go's exclusion so storing (*rtype).Method in
// reflect.Type's UncommonType for slice.(reflect.Type) does not falsely enable
// NeedsAllMethodTables unless an external caller invokes Method/MethodByName).
func isReflectInternalMethodImpl(sym string) bool {
	if isReflectMethodLookupSym(sym) {
		return true
	}
	switch sym {
	case "(*reflect.rtype).Methods$func1",
		"(reflect.Value).Methods$func1":
		return true
	}
	return false
}

// isReflectMethodLookupSlot reports whether an OpIfaceCall bare slot key
// invokes reflect.Type.Method / MethodByName / Methods dynamically.
func isReflectMethodLookupSlot(bareSlot string) bool {
	if !strings.Contains(bareSlot, "reflect.Method") {
		return false
	}
	return strings.HasPrefix(bareSlot, "Method(") ||
		strings.HasPrefix(bareSlot, "MethodByName(") ||
		strings.HasPrefix(bareSlot, "Methods(")
}

// isReflectMethodMetadataSym reports whether sym observes concrete type
// method-table metadata (such as exported method counts via NumMethod) without
// requiring arbitrary uncalled method bodies to remain callable (Level 1 IPA).
func isReflectMethodMetadataSym(sym string) bool {
	switch sym {
	case "(reflect.Value).NumMethod",
		"(*reflect.Value).NumMethod",
		"(*reflect.rtype).NumMethod",
		"(*reflect.interfaceType).NumMethod",
		"reflect.StructOf",
		"(internal/reflectlite.Value).NumMethod",
		"(*internal/reflectlite.Value).NumMethod",
		"(internal/reflectlite.rtype).NumMethod",
		"(*internal/reflectlite.rtype).NumMethod",
		"(*internal/abi.Type).NumMethod",
		"(*internal/abi.Type).ExportedMethods",
		"(*internal/abi.UncommonType).ExportedMethods",
		"(*internal/abi.UncommonType).Methods":
		return true
	}
	return false
}

// isReflectInternalMethodMetaImpl excludes internal reflect/reflectlite/abi
// helpers (such as packIfaceValueIntoEmptyIface or Value.Elem checking
// NumMethod()==0 strictly on interface types) from falsely enabling Level 1
// concrete method metadata unless external code observes method metadata.
func isReflectInternalMethodMetaImpl(sym string) bool {
	if sym == "reflect.StructOf" {
		return false
	}
	return isAnyReflectPkgSym(sym) ||
		strings.HasPrefix(sym, "internal/abi.") ||
		strings.HasPrefix(sym, "(internal/abi.") ||
		strings.HasPrefix(sym, "(*internal/abi.")
}

// isReflectMethodMetadataSlot reports whether an OpIfaceCall bare slot key
// observes Type.NumMethod() dynamically (e.g. reflect.Type.NumMethod or
// internal/reflectlite.Type.NumMethod).
func isReflectMethodMetadataSlot(bareSlot string) bool {
	return bareSlot == "NumMethod()(int)" || strings.HasPrefix(bareSlot, "NumMethod()(int)#")
}

func isAnyReflectPkgSym(sym string) bool {
	return strings.HasPrefix(sym, "reflect.") ||
		strings.HasPrefix(sym, "(reflect.") ||
		strings.HasPrefix(sym, "(*reflect.") ||
		strings.HasPrefix(sym, "internal/reflectlite.") ||
		strings.HasPrefix(sym, "(internal/reflectlite.") ||
		strings.HasPrefix(sym, "(*internal/reflectlite.")
}

// collectNonEscapingSpawnOrDeferVals identifies OpFuncAddr and OpMakeClosure
// values whose ONLY non-memory uses in f are arg 0 of OpGoSpawn or OpDeferPush
// carrying the exact same static target symbol. Excluding them from FuncValSigs
// prevents `go func() { ... }()` and `defer func() { ... }()` closures from
// polluting closed-world indirect-call signature partitions.
func collectNonEscapingSpawnOrDeferVals(f Func) map[ssa.ValueID]bool {
	// Map OpSelectN(0) of OpMakeClosure back to the OpMakeClosure ValueID.
	originOf := make(map[ssa.ValueID]ssa.ValueID)
	candSym := make(map[ssa.ValueID]string)
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := f.Value(blk.ValueID(vi))
			switch v.Op() {
			case OpFuncAddr, OpMakeClosure:
				if sym := v.SymName(); sym != "" {
					candSym[v.ID()] = sym
				}
			case OpSelectN:
				if !v.IsMemory() && v.AuxInt() == 0 && v.NumArgs() == 1 {
					src := v.Arg(0)
					if src.Op() == OpMakeClosure {
						originOf[v.ID()] = src.ID()
					}
				}
			}
		}
	}
	if len(candSym) == 0 {
		return nil
	}
	escaped := make(map[ssa.ValueID]bool)
	usedStatic := make(map[ssa.ValueID]bool)
	markUse := func(uid ssa.ValueID, consumer Value, argIdx int) {
		orig := uid
		if o, ok := originOf[uid]; ok {
			orig = o
		}
		sym, ok := candSym[orig]
		if !ok {
			return
		}
		if consumer.Op() == OpSelectN && consumer.ArgID(0) == orig {
			if consumer.IsMemory() || consumer.AuxInt() == 0 {
				return
			}
			escaped[orig] = true
			return
		}
		if (consumer.Op() == OpGoSpawn || consumer.Op() == OpDeferPush) &&
			argIdx == 0 && consumer.SymName() == sym {
			usedStatic[orig] = true
			return
		}
		escaped[orig] = true
	}
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := f.Value(blk.ValueID(vi))
			for ai := range v.NumArgs() {
				markUse(v.ArgID(ai), v, ai)
			}
		}
		for ci := range blk.NumControls() {
			cid := blk.Control(ci)
			if o, ok := originOf[cid]; ok {
				cid = o
			}
			if _, ok := candSym[cid]; ok {
				escaped[cid] = true
			}
		}
	}
	var out map[ssa.ValueID]bool
	for id := range candSym {
		if usedStatic[id] && !escaped[id] {
			if out == nil {
				out = make(map[ssa.ValueID]bool)
			}
			out[id] = true
		}
	}
	return out
}

// collectFuncBoxedImpls builds per-function BoxedImpls from the concrete Go
// types boxed by OpMakeIface inside fnSym, including reachable component types
// (struct fields, pointer/slice/array/map/chan elements) for reflect.Value.Interface
// soundness. Uses implCache to compute each concrete type's method set once.
func (b *pkgBuilder) collectFuncBoxedImpls(fnSym string, directCache, compCache map[gotypes.Type][]IfaceImpl) []IfaceImpl {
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
			impls = b.computeTypeBoxedImpls(t, isDirect)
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
			cmp.Compare(a.Receiver, c.Receiver),
		)
	})
	return slices.Compact(out)
}

func (b *pkgBuilder) computeTypeBoxedImpls(concreteGoT gotypes.Type, isDirect bool) []IfaceImpl {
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
		if !ok || fn == nil {
			continue
		}
		if len(sel.Index()) > 1 && !fn.Exported() && fn.Pkg() != nil && fn.Pkg() != b.rawPkg {
			fnSig, _ := fn.Type().(*gotypes.Signature)
			if fnSig == nil || fnSig.Recv() == nil {
				continue
			}
			if _, isIface := gotypes.Unalias(fnSig.Recv().Type()).Underlying().(*gotypes.Interface); isIface {
				continue
			}
			out = append(out, IfaceImpl{
				SlotKey:        canonicalIfaceSlotKey(fn, b.localNamedScope),
				ConcreteMethod: b.funcSym(fn),
				Receiver:       recvName,
			})
			continue
		}
		slotKey := canonicalIfaceSlotKey(fn, b.localNamedScope)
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
