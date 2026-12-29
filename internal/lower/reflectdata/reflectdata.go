// Package reflectdata emits Go 1.24+ internal/abi-compatible RTTI type
// descriptors, per-package compiled typelinks tables (`$typelinks` /
// `$registerTypelinks`), compiler-synthesized *funcval Eq/Hash routines,
// value-receiver itab wrapper thunks, and interface itables during Stage 6
// lowering (mirroring cmd/compile/internal/reflectdata).
//
// Descriptor ABI notes:
//   - Every emitted type descriptor begins with the exact Go 1.24+
//     internal/abi.Type header (48 B on 64-bit/Wasm32, 32 B on ILP32) followed
//     immediately by the kind-specific abi.*Type extension (MapType, PtrType,
//     SliceType, ArrayType, ChanType, FuncType, StructType, InterfaceType) and
//     optional UncommonType + Method array.
//   - Equal (abi.Type.Equal) and Hasher (abi.MapType.Hasher) store Go 1-word
//     *funcval closure globals (rtti.eqval.* / rtti.hashval.*) whose offset-0
//     word relocates to the actual rtti.eq.* / rtti.hash.* function, backed by
//     runtime overlay alg implementations (memequal, strequal, interequal,
//     nilinterequal, memhash, memhash32, memhash64, strhash, f32hash, f64hash,
//     c64hash, c128hash, interhash, nilinterhash).
//   - Because LLGo links via standard system linkers (ld64/lld/wasm-ld),
//     NameOff fields store direct byte offsets to abi.Name payloads embedded in
//     the same descriptor global, and TypeOff/TextOff fields use tagged
//     in-descriptor indirection offsets (1<<29 | slotOff) pointing to
//     RelocAbsPtr slots in the same descriptor global (zero cross-symbol Rel32).
//   - abi.ITab ({Inter, Type, Hash uint32, Fun [N]uintptr}) matches Go 1.24+
//     layouts across LP64, Wasm32, and ILP32; value-receiver interface methods
//     install synthesized *T -> T wrapper thunks (rtti.thunk.<methodSym>).
package reflectdata

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/typelayout"
	"github.com/xgo-dev/llgo/target"
)

// Options configures Stage 6 RTTI, Eq/Hash, thunk, and itable emission.
type Options struct {
	// Set only when IPA proves that the reachable program does not require full
	// callable method tables (Level 2). When PruneMethodTables is true:
	//   - If KeepMethodMetadata is true (Level 1 MethodMetadataObservable, e.g.
	//     reflect.Type.NumMethod / reflect.Value.NumMethod), UncommonType keeps
	//     all concrete method metadata entries (Mcount, Xcount, Name, Mtyp)
	//     while populating Ifn/Tfn ONLY for methods in LiveMethodNames (leaving
	//     Ifn=0, Tfn=0 and skipping thunks for metadata-only dead methods).
	//   - If KeepMethodMetadata is false and LiveMethodNames is non-empty, only
	//     methods matching LiveMethodNames are retained in UncommonType.
	//   - If KeepMethodMetadata is false and LiveMethodNames is empty/nil,
	//     concrete UncommonType method tables are omitted.
	PruneMethodTables  bool
	KeepMethodMetadata bool
	LiveMethodNames    map[string]bool
	// DropStructFields optionally reports whether abi.StructType.Fields may be
	// omitted for a reflect-unobserved struct with canonical key typeKey.
	DropStructFields func(typeKey string) bool
	// SkipTypelinks disables emitting <pkg>.$typelinks, <pkg>.$typelinkNode, and
	// <pkg>.$registerTypelinks when whole-program IPA proves typelinks are unused.
	SkipTypelinks bool
	// TypelinkVisible optionally reports whether a leaf/named canonical type key
	// is reflect-visible so $typelinks retains only unnamed composite types
	// constructible from reflect-visible types.
	TypelinkVisible func(typeKey string) bool
	// OpenWorldTypelinks retains all emitted data types in $typelinks (used for
	// dynamic plugin hosts and direct external reflect.typelinks callers).
	OpenWorldTypelinks bool
	Target             *target.Spec
	// GoVersion selects Go-version-specific RTTI ABI layouts (Go 1.24-1.26 vs
	// Go 1.27+ abi.MapType and Go 1.24-1.25 KindDirectIface vs Go 1.26+
	// TFlagDirectIface). Defaults to the host Go minor version when empty.
	GoVersion string
	// CallConv selects the calling convention for synthesized Eq/Hash routines
	// (defaults to lir.CCGo when CallConvGo / zero).
	CallConv directive.CallConv
	// HideInternalSymbols emits RTTI descriptors and method declarations with
	// VisHidden in executable/archive builds to eliminate dynamic export/weak-def bloat.
	HideInternalSymbols bool
	// KeepAuthoritativeMethodTypes emits LinkWeakODR descriptors in a type's
	// declaring package for method-bearing concrete types so LLVM -O2 GlobalDCE
	// cannot strip descriptors referenced across packages by guarded
	// devirtualization ($type.<recv>) while link-time GC still strips dead types.
	KeepAuthoritativeMethodTypes bool
	// FuncRelocSigs, when non-nil, records exact Go signatures for function
	// symbols referenced from itabs and uncommon method tables.
	FuncRelocSigs map[string]FuncRelocSig
	// EmitEHWrap enables symbol-independent runtime.ehEnterWrap/ehLeaveWrap
	// guards on synthesized rtti.thunk.* and rtti.promoted.* wrappers whose
	// target may reach recover() (native EH targets only).
	EmitEHWrap bool
	MayRecover func(sym string) bool
	// Types optionally supplies a shared Stage 6 physical type mapper so
	// reflectdata, staticdata, and lower reuse identical lir.TypeIDs.
	Types *typelayout.Mapper
}

// Go internal/abi.Kind (1..26), LLGo SIMD vector kind (27), TFlag, MapType
// constants, and LLGo static indirect TypeOff/TextOff tag.
const (
	abiKindVector      uint8 = 27
	abiKindDirectIface uint8 = 1 << 5 // Used in Kind_ on Go 1.24-1.25 only

	tflagUncommon      uint8 = 1 << 0
	tflagExtraStar     uint8 = 1 << 1
	tflagNamed         uint8 = 1 << 2
	tflagRegularMemory uint8 = 1 << 3
	tflagDirectIface   uint8 = 1 << 5 // Used in TFlag on Go 1.26+

	abiMapGroupSlots     int64  = 8
	abiMapMaxKeyBytes    int64  = 128
	abiMapMaxElemBytes   int64  = 128
	abiMapNeedKeyUpdate  uint32 = 1 << 0
	abiMapHashMightPanic uint32 = 1 << 1
	abiMapIndirectKey    uint32 = 1 << 2
	abiMapIndirectElem   uint32 = 1 << 3

	// reflectOffIndirTag marks a static TypeOff/TextOff as an indirect pointer
	// slot offset inside the owning type descriptor global (resolved by
	// runtime.rtReflectResolveOff via *(*unsafe.Pointer)(base + slotOff)).
	reflectOffIndirTag int32 = 1 << 29
)

var goirToABIKind = [...]uint8{
	goir.TypeBool:       1,
	goir.TypeInt:        2,
	goir.TypeInt8:       3,
	goir.TypeInt16:      4,
	goir.TypeInt32:      5,
	goir.TypeInt64:      6,
	goir.TypeUint:       7,
	goir.TypeUint8:      8,
	goir.TypeUint16:     9,
	goir.TypeUint32:     10,
	goir.TypeUint64:     11,
	goir.TypeUintptr:    12,
	goir.TypeFloat32:    13,
	goir.TypeFloat64:    14,
	goir.TypeComplex64:  15,
	goir.TypeComplex128: 16,
	goir.TypeArray:      17,
	goir.TypeChan:       18,
	goir.TypeFunc:       19,
	goir.TypeInterface:  20,
	goir.TypeMap:        21,
	goir.TypePointer:    22,
	goir.TypeSlice:      23,
	goir.TypeString:     24,
	goir.TypeStruct:     25,
	goir.TypeUnsafePtr:  26,
	goir.TypeVector:     abiKindVector,
}

// Lower populates Go 1.24+ internal/abi-compatible RTTI globals, *funcval
// synthesized Eq/Hash functions, value-receiver itab wrapper thunks, and itable
// descriptors in cgu for all complete data types in pkg.
func Lower(pkg *goir.Package, cgu *lir.CGU, opts Options) error {
	if pkg == nil {
		return fmt.Errorf("reflectdata: nil goir.Package")
	}
	if cgu == nil {
		return fmt.Errorf("reflectdata: nil lir.CGU")
	}
	if cgu.AddrSize != 2 && cgu.AddrSize != 4 && cgu.AddrSize != 8 {
		return fmt.Errorf("reflectdata: unsupported CGU AddrSize %d", cgu.AddrSize)
	}
	if pkg.AddrSize() != cgu.AddrSize {
		return fmt.Errorf("reflectdata: pkg.AddrSize %d disagrees with CGU.AddrSize %d", pkg.AddrSize(), cgu.AddrSize)
	}
	if opts.Target != nil && opts.Target.PtrSize() != 0 && opts.Target.PtrSize() != cgu.AddrSize {
		return fmt.Errorf("reflectdata: Target.PtrSize %d disagrees with CGU.AddrSize %d", opts.Target.PtrSize(), cgu.AddrSize)
	}

	e := newEmitter(pkg, cgu, opts)
	e.initOptInjectedFilter()
	e.indexAuxTypes()
	e.collectConcreteMethods()
	for i := range pkg.NumTypes() {
		id := goir.TypeID(i)
		if t := pkg.Type(id); isDataType(t) {
			if err := e.emitTypeDescriptor(t); err != nil {
				return err
			}
		}
	}
	e.emitItables()
	e.emitTypelinks()
	return nil
}

func (e *emitter) symVis() lir.Visibility {
	if e.opts.HideInternalSymbols {
		return lir.VisHidden
	}
	return lir.VisDefault
}

type concreteMethod struct {
	name      string
	pkgPath   string
	sym       string      // Direct method symbol, e.g. "(pkg.T).M" or "(*pkg.T).M"
	sig       goir.TypeID // Method function signature (Param(0) is receiver unless sigNoRecv)
	sigNoRecv bool        // True if sig is already receiverless (e.g. embedded iface or OpCall-derived)
	isValRecv bool        // True if real method takes value receiver T (not *T)
	promoted  *promotedMethodSpec
}

type emitter struct {
	pkg                  *goir.Package
	cgu                  *lir.CGU
	tm                   *typelayout.Mapper
	opts                 Options
	summary              *goir.RawSummary
	pkgNames             map[string]string
	goMinor              int
	callConv             lir.CallConv
	wordSize             int64
	addrSize             int64
	i64Align             int64
	seenGlobals          map[string]bool
	seenFuncs            map[string]bool
	symCanonical         map[string]string
	descCache            map[goir.TypeID]string
	keyCache             map[goir.TypeID]string
	ptrToType            map[string]goir.Type
	sliceToElem          map[string]goir.Type
	unnamedFuncByDesc    map[string]goir.Type
	methodsByTy          map[string][]concreteMethod
	callMethodsByTy      map[string][]concreteMethod
	anonMethodsByKey     map[string][]concreteMethod
	noInterfaceByTy      map[string]map[string]bool
	noInterfaceSyms      map[string]bool
	promotedBySym        map[string]*promotedMethodSpec
	origLeafSet          map[string]bool
	localRTTIUsed        map[string]bool
	foreignHasDeclMethod map[string]bool
	emittedTypes         []goir.Type
	emittedTypeSyms      []emittedTypeRef

	hasTypes                                                   bool
	voidT, i1T, i8T, i16T, i32T, i64T, f32T, f64T, ptrT, wordT lir.TypeID
	goPtrMemT, strHdrT, sliceHdrT, ifaceHdrT                   lir.TypeID
	complex64T, complex128T                                    lir.TypeID
	fieldEntryT, imethodT                                      lir.TypeID
	abiTypeSize, fieldEntrySz, imethodSz                       int64
}

func newEmitter(pkg *goir.Package, cgu *lir.CGU, opts Options) *emitter {
	sg := make(map[string]bool, len(cgu.Globals)+pkg.NumTypes()*4)
	for i := range cgu.Globals {
		sg[cgu.Globals[i].Sym] = true
	}
	sf := make(map[string]bool, len(cgu.Funcs)+pkg.NumTypes()*2)
	for _, f := range cgu.Funcs {
		sf[f.Spec.Sym] = true
	}
	ws := pkg.WordSize()
	i64Align := ws
	if opts.Target != nil && opts.Target.Info().I64Align > 0 {
		i64Align = opts.Target.Info().I64Align
	}
	return &emitter{
		pkg:               pkg,
		cgu:               cgu,
		tm:                opts.Types,
		opts:              opts,
		summary:           pkg.Summary(),
		pkgNames:          pkg.PkgNames(),
		goMinor:           resolveGoMinor(opts.GoVersion),
		callConv:          typelayout.LowerCallConv(opts.CallConv),
		wordSize:          ws,
		addrSize:          cgu.AddrSize,
		i64Align:          i64Align,
		seenGlobals:       sg,
		seenFuncs:         sf,
		symCanonical:      make(map[string]string, pkg.NumTypes()),
		descCache:         make(map[goir.TypeID]string, pkg.NumTypes()),
		keyCache:          make(map[goir.TypeID]string, pkg.NumTypes()),
		ptrToType:         make(map[string]goir.Type),
		sliceToElem:       make(map[string]goir.Type),
		unnamedFuncByDesc: make(map[string]goir.Type),
		methodsByTy:       make(map[string][]concreteMethod),
		anonMethodsByKey:  make(map[string][]concreteMethod),
		promotedBySym:     make(map[string]*promotedMethodSpec),
	}
}

func (e *emitter) indexAuxTypes() {
	for i := range e.pkg.NumTypes() {
		t := e.pkg.Type(goir.TypeID(i))
		if !isDataType(t) || t.Name() != "" {
			continue
		}
		switch t.Kind() {
		case goir.TypePointer:
			if elem := t.Elem(); isDataType(elem) {
				desc := e.typeDesc(elem)
				if _, ok := e.ptrToType[desc]; !ok {
					e.ptrToType[desc] = t
				}
			}
		case goir.TypeSlice:
			if elem := t.Elem(); isDataType(elem) {
				desc := e.typeDesc(elem)
				if _, ok := e.sliceToElem[desc]; !ok {
					e.sliceToElem[desc] = t
				}
			}
		case goir.TypeFunc:
			desc := e.typeDesc(t)
			if _, ok := e.unnamedFuncByDesc[desc]; !ok {
				e.unnamedFuncByDesc[desc] = t
			}
		}
	}
}

func (e *emitter) typeDesc(t goir.Type) string {
	if !t.Valid() {
		return "invalid"
	}
	if d, ok := e.descCache[t.ID()]; ok {
		return d
	}
	d := encodeCanonicalType(t, nil)
	e.descCache[t.ID()] = d
	return d
}

func (e *emitter) typeKey(t goir.Type) string {
	if !t.Valid() {
		return "invalid"
	}
	if k, ok := e.keyCache[t.ID()]; ok {
		return k
	}
	k := keyFromCanonicalDesc(t, e.typeDesc(t))
	e.keyCache[t.ID()] = k
	return k
}

func (e *emitter) typeSym(t goir.Type) string { return "rtti.type." + e.typeKey(t) }
func (e *emitter) eqSym(t goir.Type) string {
	if k := sharedAlgKey(t); k != "" {
		return "rtti.eq." + k
	}
	return "rtti.eq." + e.typeKey(t)
}
func (e *emitter) hashSym(t goir.Type) string {
	if k := sharedAlgKey(t); k != "" {
		return "rtti.hash." + k
	}
	return "rtti.hash." + e.typeKey(t)
}
func (e *emitter) eqValSym(t goir.Type) string {
	if k := sharedAlgKey(t); k != "" {
		return "rtti.eqval." + k
	}
	return "rtti.eqval." + e.typeKey(t)
}
func (e *emitter) hashValSym(t goir.Type) string {
	if k := sharedAlgKey(t); k != "" {
		return "rtti.hashval." + k
	}
	return "rtti.hashval." + e.typeKey(t)
}

func (e *emitter) ensureTypes() {
	if e.hasTypes {
		return
	}
	e.hasTypes = true
	if e.tm == nil {
		e.tm = typelayout.NewMapper(e.pkg, e.cgu, e.opts.Target)
	}
	tm := e.tm
	ws := e.wordSize
	e.voidT = tm.VoidT
	e.i1T = tm.I1T
	e.i8T = tm.I8T
	e.i16T = tm.I16T
	e.i32T = tm.I32T
	e.i64T = tm.I64T
	e.f32T = tm.F32T
	e.f64T = tm.F64T
	e.ptrT = tm.PtrT
	e.wordT = tm.WordT
	e.goPtrMemT = tm.GoPtrMemT
	e.ifaceHdrT = tm.IfaceHdrT
	e.strHdrT = tm.StrHdrT
	e.sliceHdrT = tm.SliceHdrT
	e.complex64T = tm.Complex64T
	e.complex128T = tm.Complex128T

	// Go internal/abi.Type header: 4*ws + 16 (48 B on ws=8, 32 B on ws=4).
	e.abiTypeSize = 4*ws + 16
	// abi.StructField: { Name (*byte), Typ (*Type), Offset (uintptr) } = 3*ws.
	e.fieldEntrySz = 3 * ws
	e.fieldEntryT = tm.InternStructType(e.fieldEntrySz, tm.GoPtrAlign, false, e.goPtrMemT, e.goPtrMemT, e.wordT)
	// abi.Imethod: { Name (NameOff int32), Typ (TypeOff int32) } = 8 B.
	e.imethodSz = 8
	e.imethodT = tm.InternStructType(e.imethodSz, min(4, tm.I64Align), false, e.i32T, e.i32T)
}

func (e *emitter) putWord(dst []byte, v uint64) {
	if e.wordSize == 8 {
		binary.LittleEndian.PutUint64(dst, v)
	} else {
		binary.LittleEndian.PutUint32(dst, uint32(v))
	}
}

func (e *emitter) addGlobalIfNew(g lir.Global) {
	if e.seenGlobals[g.Sym] {
		return
	}
	e.seenGlobals[g.Sym] = true
	e.cgu.Globals = append(e.cgu.Globals, g)
}

func (e *emitter) emitABINameGlobal(_, name, tag string, exported, embedded bool) string {
	e.ensureTypes()
	raw := encodeABIName(name, tag, exported, embedded)
	sum := sha256.Sum256(raw)
	sym := "rtti.name." + hex.EncodeToString(sum[:12])
	if !e.seenGlobals[sym] {
		e.addGlobalIfNew(lir.Global{
			Sym: sym, TypeID: e.cgu.AddArrayType(e.i8T, int64(len(raw))),
			Linkage: lir.LinkOnceODR, Vis: lir.VisHidden, Const: true, Align: 1, Data: raw,
		})
	}
	return sym
}

func (e *emitter) emitFuncValGlobal(valSym, fnSym string) string {
	e.ensureTypes()
	if !e.seenGlobals[valSym] {
		e.addGlobalIfNew(lir.Global{
			Sym:     valSym,
			TypeID:  e.goPtrMemT,
			Linkage: lir.LinkOnceODR,
			Vis:     lir.VisHidden,
			Const:   true,
			Align:   int32(e.tm.GoPtrAlign),
			Data:    make([]byte, e.wordSize),
			Relocs:  []lir.Reloc{{Offset: 0, Sym: fnSym, Kind: lir.RelocAbsFuncPtr}},
		})
	}
	return valSym
}

func sortConcreteMethods(ms []concreteMethod) {
	slices.SortFunc(ms, func(a, b concreteMethod) int {
		ea, eb := isExportedName(a.name), isExportedName(b.name)
		if ea != eb {
			if ea {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(a.name, b.name), cmp.Compare(a.pkgPath, b.pkgPath))
	})
}

func (e *emitter) concreteMethodsFor(t goir.Type) []concreteMethod {
	if !t.Valid() || t.Kind() == goir.TypeInterface {
		return nil
	}
	if mk := typeMethodSetKey(t); mk != "" {
		return e.methodsByTy[mk]
	}
	return e.anonMethodsByKey[e.typeKey(t)]
}

// collectConcreteMethods indexes methods under their declared receiver type key
// (`T` for value receivers, `*T` for pointer receivers) and promotes value-
// receiver methods of `T` into `*T`'s method set per Go's method-set rules.
// Anonymous structs (e.g. `struct{ io.Writer; fmt.Stringer }`) are indexed by
// canonical type key so both UncommonType tables and itables see their promoted
// methods. Pointer-receiver methods are NEVER copied into value type `T`.
func (e *emitter) collectConcreteMethods() {
	seen := make(map[string]map[string]bool)
	var valRecvs []string
	seenValRecv := make(map[string]bool)
	seenAnon := make(map[string]map[string]bool)
	var anonValRecvs []goir.Type
	seenAnonValRecv := make(map[goir.TypeID]bool)

	for i := range e.pkg.NumFuncs() {
		fn := e.pkg.FuncAt(i)
		if fn.IsNoInterface() {
			e.recordNoInterfaceFunc(fn)
			continue
		}
		recv, mname, ok := parseMethodSym(fn.Sym())
		if !ok {
			continue
		}
		if fsig := fn.Sig(); fsig.Valid() && fsig.NumParams() > 0 {
			if recvT := fsig.Param(0); recvT.Valid() && typeMethodSetKey(recvT) == "" && recvT.Kind() != goir.TypeInterface {
				tk := e.typeKey(recvT)
				mPkg := e.pkg.PkgPath()
				mk := methodKey(mname, mPkg)
				if seenAnon[tk] == nil {
					seenAnon[tk] = make(map[string]bool)
				}
				if !seenAnon[tk][mk] {
					seenAnon[tk][mk] = true
					isVal := recvT.Kind() != goir.TypePointer
					if isVal && !seenAnonValRecv[recvT.ID()] {
						seenAnonValRecv[recvT.ID()] = true
						anonValRecvs = append(anonValRecvs, recvT)
					}
					e.anonMethodsByKey[tk] = append(e.anonMethodsByKey[tk], concreteMethod{
						name:      mname,
						pkgPath:   mPkg,
						sym:       fn.Sym(),
						sig:       fn.SigID(),
						isValRecv: isVal,
					})
				}
				continue
			}
		}
		mPkg := parseRecvPkgPath(recv, e.pkg.PkgPath())
		mk := methodKey(mname, mPkg)
		if seen[recv] == nil {
			seen[recv] = make(map[string]bool)
		}
		if seen[recv][mk] {
			continue
		}
		seen[recv][mk] = true
		isVal := !strings.HasPrefix(recv, "*")
		if isVal && !seenValRecv[recv] {
			seenValRecv[recv] = true
			valRecvs = append(valRecvs, recv)
		}
		e.methodsByTy[recv] = append(e.methodsByTy[recv], concreteMethod{
			name:      mname,
			pkgPath:   mPkg,
			sym:       fn.Sym(),
			sig:       fn.SigID(),
			isValRecv: isVal,
		})
	}

	// Promote value-receiver methods of T into *T's method set.
	slices.Sort(valRecvs)
	for _, recv := range valRecvs {
		ptrRecv := "*" + recv
		if seen[ptrRecv] == nil {
			seen[ptrRecv] = make(map[string]bool)
		}
		for _, cm := range e.methodsByTy[recv] {
			mk := methodKey(cm.name, cm.pkgPath)
			if seen[ptrRecv][mk] {
				continue
			}
			seen[ptrRecv][mk] = true
			e.methodsByTy[ptrRecv] = append(e.methodsByTy[ptrRecv], cm)
		}
	}
	for _, recvT := range anonValRecvs {
		ptrT, ok := e.ptrToType[e.typeDesc(recvT)]
		if !ok {
			continue
		}
		valKey := e.typeKey(recvT)
		ptrKey := e.typeKey(ptrT)
		if seenAnon[ptrKey] == nil {
			seenAnon[ptrKey] = make(map[string]bool)
		}
		for _, cm := range e.anonMethodsByKey[valKey] {
			mk := methodKey(cm.name, cm.pkgPath)
			if seenAnon[ptrKey][mk] {
				continue
			}
			seenAnon[ptrKey][mk] = true
			e.anonMethodsByKey[ptrKey] = append(e.anonMethodsByKey[ptrKey], cm)
		}
	}

	// Sort each method table in abi.UncommonType order: exported methods first
	// (by name), followed by unexported methods (by name, then pkgPath).
	for k := range e.methodsByTy {
		sortConcreteMethods(e.methodsByTy[k])
	}
	for k := range e.anonMethodsByKey {
		sortConcreteMethods(e.anonMethodsByKey[k])
	}
	e.collectPromotedEmbeddedMethods()
}

func (e *emitter) hasConcreteMethod(recv, mk string) bool {
	for _, cm := range e.methodsByTy[recv] {
		if methodKey(cm.name, cm.pkgPath) == mk {
			return true
		}
	}
	return false
}

// collectCallMethodsByTy lazily indexes cross-package concrete methods
// referenced only via OpCall or RawSummary.BoxedImpls (without a FuncDecl in
// pkg). Invoked only when pkg defines at least one struct with an Embedded
// field, keeping packages without embedded structs completely zero-overhead.
func (e *emitter) collectCallMethodsByTy() {
	if e.callMethodsByTy != nil {
		return
	}
	e.callMethodsByTy = make(map[string][]concreteMethod)
	seenCall := make(map[string]map[string]bool)
	var callValRecvs []string
	seenCallValRecv := make(map[string]bool)
	addCallMethod := func(recv, mname, mPkg, sym string, sigID goir.TypeID) {
		mk := methodKey(mname, mPkg)
		if e.hasConcreteMethod(recv, mk) || (seenCall[recv] != nil && seenCall[recv][mk]) {
			return
		}
		if seenCall[recv] == nil {
			seenCall[recv] = make(map[string]bool)
		}
		seenCall[recv][mk] = true
		isVal := !strings.HasPrefix(recv, "*")
		if isVal && !seenCallValRecv[recv] {
			seenCallValRecv[recv] = true
			callValRecvs = append(callValRecvs, recv)
		}
		e.callMethodsByTy[recv] = append(e.callMethodsByTy[recv], concreteMethod{
			name:      mname,
			pkgPath:   mPkg,
			sym:       sym,
			sig:       sigID,
			sigNoRecv: true,
			isValRecv: isVal,
		})
	}

	for i := range e.pkg.NumFuncs() {
		fn := e.pkg.FuncAt(i)
		if !fn.IsDefined() {
			continue
		}
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op() != goir.OpCall || v.NumArgs() < 1 {
					continue
				}
				sym := v.SymName()
				if e.noInterfaceSyms[sym] {
					continue
				}
				recv, mname, ok := parseMethodSym(sym)
				if !ok {
					continue
				}
				mPkg := parseRecvPkgPath(recv, e.pkg.PkgPath())
				if isExportedName(mname) || mPkg == "" || mPkg == e.pkg.PkgPath() {
					continue
				}
				var expParams []goir.Type
				for ai := 1; ai < v.NumArgs(); ai++ {
					if pt := v.Arg(ai).Type(); pt.Valid() && !pt.IsMemory() {
						expParams = append(expParams, pt)
					}
				}
				var resTypes []goir.Type
				if vt := v.Type(); vt.Valid() && !vt.IsMemory() && vt.Kind() != goir.TypeVoid {
					if vt.IsTuple() {
						for ti := range vt.NumTupleElems() {
							if et := vt.TupleElem(ti); et.Valid() && !et.IsMemory() {
								resTypes = append(resTypes, et)
							}
						}
					} else {
						resTypes = []goir.Type{vt}
					}
				}
				desc := encodeCanonicalFuncParts(expParams, resTypes, false, directive.CallConvGo, nil)
				if sigT, hasSig := e.unnamedFuncByDesc[desc]; hasSig {
					addCallMethod(recv, mname, mPkg, sym, sigT.ID())
				}
			}
		}
	}
	if e.summary != nil && len(e.summary.BoxedImpls) > 0 {
		ifaceSigBySlot := make(map[string]goir.TypeID)
		for i := range e.pkg.NumTypes() {
			it := e.pkg.Type(goir.TypeID(i))
			if !isDataType(it) || it.Kind() != goir.TypeInterface {
				continue
			}
			for mi := range it.NumMethods() {
				im := it.Method(mi)
				mPkg := im.PkgPath
				if !isExportedName(im.Name) && mPkg == "" {
					mPkg = interfacePkgPath(it)
				}
				if sk := goir.MethodSlotKey(im.Name, mPkg, e.pkg.PkgPath(), it.MethodSig(mi), false); sk != "" {
					if _, exists := ifaceSigBySlot[sk]; !exists {
						ifaceSigBySlot[sk] = im.SigID
					}
				}
			}
		}
		for _, impl := range e.summary.BoxedImpls {
			recv, mname, ok := parseMethodSym(impl.ConcreteMethod)
			if !ok {
				continue
			}
			mPkg := parseRecvPkgPath(recv, e.pkg.PkgPath())
			if isExportedName(mname) || mPkg == "" || mPkg == e.pkg.PkgPath() {
				continue
			}
			if sigID := ifaceSigBySlot[impl.SlotKey]; sigID != 0 {
				addCallMethod(recv, mname, mPkg, impl.ConcreteMethod, sigID)
			}
		}
	}
	slices.Sort(callValRecvs)
	for _, recv := range callValRecvs {
		ptrRecv := "*" + recv
		if seenCall[ptrRecv] == nil {
			seenCall[ptrRecv] = make(map[string]bool)
		}
		for _, cm := range e.callMethodsByTy[recv] {
			mk := methodKey(cm.name, cm.pkgPath)
			if e.hasConcreteMethod(ptrRecv, mk) || seenCall[ptrRecv][mk] {
				continue
			}
			seenCall[ptrRecv][mk] = true
			e.callMethodsByTy[ptrRecv] = append(e.callMethodsByTy[ptrRecv], cm)
		}
	}
}
