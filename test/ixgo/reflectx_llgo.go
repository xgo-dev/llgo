//go:build llgo

package ixgo

import (
	"reflect"
	"sort"
	"unsafe"

	"github.com/xgo-dev/llgo/dyncall"
)

// Minimal goplus/reflectx-compatible dynamic type & method builder for LLGo.
// Constructs genuine Go 1.24-1.27 runtime abi.Type / abi.UncommonType /
// abi.Method descriptors and binds reflect.MakeFunc closures via
// dyncall.AddDynamicMethodOff without modifying GOROOT or using linkname hooks.

func funcTypeParams(ft *abiFuncType) []*abiType {
	nIn := int(ft.inCount)
	nOut := int(ft.outCount & 0x7fff)
	total := nIn + nOut
	if total == 0 {
		return nil
	}
	off := unsafe.Sizeof(abiFuncType{})
	if (ft.tflag & abiTFlagUncommon) != 0 {
		off += unsafe.Sizeof(abiUncommonType{})
	}
	base := unsafe.Add(unsafe.Pointer(ft), off)
	out := make([]*abiType, total)
	ptrSz := unsafe.Sizeof((*abiType)(nil))
	for i := 0; i < total; i++ {
		out[i] = *(**abiType)(unsafe.Add(base, uintptr(i)*ptrSz))
	}
	return out
}

func allocNamedType(pkgPath, name string, underlying reflect.Type, valMethodCount, ptrMethodCount int) (valT, ptrT *abiType, valMeths, ptrMeths []abiMethod) {
	u := rtypePtr(underlying)
	kind := underlying.Kind()
	baseSz := baseKindTypeSize(kind)
	uSz := unsafe.Sizeof(abiUncommonType{})
	mSz := unsafe.Sizeof(abiMethod{})
	ptrSz := unsafe.Sizeof((*abiType)(nil))

	var funcParams []*abiType
	if kind == reflect.Func {
		funcParams = funcTypeParams((*abiFuncType)(unsafe.Pointer(u)))
	}
	extraFuncBytes := uintptr(len(funcParams)) * ptrSz

	valTotal := alignUp(baseSz+uSz+extraFuncBytes+uintptr(valMethodCount)*mSz, 8)
	valBuf := make([]uintptr, valTotal/unsafe.Sizeof(uintptr(0))+1)
	pinRTTI(valBuf)
	valRaw := unsafe.Pointer(&valBuf[0])
	copy(unsafe.Slice((*byte)(valRaw), baseSz), unsafe.Slice((*byte)(unsafe.Pointer(u)), baseSz))
	valT = (*abiType)(valRaw)

	fullName := shortPkgName(pkgPath) + "." + name
	if pkgPath == "" {
		fullName = name
	}
	valT.tflag = (u.tflag &^ abiTFlagExtraStar) | abiTFlagNamed | abiTFlagUncommon | abiTFlagExtraStar
	valT.hash = hashName(u.hash, pkgPath+"."+name)
	valT.str = dyncall.AddReflectOff(unsafe.Pointer(makeABIName("*"+fullName, true, "")))

	pkgOff := int32(0)
	if pkgPath != "" {
		pkgOff = dyncall.AddReflectOff(unsafe.Pointer(makeABIName(pkgPath, true, "")))
	}
	if kind == reflect.Struct {
		st := (*abiStructType)(valRaw)
		if pkgPath != "" {
			st.pkgPath = abiName{bytes: makeABIName(pkgPath, true, "")}
		}
	}

	valUT := (*abiUncommonType)(unsafe.Add(valRaw, baseSz))
	valUT.pkgPath = pkgOff
	valUT.moff = uint32(uSz + extraFuncBytes)
	if len(funcParams) > 0 {
		dst := unsafe.Add(valRaw, baseSz+uSz)
		for i, pt := range funcParams {
			*(**abiType)(unsafe.Add(dst, uintptr(i)*ptrSz)) = pt
		}
	}
	if valMethodCount > 0 {
		valMeths = unsafe.Slice((*abiMethod)(unsafe.Add(valRaw, baseSz+uSz+extraFuncBytes)), valMethodCount)
	}

	// Build matching *T pointer type descriptor with its own abiUncommonType.
	protoPtr := rtypePtr(reflect.PointerTo(underlying))
	pBaseSz := unsafe.Sizeof(abiPtrType{})
	ptrTotal := alignUp(pBaseSz+uSz+uintptr(ptrMethodCount)*mSz, 8)
	ptrBuf := make([]uintptr, ptrTotal/unsafe.Sizeof(uintptr(0))+1)
	pinRTTI(ptrBuf)
	ptrRaw := unsafe.Pointer(&ptrBuf[0])
	copy(unsafe.Slice((*byte)(ptrRaw), pBaseSz), unsafe.Slice((*byte)(unsafe.Pointer(protoPtr)), pBaseSz))
	ptrT = (*abiType)(ptrRaw)
	(*abiPtrType)(ptrRaw).elem = valT
	ptrT.tflag = (protoPtr.tflag &^ (abiTFlagNamed | abiTFlagExtraStar)) | abiTFlagUncommon
	ptrT.hash = hashName(valT.hash, "*")
	ptrT.str = dyncall.AddReflectOff(unsafe.Pointer(makeABIName("*"+fullName, true, "")))
	ptrT.ptrToThis = 0

	ptrUT := (*abiUncommonType)(unsafe.Add(ptrRaw, pBaseSz))
	ptrUT.pkgPath = pkgOff
	ptrUT.moff = uint32(uSz)
	if ptrMethodCount > 0 {
		ptrMeths = unsafe.Slice((*abiMethod)(unsafe.Add(ptrRaw, pBaseSz+uSz)), ptrMethodCount)
	}

	valT.ptrToThis = dyncall.AddReflectOff(ptrRaw)
	return valT, ptrT, valMeths, ptrMeths
}

type builtMethod struct {
	name     string
	exported bool
	pkgPath  string
	mtyp     *abiType
	ifnOff   int32
	tfnOff   int32
}

func sortBuiltMethods(ms []builtMethod) (xcount uint16) {
	sort.Slice(ms, func(i, j int) bool {
		if ms[i].exported != ms[j].exported {
			return ms[i].exported
		}
		return ms[i].name < ms[j].name
	})
	for _, m := range ms {
		if m.exported {
			xcount++
		}
	}
	return xcount
}

func makeMethodClosure(recvType reflect.Type, passPtr bool, directIface bool, m MethodSpec) any {
	nIn := m.Type.NumIn()
	nOut := m.Type.NumOut()
	inTypes := make([]reflect.Type, nIn+1)
	if passPtr || !directIface {
		inTypes[0] = reflect.PointerTo(recvType)
	} else {
		inTypes[0] = recvType
	}
	for i := 0; i < nIn; i++ {
		inTypes[i+1] = m.Type.In(i)
	}
	outTypes := make([]reflect.Type, nOut)
	for i := 0; i < nOut; i++ {
		outTypes[i] = m.Type.Out(i)
	}
	ifnSig := reflect.FuncOf(inTypes, outTypes, m.Type.IsVariadic())
	fn := reflect.MakeFunc(ifnSig, func(args []reflect.Value) []reflect.Value {
		callArgs := make([]reflect.Value, len(args))
		if passPtr || directIface {
			callArgs[0] = args[0]
		} else {
			// Interface calling convention passed *T for an indirect value-receiver method.
			callArgs[0] = args[0].Elem()
		}
		copy(callArgs[1:], args[1:])
		return m.Func(callArgs)
	})
	return fn.Interface()
}

// collectPromotedStaticMethods extracts compiled static methods from an embedded
// anonymous struct field at offset 0 so the resulting ITab mixes compiled static
// method entries with dynamically registered MakeFunc entries.
func collectPromotedStaticMethods(structT reflect.Type, forPtr bool, existing map[string]bool) []builtMethod {
	if structT.Kind() != reflect.Struct {
		return nil
	}
	var out []builtMethod
	for i := 0; i < structT.NumField(); i++ {
		f := structT.Field(i)
		if !f.Anonymous || f.Offset != 0 || f.Type.Kind() == reflect.Pointer {
			continue
		}
		embT := f.Type
		srcT := embT
		if forPtr {
			srcT = reflect.PointerTo(embT)
		}
		st := rtypePtr(srcT)
		ut := typeUncommon(st)
		if ut == nil || ut.mcount == 0 {
			continue
		}
		mSz := unsafe.Sizeof(abiMethod{})
		for mi := 0; mi < int(ut.mcount); mi++ {
			am := (*abiMethod)(unsafe.Add(unsafe.Pointer(ut), uintptr(ut.moff)+uintptr(mi)*mSz))
			namePtr := (*byte)(dyncall.ResolveReflectOff(unsafe.Pointer(st), am.name))
			if namePtr == nil {
				continue
			}
			mName := readABINameStr(namePtr)
			if existing[mName] {
				continue
			}
			mtyp := (*abiType)(dyncall.ResolveReflectOff(unsafe.Pointer(st), am.mtyp))
			if mtyp == nil || am.ifn == 0 {
				continue
			}
			// Preserve compiled static Ifn directly via dyncall.AddReflectOff (NOT dynamic tag),
			// or preserve dynamic method tag if the embedded type itself is dynamic.
			// Note: compact Rel32 TextOff values can be negative (high bits all 1), so
			// only positive offsets with bit 28 set (and bits 29/30 clear) are dynamic tags.
			ifnOff := am.ifn
			if ifnOff <= 0 || (ifnOff&(1<<28)) == 0 || (ifnOff&((1<<30)|(1<<29))) != 0 {
				resolved := dyncall.ResolveReflectOff(unsafe.Pointer(st), am.ifn)
				if resolved == nil {
					continue
				}
				ifnOff = dyncall.AddReflectOff(resolved)
			}
			existing[mName] = true
			out = append(out, builtMethod{
				name:     mName,
				exported: isExportedName(mName),
				mtyp:     mtyp,
				ifnOff:   ifnOff,
				tfnOff:   ifnOff,
			})
		}
	}
	return out
}

// collectPromotedDynamicFieldMethods builds forwarding MakeFunc wrappers for
// embedded dynamic struct fields at arbitrary offsets (both value and pointer
// embeds), skipping any method overridden on the outer struct.
func collectPromotedDynamicFieldMethods(outerT reflect.Type, fieldIdx int, field reflect.StructField, forPtr bool, existing map[string]bool) []builtMethod {
	embT := field.Type
	isPtrField := embT.Kind() == reflect.Pointer
	if isPtrField {
		// Both T and *T inherit *E's method set when embedding *E.
	} else if forPtr {
		embT = reflect.PointerTo(embT)
	}
	if embT.NumMethod() == 0 {
		return nil
	}
	var out []builtMethod
	ot := rtypePtr(outerT)
	directIface := (ot.kind&abiKindDirectIface) != 0 || (ot.tflag&abiTFlagDirectIface) != 0
	for i := 0; i < embT.NumMethod(); i++ {
		em := embT.Method(i)
		if existing[em.Name] {
			continue
		}
		existing[em.Name] = true
		mName := em.Name
		fIdx := fieldIdx
		ptrField := isPtrField
		mSig := stripFirstParam(em.Type)
		spec := MethodSpec{
			Name:    mName,
			Type:    mSig,
			Pointer: forPtr,
			Func: func(args []reflect.Value) []reflect.Value {
				recv := args[0]
				if recv.Kind() == reflect.Pointer {
					recv = recv.Elem()
				}
				fv := recv.Field(fIdx)
				var target reflect.Value
				if ptrField {
					target = fv
				} else if forPtr {
					target = fv.Addr()
				} else {
					target = fv
				}
				mv := target.MethodByName(mName)
				if mSig.IsVariadic() {
					return mv.CallSlice(args[1:])
				}
				return mv.Call(args[1:])
			},
		}
		clo := makeMethodClosure(outerT, forPtr, directIface, spec)
		off := dyncall.AddDynamicMethodOff(clo)
		out = append(out, builtMethod{
			name:     mName,
			exported: isExportedName(mName),
			mtyp:     rtypePtr(mSig),
			ifnOff:   off,
			tfnOff:   off,
		})
	}
	return out
}

func stripFirstParam(ft reflect.Type) reflect.Type {
	in := make([]reflect.Type, ft.NumIn()-1)
	for i := 1; i < ft.NumIn(); i++ {
		in[i-1] = ft.In(i)
	}
	out := make([]reflect.Type, ft.NumOut())
	for i := 0; i < ft.NumOut(); i++ {
		out[i] = ft.Out(i)
	}
	return reflect.FuncOf(in, out, ft.IsVariadic())
}

// NamedOf constructs a new runtime-named type backed by underlying and binds
// the given dynamic methods (plus promoted static/dynamic embedded methods)
// onto T and *T, mirroring goplus/reflectx.NamedOf + SetMethods.
func NamedOf(pkgPath, name string, underlying reflect.Type, methods []MethodSpec) reflect.Type {
	ut := rtypePtr(underlying)
	directIface := (ut.kind&abiKindDirectIface) != 0 || (ut.tflag&abiTFlagDirectIface) != 0

	// Determine method counts on T (value methods + promoted) and *T (all methods + promoted).
	valExplicit := make(map[string]bool)
	ptrExplicit := make(map[string]bool)
	for _, m := range methods {
		if !m.Pointer {
			valExplicit[m.Name] = true
		}
		ptrExplicit[m.Name] = true
	}

	// Count promoted static (offset 0) & dynamic (non-zero offset) methods.
	var valBuilt []builtMethod
	var ptrBuilt []builtMethod

	// First allocate provisional descriptor so MakeFunc wrappers can reference
	// the exact named reflect.Type T and *T.
	maxVal := len(methods) + 64
	maxPtr := len(methods) + 64
	valAbi, ptrAbi, valSlots, ptrSlots := allocNamedType(pkgPath, name, underlying, maxVal, maxPtr)
	namedT := toReflectType(valAbi)

	for _, m := range methods {
		pkgForMethod := ""
		if !isExportedName(m.Name) {
			pkgForMethod = pkgPath
		}
		mtyp := rtypePtr(m.Type)
		if !m.Pointer {
			cloVal := m.RawIfn
			if cloVal == nil {
				cloVal = makeMethodClosure(namedT, false, directIface, m)
			}
			offVal := dyncall.AddDynamicMethodOff(cloVal)
			valBuilt = append(valBuilt, builtMethod{
				name:     m.Name,
				exported: isExportedName(m.Name),
				pkgPath:  pkgForMethod,
				mtyp:     mtyp,
				ifnOff:   offVal,
				tfnOff:   offVal,
			})
			// Promoted value-receiver method on *T: pointer receiver dereferences *T.
			ptrFunc := func(args []reflect.Value) []reflect.Value {
				inner := make([]reflect.Value, len(args))
				inner[0] = args[0].Elem()
				copy(inner[1:], args[1:])
				return m.Func(inner)
			}
			if m.Func == nil && m.RawIfn != nil {
				rawFn := reflect.ValueOf(m.RawIfn)
				rawRecvT := rawFn.Type().In(0)
				ptrFunc = func(args []reflect.Value) []reflect.Value {
					inner := make([]reflect.Value, len(args))
					inner[0] = reflect.NewAt(rawRecvT, args[0].UnsafePointer()).Elem()
					copy(inner[1:], args[1:])
					return rawFn.Call(inner)
				}
			}
			cloPtr := makeMethodClosure(namedT, true, false, MethodSpec{
				Name:    m.Name,
				Type:    m.Type,
				Pointer: true,
				Func:    ptrFunc,
			})
			offPtr := dyncall.AddDynamicMethodOff(cloPtr)
			ptrBuilt = append(ptrBuilt, builtMethod{
				name:     m.Name,
				exported: isExportedName(m.Name),
				pkgPath:  pkgForMethod,
				mtyp:     mtyp,
				ifnOff:   offPtr,
				tfnOff:   offPtr,
			})
		} else {
			cloPtr := m.RawIfn
			if cloPtr == nil {
				cloPtr = makeMethodClosure(namedT, true, false, m)
			}
			offPtr := dyncall.AddDynamicMethodOff(cloPtr)
			ptrBuilt = append(ptrBuilt, builtMethod{
				name:     m.Name,
				exported: isExportedName(m.Name),
				pkgPath:  pkgForMethod,
				mtyp:     mtyp,
				ifnOff:   offPtr,
				tfnOff:   offPtr,
			})
		}
	}

	if underlying.Kind() == reflect.Struct {
		// Offset-0 embedded fields share static compiled Ifn directly (hybrid ITab!).
		valBuilt = append(valBuilt, collectPromotedStaticMethods(underlying, false, valExplicit)...)
		ptrBuilt = append(ptrBuilt, collectPromotedStaticMethods(underlying, true, ptrExplicit)...)
		// Non-zero offset or pointer-embedded fields get forwarding dynamic wrappers.
		for fi := 0; fi < underlying.NumField(); fi++ {
			f := underlying.Field(fi)
			if !f.Anonymous || (f.Offset == 0 && f.Type.Kind() != reflect.Pointer) {
				continue
			}
			valBuilt = append(valBuilt, collectPromotedDynamicFieldMethods(namedT, fi, f, false, valExplicit)...)
			ptrBuilt = append(ptrBuilt, collectPromotedDynamicFieldMethods(namedT, fi, f, true, ptrExplicit)...)
		}
	}

	writeMethods := func(owner *abiType, slots []abiMethod, built []builtMethod) {
		if len(built) > len(slots) {
			panic("ixgo.NamedOf: too many methods for preallocated table")
		}
		xc := sortBuiltMethods(built)
		ut := typeUncommon(owner)
		ut.mcount = uint16(len(built))
		ut.xcount = xc
		for i, m := range built {
			slots[i] = abiMethod{
				name: dyncall.AddReflectOff(unsafe.Pointer(makeABIName(m.name, m.exported, m.pkgPath))),
				mtyp: dyncall.AddReflectOff(unsafe.Pointer(m.mtyp)),
				ifn:  m.ifnOff,
				tfn:  m.tfnOff,
			}
		}
	}
	writeMethods(valAbi, valSlots, valBuilt)
	writeMethods(ptrAbi, ptrSlots, ptrBuilt)
	return namedT
}

// NamedStructOf constructs a named struct type like goplus/reflectx.StructOf +
// NamedOf, supporting anonymous embedded fields with methods at any offset (and
// pointer embeds) without tripping Go stdlib reflect.StructOf's field-0 limit.
func NamedStructOf(pkgPath, name string, fields []reflect.StructField, methods []MethodSpec) reflect.Type {
	rawFields := make([]reflect.StructField, len(fields))
	anonFlags := make([]bool, len(fields))
	for i, f := range fields {
		rawFields[i] = f
		anonFlags[i] = f.Anonymous
		// Keep offset-0 value embeds anonymous when Go reflect.StructOf allows them;
		// clear Anonymous for non-zero offsets or pointer embeds and promote them below.
		if f.Anonymous && (i > 0 || f.Type.Kind() == reflect.Pointer) {
			rawFields[i].Anonymous = false
		}
	}
	base := reflect.StructOf(rawFields)
	namedT := NamedOf(pkgPath, name, base, methods)
	// Promote methods from any embedded fields whose Anonymous flag was masked
	// from reflect.StructOf, preserving explicit overrides on namedT.
	var extraVal, extraPtr []builtMethod
	valHave := make(map[string]bool)
	ptrHave := make(map[string]bool)
	for i := 0; i < namedT.NumMethod(); i++ {
		valHave[namedT.Method(i).Name] = true
	}
	ptrNamedT := reflect.PointerTo(namedT)
	for i := 0; i < ptrNamedT.NumMethod(); i++ {
		ptrHave[ptrNamedT.Method(i).Name] = true
	}
	hasExtra := false
	for fi, f := range fields {
		if !anonFlags[fi] || (fi == 0 && f.Type.Kind() != reflect.Pointer) {
			continue
		}
		hasExtra = true
		sf := base.Field(fi)
		sf.Anonymous = true
		extraVal = append(extraVal, collectPromotedDynamicFieldMethods(namedT, fi, sf, false, valHave)...)
		extraPtr = append(extraPtr, collectPromotedDynamicFieldMethods(namedT, fi, sf, true, ptrHave)...)
	}
	if !hasExtra {
		return namedT
	}
	appendMethods := func(owner *abiType, extra []builtMethod) {
		if len(extra) == 0 {
			return
		}
		ut := typeUncommon(owner)
		mSz := unsafe.Sizeof(abiMethod{})
		existing := make([]builtMethod, 0, int(ut.mcount)+len(extra))
		for i := 0; i < int(ut.mcount); i++ {
			am := (*abiMethod)(unsafe.Add(unsafe.Pointer(ut), uintptr(ut.moff)+uintptr(i)*mSz))
			np := (*byte)(dyncall.ResolveReflectOff(unsafe.Pointer(owner), am.name))
			mn := readABINameStr(np)
			mt := (*abiType)(dyncall.ResolveReflectOff(unsafe.Pointer(owner), am.mtyp))
			existing = append(existing, builtMethod{
				name:     mn,
				exported: isExportedName(mn),
				mtyp:     mt,
				ifnOff:   am.ifn,
				tfnOff:   am.tfn,
			})
		}
		existing = append(existing, extra...)
		xc := sortBuiltMethods(existing)
		slots := unsafe.Slice((*abiMethod)(unsafe.Add(unsafe.Pointer(ut), uintptr(ut.moff))), len(existing))
		ut.mcount = uint16(len(existing))
		ut.xcount = xc
		for i, m := range existing {
			slots[i] = abiMethod{
				name: dyncall.AddReflectOff(unsafe.Pointer(makeABIName(m.name, m.exported, m.pkgPath))),
				mtyp: dyncall.AddReflectOff(unsafe.Pointer(m.mtyp)),
				ifn:  m.ifnOff,
				tfn:  m.tfnOff,
			}
		}
	}
	appendMethods(rtypePtr(namedT), extraVal)
	appendMethods(rtypePtr(ptrNamedT), extraPtr)
	return namedT
}

// AddDynamicMethodOff exposes dyncall.AddDynamicMethodOff for scale tests.
func AddDynamicMethodOff(fn any) int32 { return dyncall.AddDynamicMethodOff(fn) }

// AddReflectOff exposes dyncall.AddReflectOff for unbounded offset scale tests.
func AddReflectOff(ptr unsafe.Pointer) int32 { return dyncall.AddReflectOff(ptr) }
