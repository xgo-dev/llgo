package summary

import (
	"go/token"
	"strings"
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

// BasicTypeKeys lists the sorted canonical type keys of all 18 predeclared Go
// basic types (which reflect.*Of / New / Addr cannot dynamically synthesize).
var BasicTypeKeys = []string{
	"bool",
	"complex128",
	"complex64",
	"float32",
	"float64",
	"int",
	"int16",
	"int32",
	"int64",
	"int8",
	"string",
	"uint",
	"uint16",
	"uint32",
	"uint64",
	"uint8",
	"uintptr",
	"unsafe.Pointer",
}

// IsBasicTypeKey reports whether key is the CanonicalTypeKey of an unnamed
// predeclared Go basic type (which reflect.*Of / New / Addr cannot synthesize).
func IsBasicTypeKey(key string) bool {
	switch key {
	case "bool",
		"int", "int8", "int16", "int32", "int64",
		"uint", "uint8", "uint16", "uint32", "uint64", "uintptr",
		"float32", "float64",
		"complex64", "complex128",
		"string", "unsafe.Pointer":
		return true
	}
	return false
}

// IsNamedTypeKey reports whether key is the CanonicalTypeKey of a named type.
func IsNamedTypeKey(key string) bool {
	return strings.HasPrefix(key, "N(\"") && strings.HasSuffix(key, "\")")
}

// IsReflectTypeLinksSym reports whether sym performs dynamic RTTI typelinks
// lookup (directly or via reflect type constructors that query typesByString).
func IsReflectTypeLinksSym(sym string) bool {
	switch sym {
	case "reflect.compiledTypelinks",
		"reflect.typelinks",
		"reflect.typesByString",
		"runtime.reflectCompiledTypelinks",
		"runtime.reflectTypelinks",
		"reflect.StructOf",
		"reflect.SliceOf",
		"reflect.ArrayOf",
		"reflect.MapOf",
		"reflect.ChanOf",
		"reflect.FuncOf",
		"reflect.PointerTo",
		"reflect.PtrTo",
		"(*reflect.rtype).ptrTo",
		"reflect.ptrTo",
		"reflect.New",
		"reflect.NewAt",
		"(reflect.Value).Addr",
		"(*reflect.Value).Addr",
		"(reflect.Value).Call",
		"(*reflect.Value).Call",
		"(reflect.Value).CallSlice",
		"(*reflect.Value).CallSlice",
		"(reflect.Value).call",
		"(*reflect.Value).call":
		return true
	}
	return false
}

// IsReflectStructOfSym reports whether sym dynamically synthesizes/matches
// unnamed struct types via reflect.StructOf.
func IsReflectStructOfSym(sym string) bool {
	return sym == "reflect.StructOf"
}

// IsReflectTypeSynthSym reports whether sym can dynamically synthesize or
// derive composite Go types (pointers, slices, arrays, maps, chans, funcs, or
// unnamed structs) at runtime from existing reflect.Type values.
func IsReflectTypeSynthSym(sym string) bool {
	if IsReflectTypeLinksSym(sym) {
		return true
	}
	switch sym {
	case "reflect.Zero",
		"reflect.MakeSlice",
		"reflect.MakeMap",
		"reflect.MakeChan",
		"reflect.MakeFunc",
		"(reflect.Value).Slice",
		"(*reflect.Value).Slice",
		"(reflect.Value).Slice3",
		"(*reflect.Value).Slice3":
		return true
	}
	return false
}

func isDirectTypeLinksTarget(sym string) bool {
	switch sym {
	case "reflect.compiledTypelinks",
		"reflect.typelinks",
		"reflect.typesByString",
		"runtime.reflectCompiledTypelinks",
		"runtime.reflectTypelinks":
		return true
	}
	return false
}

func isReflectInternalTypeLinksCaller(callerSym string) bool {
	switch callerSym {
	case "reflect.typesByString",
		"(*reflect.rtype).ptrTo",
		"reflect.ptrTo",
		"reflect.StructOf",
		"reflect.SliceOf",
		"reflect.ArrayOf",
		"reflect.MapOf",
		"reflect.ChanOf",
		"reflect.FuncOf",
		"runtime.reflectCompiledTypelinks",
		"runtime.reflectTypelinks":
		return true
	}
	return false
}

// RecordReflectTypeCapRef records dynamic typelinks/StructOf/type-synthesis
// capabilities implied by callerSym referencing targetSym.
func RecordReflectTypeCapRef(callerSym, targetSym string, fs *FuncSummary) {
	if IsReflectTypeLinksSym(targetSym) {
		fs.UsesTypeLinks = true
	}
	if IsReflectStructOfSym(targetSym) {
		fs.UsesStructOf = true
	}
	if IsReflectTypeSynthSym(targetSym) {
		fs.UsesReflectTypeSynth = true
	}
	if isDirectTypeLinksTarget(targetSym) && !isReflectInternalTypeLinksCaller(callerSym) {
		fs.UsesDirectTypeLinks = true
	}
}

// IsReflectMethodLookupSym reports whether sym performs dynamic reflection
// method lookup (mirroring cmd/compile/internal/walk/expr.go usemethod).
func IsReflectMethodLookupSym(sym string) bool {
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

// IsReflectInternalMethodImpl reports whether sym is one of the reflect
// package's own Method/MethodByName/Methods implementation bodies (matching
// cmd/compile/internal/walk/expr.go's exclusion so storing (*rtype).Method in
// reflect.Type's UncommonType for slice.(reflect.Type) does not falsely enable
// NeedsAllMethodTables unless an external caller invokes Method/MethodByName).
func IsReflectInternalMethodImpl(sym string) bool {
	if IsReflectMethodLookupSym(sym) {
		return true
	}
	switch sym {
	case "(*reflect.rtype).Methods$func1",
		"(reflect.Value).Methods$func1":
		return true
	}
	return false
}

// IsReflectMethodLookupSlot reports whether an OpIfaceCall bare slot key
// invokes reflect.Type or reflect.Value Method / MethodByName / Methods
// dynamically (including through type aliases such as `type V = reflect.Value`).
func IsReflectMethodLookupSlot(bareSlot string) bool {
	if !strings.Contains(bareSlot, "reflect.Method") &&
		!strings.Contains(bareSlot, "reflect.Value") &&
		!strings.Contains(bareSlot, "reflectlite.Value") {
		return false
	}
	return strings.HasPrefix(bareSlot, "Method(") ||
		strings.HasPrefix(bareSlot, "MethodByName(") ||
		strings.HasPrefix(bareSlot, "Methods(")
}

// IsReflectMethodMetadataSym reports whether sym observes concrete type
// method-table metadata (such as exported method counts via NumMethod) without
// requiring arbitrary uncalled method bodies to remain callable (Level 1 IPA).
func IsReflectMethodMetadataSym(sym string) bool {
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

// IsReflectInternalMethodMetaImpl excludes internal reflect/reflectlite/abi
// helpers from falsely enabling Level 1 concrete method metadata unless
// external code observes method metadata.
func IsReflectInternalMethodMetaImpl(sym string) bool {
	if sym == "reflect.StructOf" {
		return false
	}
	return IsAnyReflectPkgSym(sym) ||
		strings.HasPrefix(sym, "internal/abi.") ||
		strings.HasPrefix(sym, "(internal/abi.") ||
		strings.HasPrefix(sym, "(*internal/abi.")
}

// IsReflectMethodMetadataSlot reports whether an OpIfaceCall bare slot key
// observes Type.NumMethod() dynamically (e.g. reflect.Type.NumMethod or
// internal/reflectlite.Type.NumMethod).
func IsReflectMethodMetadataSlot(bareSlot string) bool {
	return bareSlot == "NumMethod()(int)" || strings.HasPrefix(bareSlot, "NumMethod()(int)#")
}

// IsAnyReflectPkgSym reports whether sym belongs to reflect or internal/reflectlite.
func IsAnyReflectPkgSym(sym string) bool {
	return strings.HasPrefix(sym, "reflect.") ||
		strings.HasPrefix(sym, "(reflect.") ||
		strings.HasPrefix(sym, "(*reflect.") ||
		strings.HasPrefix(sym, "internal/reflectlite.") ||
		strings.HasPrefix(sym, "(internal/reflectlite.") ||
		strings.HasPrefix(sym, "(*internal/reflectlite.")
}

// IsDynamicIfaceMethodSym reports whether sym registers a dynamic interface
// method closure via the runtime dynamic-method offset primitive or the
// public dyncall.AddDynamicMethodOff wrapper.
func IsDynamicIfaceMethodSym(sym string) bool {
	return sym == "runtime.rtReflectAddDynamicMethodOff" ||
		sym == "github.com/xgo-dev/llgo/dyncall.AddDynamicMethodOff"
}

// RecordReflectMethodRef records reflection method-lookup/metadata capabilities
// on fs when referencing targetSym. When includeAnyPkg is true, any reference
// to reflect/reflectlite also marks UsesPanic|UsesAlloc.
func RecordReflectMethodRef(targetSym string, isReflectImpl, isReflectMetaImpl, includeAnyPkg bool, fs *FuncSummary) {
	if !isReflectImpl && IsReflectMethodLookupSym(targetSym) {
		fs.UsesReflect = true
		fs.RuntimeInit |= UsesPanic | UsesAlloc
	} else if !isReflectMetaImpl && IsReflectMethodMetadataSym(targetSym) {
		fs.UsesMethodMetadata = true
		fs.RuntimeInit |= UsesPanic | UsesAlloc
	} else if includeAnyPkg && IsAnyReflectPkgSym(targetSym) {
		fs.RuntimeInit |= UsesPanic | UsesAlloc
	}
}
