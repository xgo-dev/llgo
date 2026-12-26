package goir

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
)

func sortedKeys(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func sortedFuncSigTargets(m map[FuncSigTarget]struct{}) []FuncSigTarget {
	if len(m) == 0 {
		return nil
	}
	out := make([]FuncSigTarget, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.SortFunc(out, func(a, b FuncSigTarget) int {
		return cmp.Or(cmp.Compare(a.SigKey, b.SigKey), cmp.Compare(a.TargetSym, b.TargetSym))
	})
	return out
}

// CanonicalFuncSigKey returns a package-independent canonical signature key
// for a Go function type, ignoring any outer named function type so Go
// conversions (e.g. http.HandlerFunc <-> func(ResponseWriter, *Request)) share
// one indirect-call partition. Returns "" for invalid or non-Go-function types.
func CanonicalFuncSigKey(t Type) string {
	if !t.Valid() || t.Kind() != TypeFunc || t.IsNativeFunc() {
		return ""
	}
	var sb strings.Builder
	var active []TypeID
	var writeType func(ct Type)
	writeFuncBody := func(ft Type) {
		sb.WriteString("func(")
		for i := range ft.NumParams() {
			if i > 0 {
				sb.WriteByte(',')
			}
			if ft.IsVariadic() && i == ft.NumParams()-1 {
				sb.WriteString("...")
			}
			writeType(ft.Param(i))
		}
		sb.WriteString(")->(")
		for i := range ft.NumResults() {
			if i > 0 {
				sb.WriteByte(',')
			}
			writeType(ft.Result(i))
		}
		sb.WriteByte(')')
	}
	writeType = func(ct Type) {
		if !ct.Valid() {
			sb.WriteString("<invalid>")
			return
		}
		if name := ct.Name(); name != "" {
			sb.WriteString(name)
			return
		}
		for i := len(active) - 1; i >= 0; i-- {
			if active[i] == ct.ID() {
				fmt.Fprintf(&sb, "@%d", len(active)-i)
				return
			}
		}
		active = append(active, ct.ID())
		defer func() { active = active[:len(active)-1] }()
		switch ct.Kind() {
		case TypePointer:
			sb.WriteByte('*')
			writeType(ct.Elem())
		case TypeSlice:
			sb.WriteString("[]")
			writeType(ct.Elem())
		case TypeArray:
			fmt.Fprintf(&sb, "[%d]", ct.ArrayLen())
			writeType(ct.Elem())
		case TypeMap:
			sb.WriteString("map[")
			writeType(ct.Key())
			sb.WriteByte(']')
			writeType(ct.Elem())
		case TypeChan:
			switch ct.ChanDir() {
			case 1:
				sb.WriteString("<-chan ")
			case 2:
				sb.WriteString("chan<- ")
			default:
				sb.WriteString("chan ")
			}
			writeType(ct.Elem())
		case TypeStruct:
			sb.WriteString("struct{")
			pkgPath := ""
			if ct.pkg != nil {
				pkgPath = ct.pkg.pkgPath
			}
			for i := range ct.NumFields() {
				if i > 0 {
					sb.WriteByte(';')
				}
				fld := ct.Field(i)
				if fld.Embedded {
					sb.WriteByte('!')
				}
				if np := normalizeIdentPkg(fld.Name, fld.PkgPath, pkgPath); np != "" {
					sb.WriteString(np)
					sb.WriteByte('.')
				}
				sb.WriteString(fld.Name)
				sb.WriteByte(' ')
				writeType(ct.FieldType(i))
				if fld.Tag != "" {
					fmt.Fprintf(&sb, " %q", fld.Tag)
				}
			}
			sb.WriteByte('}')
		case TypeInterface:
			if ct.IsEmptyInterface() {
				sb.WriteString("any")
				return
			}
			sb.WriteString("interface{")
			pkgPath := ""
			if ct.pkg != nil {
				pkgPath = ct.pkg.pkgPath
			}
			for i := range ct.NumMethods() {
				if i > 0 {
					sb.WriteByte(';')
				}
				m := ct.Method(i)
				if np := normalizeIdentPkg(m.Name, m.PkgPath, pkgPath); np != "" {
					sb.WriteString(np)
					sb.WriteByte('.')
				}
				sb.WriteString(m.Name)
				writeFuncBody(ct.MethodSig(i))
			}
			sb.WriteByte('}')
		case TypeFunc:
			if ct.IsNativeFunc() {
				fmt.Fprintf(&sb, "cfunc(%d)", ct.CallConv())
			}
			writeFuncBody(ct)
		case TypeVector:
			fmt.Fprintf(&sb, "vec<%d,", ct.ArrayLen())
			writeType(ct.Elem())
			sb.WriteByte('>')
		default:
			sb.WriteString(ct.Kind().String())
		}
	}
	writeFuncBody(t)
	return sb.String()
}

// detectFactoryReturnType checks whether every constant-reachable BlockRet of f
// returns a single concrete type boxed via OpMakeIface into return slot 0
// (e.g. `New() Reader` -> `*pkg.Impl`), ignoring statically-dead constant
// branches such as `if boring.Enabled`.
func detectFactoryReturnType(p *Package, f Func) string {
	sig := f.Sig()
	if sig.NumResults() == 0 || sig.Result(0).Kind() != TypeInterface {
		return ""
	}
	live := ConstReachableBlocks(f)
	var common string
	foundRet := false
	for bi := range f.NumBlocks() {
		if !live[bi] {
			continue
		}
		blk := f.BlockAt(bi)
		if blk.Kind() != BlockRet || blk.NumControls() == 0 {
			continue
		}
		foundRet = true
		rv := f.Value(blk.Control(0))
		if rv.Op() == OpSelectN && rv.AuxInt() == 0 {
			rv = rv.Arg(0)
		}
		if rv.Op() != OpMakeIface || !p.validTypeID(rv.AuxType()) {
			return ""
		}
		ct := p.Type(rv.AuxType())
		if ct.Kind() == TypeInterface {
			return ""
		}
		name := ct.String()
		if name == "" {
			return ""
		}
		if common == "" {
			common = name
		} else if common != name {
			return ""
		}
	}
	if !foundRet {
		return ""
	}
	return common
}

func typeMayPanicAlg(t Type) bool {
	if !t.Valid() {
		return false
	}
	switch t.Kind() {
	case TypeInterface:
		return true
	case TypeArray, TypeVector:
		return t.ArrayLen() > 0 && typeMayPanicAlg(t.Elem())
	case TypeStruct:
		for i := range t.NumFields() {
			if t.Field(i).Name != "_" && typeMayPanicAlg(t.FieldType(i)) {
				return true
			}
		}
	}
	return false
}

func isDirectPanicSym(sym string) bool {
	switch sym {
	case "runtime.gopanic",
		"runtime.Goexit",
		"runtime.ehRaiseGoexit",
		"runtime.ehRaisePanicVal",
		"runtime.ehBacktrace",
		"runtime.unwindForcedUnwind",
		"runtime.unwindBacktrace",
		"runtime.rtCallRawFn0",
		"runtime.rtCallRawFn1",
		"runtime.rtCallFuncVal0",
		"runtime.rtCallResume",
		"runtime.rtRuntimeErrorPanic",
		"runtime.rtPanicTypeAssertion",
		"runtime.checkBounds",
		"runtime.checkSliceBounds",
		"runtime.checkNil",
		"runtime.panicdivide",
		"runtime.panicshift",
		"runtime.panicAssert",
		"_Unwind_ForcedUnwind",
		"_Unwind_Backtrace",
		"_Unwind_RaiseException",
		"_Unwind_Resume":
		return true
	}
	return false
}

var nonPanicRuntimeSyms = []string{
	"runtime.tlsPtr", "runtime.keepAlive", "runtime.ehPayloadData",
	"runtime.cgocallbackEnter", "runtime.cgocallbackExit", "runtime.cgocallbackUnwind",
	"runtime.coroFreeFrame", "runtime.coroAllocFrame", "runtime.coroSuspend",
	"runtime.strequal", "runtime.strequalVal", "runtime.memequal", "runtime.cmpstring",
	"runtime.strhash", "runtime.memhash", "runtime.memhash32", "runtime.memhash64", "runtime.indexByte",
	"runtime.convT", "runtime.makeClosure",
	"runtime.gcAlloc", "runtime.gcAllocNoScan", "runtime.gcPop",
	"runtime.gcPush1", "runtime.gcPush2", "runtime.gcPush3", "runtime.gcPush4", "runtime.gcPushN",
	"runtime.gcWriteBarrier", "runtime.gcWriteBarrierRange", "runtime.gcRegisterRootTable",
	"runtime.slicebytetostring", "runtime.stringtoslicebyte",
	"runtime.intstring",
	"runtime.decoderune", "runtime.decoderuneAt",
	"runtime.mapaccess1_faststr", "runtime.mapaccess2_faststr",
	"runtime.mapaccess1_fast64", "runtime.mapaccess2_fast64",
	"runtime.mapaccess1_fast32", "runtime.mapaccess2_fast32",
	"runtime.mapiterinit", "runtime.mapiternext", "runtime.maplen",
	"runtime.assertI2TCheck", "runtime.itabType",
	"runtime.getClosureCtx", "runtime.setClosureCtx", "runtime.gorecover",
	"runtime.chanrecvGo", "runtime.chanlen", "runtime.chancap",
	"runtime.newproc", "runtime.newprocFunc",
	"runtime.entersyscall", "runtime.exitsyscall", "runtime.preemptCheck", "runtime.preemptPoll",
	"runtime.memclrNoHeapPointers", "runtime.memmove",
	"internal/bytealg.IndexByte", "internal/bytealg.IndexByteString",
	"crypto/internal/constanttime.boolToUint8",
}

var nonPanicRuntimeSymSet = func() map[string]bool {
	m := make(map[string]bool, len(nonPanicRuntimeSyms))
	for _, sym := range nonPanicRuntimeSyms {
		m[sym] = true
	}
	return m
}()

// NonPanicRuntimeSyms returns a copy of the runtime/stdlib helper symbols
// assumed never to panic when summarizing bodyless external declarations.
func NonPanicRuntimeSyms() []string {
	out := make([]string, len(nonPanicRuntimeSyms))
	copy(out, nonPanicRuntimeSyms)
	return out
}

func isNonPanicRuntimeSym(sym string) bool {
	return nonPanicRuntimeSymSet[sym]
}

// valueLocalMayPanic reports whether a single GoIR instruction can directly
// initiate a Go panic / DWARF unwind (excluding transitive calls handled by IPA).
func valueLocalMayPanic(p *Package, f Func, v Value) bool {
	switch v.Op() {
	case OpPanic:
		return true
	case OpBoundsCheck, OpSliceBoundsCheck:
		return !v.HasFlag(FlagInBounds) && !(p.PkgPath() == "runtime" && f.IsNoSplit())
	case OpNilCheck:
		return !v.HasFlag(FlagNonNil) && !(p.PkgPath() == "runtime" && f.IsNoSplit())
	case OpTypeAssert:
		nData := 0
		if v.Type().IsTuple() {
			for i := range v.Type().NumTupleElems() {
				if !v.Type().TupleElem(i).IsMemory() {
					nData++
				}
			}
		} else if !v.Type().IsMemory() && v.Type().Kind() != TypeVoid {
			nData = 1
		}
		return nData < 2
	case OpMakeIface:
		if v.NumArgs() >= 1 {
			srcT := v.Arg(0).Type()
			if v.AuxType() != 0 && p.validTypeID(v.AuxType()) {
				srcT = p.Type(v.AuxType())
			}
			dstT := v.Type()
			if dstT.IsTuple() && dstT.NumTupleElems() > 0 {
				dstT = dstT.TupleElem(0)
			}
			if srcT.Kind() == TypeInterface && dstT.Kind() == TypeInterface &&
				!dstT.IsEmptyInterface() && !srcT.Identical(dstT) {
				return true
			}
		}
		return false
	case OpDiv, OpRem:
		if isIntKind(v.Type().Kind()) && v.NumArgs() >= 2 {
			y := v.Arg(1)
			return !(y.Op() == OpConstInt && constIntNonZeroForType(y.AuxInt(), v.Type()))
		}
		return false
	case OpShl, OpShr:
		if v.NumArgs() >= 2 {
			y := v.Arg(1)
			if isSignedIntKind(y.Type().Kind()) {
				return !(y.Op() == OpConstInt && signExtendIntForType(y.AuxInt(), y.Type()) >= 0)
			}
		}
		return false
	case OpSliceMake:
		if v.NumArgs() >= 2 {
			arg0K := v.Arg(0).Type().Kind()
			if arg0K == TypePointer || arg0K == TypeUnsafePtr {
				return false
			}
			lenV := v.Arg(0)
			capV := v.Arg(1)
			if lenV.Op() == OpConstInt && capV.Op() == OpConstInt &&
				lenV.AuxInt() >= 0 && lenV.AuxInt() <= capV.AuxInt() {
				return false
			}
		}
		return true
	case OpSliceAppend, OpStringConcat, OpMapClear:
		return true
	case OpMapMake:
		if v.NumArgs() >= 1 && v.Arg(0).Op() == OpConstInt && v.Arg(0).AuxInt() >= 0 && v.Arg(0).AuxInt() <= 1<<20 {
			return false
		}
		return true
	case OpMapAssign:
		return true
	case OpMapLookup, OpMapDelete:
		if v.NumArgs() >= 1 && v.Arg(0).Type().Kind() == TypeMap {
			return typeMayPanicAlg(v.Arg(0).Type().Key())
		}
		return false
	case OpChanMake, OpChanSend, OpChanClose, OpChanSelect:
		return true
	case OpCmpEQ, OpCmpNE:
		if v.NumArgs() >= 1 {
			return typeMayPanicAlg(v.Arg(0).Type())
		}
		return false
	case OpConvert:
		if v.NumArgs() >= 1 {
			srcT := v.Arg(0).Type()
			dstT := v.Type()
			if dstT.IsTuple() && dstT.NumTupleElems() > 0 {
				dstT = dstT.TupleElem(0)
			}
			if srcT.Kind() == TypeSlice {
				if dstT.Kind() == TypeArray && dstT.ArrayLen() > 0 {
					return true
				}
				if dstT.Kind() == TypePointer && dstT.Elem().Kind() == TypeArray && dstT.Elem().ArrayLen() > 0 {
					return true
				}
				if dstT.Kind() == TypeString && srcT.Elem().Kind() == TypeInt32 {
					return true
				}
			}
			if srcT.Kind() == TypeString && dstT.Kind() == TypeSlice && dstT.Elem().Kind() == TypeInt32 {
				return true
			}
		}
		return false
	case OpForeignCall:
		if isDirectPanicSym(v.SymName()) {
			return true
		}
		return !v.HasFlag(FlagNonBlock)
	case OpIntrinsic:
		return true
	case OpCall:
		return isDirectPanicSym(v.SymName())
	case OpDeferPush:
		return v.SymName() == ""
	}
	return false
}
