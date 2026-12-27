// Package types wraps standard-library go/types with LLGo #3337 semantic validation
// (cdecl/stdcall calling conventions, structs.HostLayout physical layout, linkname/link
// rules, //llgointernal:tls/gls storage classes, and L1 ExportData caching) behind
// frozen, object-oriented Package, Type, and Object handles.
package types

import (
	gotypes "go/types"
	"slices"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

// StorageClass classifies global variable storage duration for runtime and stdlib vars.
type StorageClass uint8

const (
	StorageDefault StorageClass = iota // Normal process-wide global variable
	StorageTLS                         // //llgointernal:tls (OS thread-local variable, #2807)
	StorageGLS                         // //llgointernal:gls (goroutine-local slot on runtime.g, #2532)
)

func (s StorageClass) String() string {
	switch s {
	case StorageDefault:
		return "default"
	case StorageTLS:
		return "tls"
	case StorageGLS:
		return "gls"
	default:
		return "unknown"
	}
}

// LayoutInfo records exact target-specific physical ABI layout.
type LayoutInfo struct {
	Size         int64
	Align        int64
	HostLayout   bool
	FieldOffsets []int64 // Byte offset per struct field (nil for non-structs)
}

func (l LayoutInfo) FieldOffset(i int) (int64, bool) {
	if i < 0 || i >= len(l.FieldOffsets) {
		return 0, false
	}
	return l.FieldOffsets[i], true
}

// LinkSpec describes validated symbol linkage produced by //go:linkname or //llgo:link.
type LinkSpec struct {
	Origin        directive.LinkOrigin
	TargetSym     string
	Builtin       directive.BuiltinOp
	LLVMIntrinsic *directive.LLVMIntrinsicSpec
	IsPullOnly    bool // True for //llgo:link (body is Go placeholder, ignored by LLGo)
	IsExport      bool // True for C./stdcall. func with body, //export, //go:wasmexport
	Variadic      bool // True when final parameter is `__llgo_va_list ...any`
	WasmModule    string
	WasmName      string
}

func (s LinkSpec) IsForeign() bool {
	return s.Origin == directive.LinkOriginC || s.Origin == directive.LinkOriginStdcall
}

func (s LinkSpec) IsLLVMIntrinsic() bool { return s.Origin == directive.LinkOriginLLVM }
func (s LinkSpec) IsInternalOnly() bool  { return s.Origin == directive.LinkOriginLLGoInternal }

func (s LinkSpec) IsAllowlistedNonBlocking() bool {
	return s.Origin == directive.LinkOriginC && directive.IsAllowlistedNonBlockingC(s.TargetSym)
}

func (s LinkSpec) IsNoCFence() bool {
	return s.Origin == directive.LinkOriginC && directive.IsNoCFenceC(s.TargetSym)
}

// Type is an immutable, object-oriented handle combining a stdlib go/types.Type
// with its validated LLGo calling-convention and target physical layout.
type Type struct {
	raw        gotypes.Type
	callConv   directive.CallConv
	layout     LayoutInfo
	hostLayout bool
	pkg        *Package
}

func (t *Type) GoType() gotypes.Type {
	if t == nil {
		return nil
	}
	return t.raw
}

func (t *Type) Underlying() *Type {
	if t == nil || t.raw == nil {
		return nil
	}
	return t.pkg.Type(t.raw.Underlying())
}

func (t *Type) HasHostLayout() bool {
	return t != nil && t.hostLayout
}

func (t *Type) CallConv() directive.CallConv {
	if t == nil {
		return directive.CallConvGo
	}
	return t.callConv
}

func (t *Type) IsNativeFunc() bool { return t != nil && t.callConv.IsNative() }

func (t *Type) Layout() LayoutInfo {
	if t == nil {
		return LayoutInfo{}
	}
	out := t.layout
	out.FieldOffsets = slices.Clone(t.layout.FieldOffsets)
	return out
}

func (t *Type) Size() int64 {
	if t == nil {
		return 0
	}
	return t.layout.Size
}

func (t *Type) Align() int64 {
	if t == nil {
		return 0
	}
	return t.layout.Align
}

func (t *Type) FieldOffset(i int) (int64, bool) {
	if t == nil {
		return 0, false
	}
	return t.layout.FieldOffset(i)
}

// Object is an immutable, object-oriented handle combining a stdlib go/types.Object
// with its validated LLGo linkage, storage class, and call-attribute semantics.
// All getter methods are nil-receiver safe.
type Object struct {
	raw            gotypes.Object
	typ            *Type
	link           LinkSpec
	hasLink        bool
	storage        StorageClass
	nonBlocking    bool
	noEscape       bool
	noCallback     bool
	uintptrEscapes bool
	weak           bool
	noInterface    bool
}

func (o *Object) GoObject() gotypes.Object {
	if o == nil {
		return nil
	}
	return o.raw
}

func (o *Object) Name() string {
	if o == nil || o.raw == nil {
		return ""
	}
	return o.raw.Name()
}

func (o *Object) Type() *Type {
	if o == nil || o.typ == nil {
		return nil
	}
	cp := *o.typ
	return &cp
}

func (o *Object) LinkSpec() (LinkSpec, bool) {
	if o == nil {
		return LinkSpec{}, false
	}
	ls := o.link
	if ls.LLVMIntrinsic != nil {
		spec := *ls.LLVMIntrinsic
		spec.ImmArgIdx = slices.Clone(spec.ImmArgIdx)
		ls.LLVMIntrinsic = &spec
	}
	return ls, o.hasLink
}

func (o *Object) StorageClass() StorageClass {
	if o == nil {
		return StorageDefault
	}
	return o.storage
}

func (o *Object) IsTLS() bool            { return o != nil && o.storage == StorageTLS }
func (o *Object) IsGLS() bool            { return o != nil && o.storage == StorageGLS }
func (o *Object) IsNonBlocking() bool    { return o != nil && o.nonBlocking }
func (o *Object) IsNoEscape() bool       { return o != nil && o.noEscape }
func (o *Object) IsNoCallback() bool     { return o != nil && o.noCallback }
func (o *Object) IsUintptrEscapes() bool { return o != nil && o.uintptrEscapes }
func (o *Object) IsWeak() bool           { return o != nil && o.weak }
func (o *Object) IsNoInterface() bool    { return o != nil && o.noInterface }

// Config configures stdlib go/types + LLGo semantic validation.
type Config struct {
	Target    *target.Spec
	GoVersion string                 // Per-module go directive (minimum "go1.24")
	Scope     directive.PackageScope // ScopeUser | ScopeStdPatch | ScopeRuntime
	Importer  gotypes.Importer       // Backed by L1 ExportData cache in compiler builds
}

// Package is the FROZEN, READ-ONLY checked package snapshot produced by Config.Check.
// Standard go/types.Type and go/types.Object remain the inter-tool exchange currency;
// Package.Type(t) and Package.Object(obj) return nil-safe, read-only OO query handles
// exposing LLGo layout, calling-convention, storage-class, and linkage semantics.
type Package struct {
	raw         *gotypes.Package
	goVersion   string
	typesMap    map[gotypes.Type]*Type
	objectsMap  map[gotypes.Object]*Object
	genericPkgs map[string]*GenericPackage
	sizer       *targetSizes
	exportData  []byte   // Serialized L1 ExportData (go/types + LLGo extensions)
	exportHash  [32]byte // Deterministic L1 cache key
	diags       []diag.Diagnostic
}

func (p *Package) GoPackage() *gotypes.Package {
	if p == nil {
		return nil
	}
	return p.raw
}

// GoVersion returns the normalized Go language version (e.g. "go1.24" or "")
// that was configured when type-checking p.
func (p *Package) GoVersion() string {
	if p == nil {
		return ""
	}
	return p.goVersion
}

func (p *Package) Path() string {
	if p == nil || p.raw == nil {
		return ""
	}
	return p.raw.Path()
}

// VarBuiltins returns all package-level *gotypes.Var objects (local and
// imported) bound to llgo var builtins (llgo.file, llgo.line), or nil if none
// are present in p's metadata.
func (p *Package) VarBuiltins() map[*gotypes.Var]directive.BuiltinOp {
	if p == nil {
		return nil
	}
	var out map[*gotypes.Var]directive.BuiltinOp
	for raw, obj := range p.objectsMap {
		if obj == nil || !obj.hasLink || obj.link.Origin != directive.LinkOriginLLGo || !obj.link.Builtin.IsVarBuiltin() {
			continue
		}
		if v, ok := raw.(*gotypes.Var); ok && v != nil {
			if out == nil {
				out = make(map[*gotypes.Var]directive.BuiltinOp)
			}
			out[v] = obj.link.Builtin
		}
	}
	return out
}

func (p *Package) ExportData() []byte {
	if p == nil {
		return nil
	}
	return slices.Clone(p.exportData)
}

func (p *Package) ExportHash() [32]byte {
	if p == nil {
		return [32]byte{}
	}
	return p.exportHash
}

func (p *Package) Diagnostics() []diag.Diagnostic {
	if p == nil {
		return nil
	}
	return slices.Clone(p.diags)
}

// Sizes returns the frozen target go/types.Sizes used to check p, including all
// validated //llgo:cdecl and //llgo:stdcall calling-convention widths.
func (p *Package) Sizes() gotypes.Sizes {
	if p == nil || p.sizer == nil {
		return nil
	}
	return p.sizer
}

// Type returns a read-only OO query handle for any non-nil stdlib go/types.Type.
// Passing nil returns nil (all *Type query methods are also nil-receiver safe).
func (p *Package) Type(t gotypes.Type) *Type {
	if t == nil {
		return nil
	}
	if p != nil {
		if h, ok := p.typesMap[t]; ok {
			cp := *h
			return &cp
		}
		if p.sizer != nil {
			return p.sizer.cachedTypeHandle(p, t)
		}
	}
	return &Type{raw: t, pkg: p}
}

// Object returns a read-only OO query handle for any non-nil stdlib go/types.Object,
// preserving obj.Type() via p.Type(obj.Type()) even for unregistered stdlib objects.
// Passing nil returns nil (all *Object query methods are also nil-receiver safe).
func (p *Package) Object(obj gotypes.Object) *Object {
	if obj == nil {
		return nil
	}
	if p != nil {
		if h, ok := p.objectsMap[obj]; ok {
			cp := *h
			return &cp
		}
		if fn, ok := obj.(*gotypes.Func); ok && fn.Origin() != fn {
			if h, ok := p.objectsMap[fn.Origin()]; ok {
				cp := *h
				cp.raw = obj
				cp.typ = p.Type(obj.Type())
				return &cp
			}
		}
	}
	return &Object{raw: obj, typ: p.Type(obj.Type())}
}

func (p *Package) Lookup(name string) *Object {
	if p == nil || p.raw == nil || p.raw.Scope() == nil {
		return nil
	}
	obj := p.raw.Scope().Lookup(name)
	if obj == nil {
		return nil
	}
	return p.Object(obj)
}

// GenericPackage returns a read-only copy of the canonical generic source
// bundle for pkgPath (either p itself or a transitively imported package from
// L1 ExportData).
func (p *Package) GenericPackage(pkgPath string) (*GenericPackage, bool) {
	if p == nil || len(p.genericPkgs) == 0 {
		return nil, false
	}
	gp, ok := p.genericPkgs[pkgPath]
	if !ok || gp == nil {
		return nil, false
	}
	return gp.clone(), true
}

// GenericPackages returns a snapshot map of all generic source bundles
// available in p and its transitive L1 ExportData imports.
func (p *Package) GenericPackages() map[string]*GenericPackage {
	if p == nil || len(p.genericPkgs) == 0 {
		return nil
	}
	out := make(map[string]*GenericPackage, len(p.genericPkgs))
	for k, v := range p.genericPkgs {
		if v != nil {
			out[k] = v.clone()
		}
	}
	return out
}
