package goir

import (
	"cmp"
	"go/token"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// isAnyUnexportedGlobal reports whether sym names an unexported package-level
// Go global variable in any package (including imported packages accessed via
// generic instantiations or //go:linkname).
func isAnyUnexportedGlobal(sym string) bool {
	if sym == "" || strings.HasPrefix(sym, "(") ||
		strings.HasPrefix(sym, "rtti.") ||
		strings.HasPrefix(sym, "go:") ||
		strings.HasPrefix(sym, "C.") ||
		strings.HasPrefix(sym, "__llgo") {
		return false
	}
	dot := strings.LastIndexByte(sym, '.')
	if dot <= 0 || dot+1 >= len(sym) {
		return false
	}
	rest := sym[dot+1:]
	if strings.ContainsAny(rest, "./()$[]*") {
		return false
	}
	return !token.IsExported(rest)
}

// resolveLocalUnexportedIfaceGlobal reports the unexported interface-typed
// global symbol if v is directly loaded from an unexported package-level
// interface variable (possibly converted or type-asserted).
func resolveLocalUnexportedIfaceGlobal(v Value) string {
	for v.Valid() {
		switch v.Op() {
		case OpConvert:
			if v.NumArgs() == 1 && v.Type().Kind() == TypeInterface && v.Arg(0).Type().Kind() == TypeInterface {
				v = v.Arg(0)
				continue
			}
		case OpSelectN:
			if !v.IsMemory() && v.AuxInt() == 0 && v.NumArgs() == 1 && v.Arg(0).Op() == OpTypeAssert {
				v = v.Arg(0)
				continue
			}
		case OpTypeAssert:
			if v.NumArgs() >= 1 && v.Arg(0).Type().Kind() == TypeInterface {
				v = v.Arg(0)
				continue
			}
		case OpLoad:
			if v.NumArgs() >= 1 {
				addr := unwrapSimpleCopy(v.Arg(0))
				if addr.Valid() && addr.Op() == OpGlobalAddr {
					t := addr.Type()
					if t.Valid() && t.Kind() == TypePointer && t.Elem().Kind() == TypeInterface {
						if g := addr.SymName(); isAnyUnexportedGlobal(g) {
							return g
						}
					}
				}
			}
			return ""
		}
		return ""
	}
	return ""
}

func sortAndCompactGlobalFuncCalls(in []GlobalFuncCall) []GlobalFuncCall {
	if len(in) <= 1 {
		return in
	}
	cmpCall := func(a, b GlobalFuncCall) int {
		return cmp.Or(
			cmp.Compare(a.GlobalSym, b.GlobalSym),
			cmp.Compare(a.SigKey, b.SigKey),
			compareParamCallEdge(a.CallArgs, b.CallArgs),
		)
	}
	slices.SortFunc(in, cmpCall)
	return slices.CompactFunc(in, func(a, b GlobalFuncCall) bool { return cmpCall(a, b) == 0 })
}

func sortAndCompactGlobalIfaceCalls(in []GlobalIfaceCall) []GlobalIfaceCall {
	if len(in) <= 1 {
		return in
	}
	cmpCall := func(a, b GlobalIfaceCall) int {
		return cmp.Or(
			cmp.Compare(a.GlobalSym, b.GlobalSym),
			cmp.Compare(a.SlotKey, b.SlotKey),
		)
	}
	slices.SortFunc(in, cmpCall)
	return slices.CompactFunc(in, func(a, b GlobalIfaceCall) bool { return cmpCall(a, b) == 0 })
}

// analyzePkgUnexportedGlobals extracts whole-program-ready metadata for
// unexported package-level function and interface globals:
//  1. Candidate ImmutableGlobals bindings defined in p (zero-initialized or
//     initialized once in p.init to nil, a static func/closure, or a closure
//     factory call such as sync.OnceFunc).
//  2. Per-function WrittenUnexportedGlobals recording every unexported global
//     (in p or any other package via generic instantiation or //go:linkname)
//     that a function stores to or takes an escaping address of, so IPA can
//     disqualify any global written by any reachable function anywhere in the
//     program.
//  3. Per-function GlobalFuncCalls recording OpCallIndirect sites loaded from
//     any unexported func global (including cross-package generic reads such
//     as fipsSelfTest() inside crypto/ecdsa instantiations).
func analyzePkgUnexportedGlobals(
	p *Package,
	raw *RawSummary,
	fnBySym map[string]Func,
	fsIdx map[string]int,
	resolvedIndirect map[string]map[ssa.ValueID]bool,
) {
	pkgPath := p.PkgPath()
	if pkgPath == "" {
		return
	}

	asmRefs := make(map[string]bool)
	if raw.Reach != nil {
		for _, sym := range raw.Reach.AsmRefs {
			asmRefs[sym] = true
		}
	}

	type defGlobalInfo struct {
		isIface         bool
		storeCount      int
		disqualified    bool
		staticTarget    string
		staticIfaceRecv string
		staticNil       bool
		hasFactory      bool
		factoryEdge     ParamCallEdge
		glob            Global
	}
	defGlobals := make(map[string]*defGlobalInfo)
	for gi := range p.NumGlobals() {
		g := p.Global(gi)
		if g.Sym == "" || g.External || g.Weak || g.Internal || g.IsTLS() || g.IsGLS() || g.ElemCount != 0 {
			continue
		}
		if !isUnexportedPkgGlobal(pkgPath, g.Sym) || asmRefs[g.Sym] {
			continue
		}
		if !p.validTypeID(g.TypeID) {
			continue
		}
		k := p.Type(g.TypeID).Kind()
		if k != TypeFunc && k != TypeInterface {
			continue
		}
		defGlobals[g.Sym] = &defGlobalInfo{
			isIface: k == TypeInterface,
			glob:    g,
		}
	}

	// Pass 1: inspect all OpGlobalAddr uses across every defined function in p.
	// - In p's own init(), a single clean store to a defined func/iface global
	//   populates defGlobals[g]; any other write/escape disqualifies it.
	// - In every other function (and for imported unexported globals in init),
	//   any use of OpGlobalAddr(g) other than plain OpLoad(arg 0) records g in
	//   that function's WrittenUnexportedGlobals so IPA checks reachability.
	for i := range p.NumFuncs() {
		f := p.FuncAt(i)
		if !f.Valid() || !f.IsDefined() {
			continue
		}
		sym := f.Sym()
		idx, hasFS := fsIdx[sym]
		isInit := isPkgInitSym(pkgPath, sym)

		gAddr := make(map[ssa.ValueID]string)
		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := f.Value(blk.ValueID(vi))
				if v.Op() == OpGlobalAddr {
					if g := v.SymName(); isAnyUnexportedGlobal(g) {
						gAddr[v.ID()] = g
					}
				}
			}
		}
		if len(gAddr) == 0 {
			continue
		}

		var written map[string]struct{}
		markWritten := func(g string) {
			if written == nil {
				written = make(map[string]struct{})
			}
			written[g] = struct{}{}
		}

		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := f.Value(blk.ValueID(vi))
				for ai := range v.NumArgs() {
					g, ok := gAddr[v.ArgID(ai)]
					if !ok {
						continue
					}
					if v.Op() == OpLoad && ai == 0 {
						continue
					}
					if isInit {
						if di := defGlobals[g]; di != nil {
							if v.Op() != OpStore || ai != 0 || v.NumArgs() < 2 {
								di.disqualified = true
								continue
							}
							di.storeCount++
							if di.storeCount > 1 {
								di.disqualified = true
								continue
							}
							sv := unwrapSimpleCopy(v.Arg(1))
							if di.isIface {
								iv := sv
								for iv.Valid() {
									if iv.Op() == OpSelectN && !iv.IsMemory() && iv.AuxInt() == 0 && iv.NumArgs() == 1 && iv.Arg(0).Op() == OpMakeIface {
										iv = iv.Arg(0)
										continue
									}
									if iv.Op() == OpConvert && iv.NumArgs() == 1 && iv.Arg(0).Type().Kind() == TypeInterface {
										iv = iv.Arg(0)
										continue
									}
									break
								}
								if iv.Valid() && (iv.Op() == OpConstNil || iv.Op() == OpConstZero) {
									di.staticNil = true
								} else if iv.Valid() && iv.Op() == OpMakeIface && p.validTypeID(iv.AuxType()) {
									srcT := p.Type(iv.AuxType())
									if srcT.Valid() && srcT.Kind() != TypeInterface && srcT.String() != "" {
										di.staticIfaceRecv = srcT.String()
									} else {
										di.disqualified = true
									}
								} else {
									di.disqualified = true
								}
							} else {
								targetSym, _, _, isNil := resolveLocalFuncVal(sv)
								if targetSym != "" {
									di.staticTarget = targetSym
								} else if isNil {
									di.staticNil = true
								} else if sv.Valid() && sv.Op() == OpCall && sv.SymName() != "" {
									di.hasFactory = true
									di.factoryEdge = buildCallEdgeAlways(p, f, sv, &raw.IfaceMethodSets)
								} else {
									di.disqualified = true
								}
							}
							continue
						}
					}
					markWritten(g)
				}
			}
			for ci := range blk.NumControls() {
				if g, ok := gAddr[blk.Control(ci)]; ok {
					if isInit {
						if di := defGlobals[g]; di != nil {
							di.disqualified = true
							continue
						}
					}
					markWritten(g)
				}
			}
		}

		if hasFS && len(written) > 0 {
			raw.Funcs[idx].WrittenUnexportedGlobals = sortedKeys(written)
		}
	}

	// Emit candidate ImmutableGlobals defined in p.
	var imm []ImmutableGlobalBinding
	for g, di := range defGlobals {
		if di.disqualified {
			continue
		}
		if di.storeCount == 0 {
			if di.isIface && di.glob.RelocsLen() >= 1 {
				for ri := range di.glob.RelocsLen() {
					r := di.glob.Reloc(ri)
					if r.Offset == 0 && r.Addend == 0 &&
						(r.Kind == GlobalRelocITab || r.Kind == GlobalRelocTypeDesc) &&
						r.TypeID != 0 && p.validTypeID(r.TypeID) {
						if srcT := p.Type(r.TypeID); srcT.Valid() && srcT.Kind() != TypeInterface {
							imm = append(imm, ImmutableGlobalBinding{
								Sym:       g,
								Kind:      ImmutableGlobalIfaceConcrete,
								IsIface:   true,
								StaticSym: srcT.String(),
							})
						}
						break
					}
				}
				continue
			}
			allZero := true
			for bi := range di.glob.DataLen() {
				if di.glob.DataByte(bi) != 0 {
					allZero = false
					break
				}
			}
			if !allZero {
				continue
			}
			if di.glob.RelocsLen() == 0 {
				imm = append(imm, ImmutableGlobalBinding{
					Sym:     g,
					Kind:    ImmutableGlobalNil,
					IsIface: di.isIface,
				})
			} else if !di.isIface && di.glob.RelocsLen() == 1 {
				r := di.glob.Reloc(0)
				if r.Kind == GlobalRelocFuncVal && r.Offset == 0 && r.Addend == 0 && r.Sym != "" {
					imm = append(imm, ImmutableGlobalBinding{
						Sym:       g,
						Kind:      ImmutableGlobalFunc,
						StaticSym: r.Sym,
					})
				}
			}
		} else if di.storeCount == 1 {
			switch {
			case di.staticNil:
				imm = append(imm, ImmutableGlobalBinding{
					Sym:     g,
					Kind:    ImmutableGlobalNil,
					IsIface: di.isIface,
				})
			case di.staticIfaceRecv != "":
				imm = append(imm, ImmutableGlobalBinding{
					Sym:       g,
					Kind:      ImmutableGlobalIfaceConcrete,
					IsIface:   true,
					StaticSym: di.staticIfaceRecv,
				})
			case di.staticTarget != "":
				imm = append(imm, ImmutableGlobalBinding{
					Sym:       g,
					Kind:      ImmutableGlobalFunc,
					StaticSym: di.staticTarget,
				})
			case di.hasFactory:
				imm = append(imm, ImmutableGlobalBinding{
					Sym:         g,
					Kind:        ImmutableGlobalFactory,
					FactoryEdge: di.factoryEdge,
				})
			}
		}
	}
	if len(imm) > 0 {
		slices.SortFunc(imm, func(a, b ImmutableGlobalBinding) int {
			return cmp.Compare(a.Sym, b.Sym)
		})
		raw.ImmutableGlobals = imm
	}

	// Pass 2: record OpCallIndirect(OpLoad(OpGlobalAddr(g))) for any unexported
	// func global (same-package or imported via generic instantiation).
	for sym, f := range fnBySym {
		if rtcontract.IsNonSuspendingRuntimeIndirect(pkgPath, sym) {
			continue
		}
		idx, ok := fsIdx[sym]
		if !ok {
			continue
		}
		gAddr := make(map[ssa.ValueID]string)
		loadedFrom := make(map[ssa.ValueID]string)
		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := f.Value(blk.ValueID(vi))
				switch v.Op() {
				case OpGlobalAddr:
					g := v.SymName()
					t := v.Type()
					if isAnyUnexportedGlobal(g) && t.Valid() && t.Kind() == TypePointer && t.Elem().Kind() == TypeFunc {
						gAddr[v.ID()] = g
					}
				case OpLoad:
					if v.NumArgs() >= 1 {
						if g, okG := gAddr[v.ArgID(0)]; okG {
							loadedFrom[v.ID()] = g
						}
					}
				case OpConvert:
					if v.NumArgs() == 1 && v.Type().Kind() == TypeFunc && v.Arg(0).Type().Kind() == TypeFunc {
						if g, okG := loadedFrom[v.ArgID(0)]; okG {
							loadedFrom[v.ID()] = g
						}
					}
				}
			}
		}
		if len(loadedFrom) == 0 {
			continue
		}
		var globalCalls []GlobalFuncCall
		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := f.Value(blk.ValueID(vi))
				if v.Op() != OpCallIndirect || v.HasFlag(FlagDirectCall) || v.NumArgs() == 0 {
					continue
				}
				g := loadedFrom[v.ArgID(0)]
				if g == "" {
					continue
				}
				sk := CanonicalFuncSigKey(v.Arg(0).Type())
				if sk == "" {
					continue
				}
				if resolvedIndirect[sym] == nil {
					resolvedIndirect[sym] = make(map[ssa.ValueID]bool)
				}
				resolvedIndirect[sym][v.ID()] = true
				globalCalls = append(globalCalls, GlobalFuncCall{
					GlobalSym: g,
					SigKey:    sk,
					CallArgs:  buildIndirectCallArgsEdge(p, f, v, sk, &raw.IfaceMethodSets),
				})
			}
		}
		if len(globalCalls) > 0 {
			raw.Funcs[idx].GlobalFuncCalls = sortAndCompactGlobalFuncCalls(globalCalls)
		}
	}
}
