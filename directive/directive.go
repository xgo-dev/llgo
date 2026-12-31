// Package directive is the single authoritative parser and validator for
// #3337 LLGo directives, //llgointernal:* directives, standard //go:* directives,
// #cgo / #cgo llgo preambles, and C-call safety classifications.
package directive

import (
	"go/ast"
	"go/token"
	"maps"
	"slices"

	"github.com/xgo-dev/llgo/diag"
)

// CallConv classifies calling conventions attached to named function types
// (valid ONLY on standalone `type Name func(...)` declarations per #3337).
type CallConv uint8

const (
	CallConvGo      CallConv = iota // Standard Go funcval calling convention
	CallConvCdecl                   // //llgo:cdecl   (bare C function pointer)
	CallConvStdcall                 // //llgo:stdcall (Windows 386/ABI bare function pointer)
	callConvCount
)

type callConvInfo struct {
	name           string
	native         bool
	allowsVariadic bool
	windowsOnly    bool
	cAttr          string
	linkOrigin     LinkOrigin
	directiveKind  Kind
}

var callConvInfos = [callConvCount]callConvInfo{
	CallConvGo: {
		name:           "go",
		native:         false,
		allowsVariadic: true,
		linkOrigin:     LinkOriginGo,
		directiveKind:  KindInvalid,
	},
	CallConvCdecl: {
		name:           "cdecl",
		native:         true,
		allowsVariadic: true,
		linkOrigin:     LinkOriginC,
		directiveKind:  KindLLGoCdecl,
	},
	CallConvStdcall: {
		name:           "stdcall",
		native:         true,
		allowsVariadic: false,
		windowsOnly:    true,
		cAttr:          "__stdcall",
		linkOrigin:     LinkOriginStdcall,
		directiveKind:  KindLLGoStdcall,
	},
}

// Valid reports whether c is a recognized directive.CallConv enum value.
func (c CallConv) Valid() bool { return int(c) < len(callConvInfos) }

// IsNative reports whether c represents a bare native (non-Go funcval) function
// pointer calling convention.
func (c CallConv) IsNative() bool { return c.Valid() && callConvInfos[c].native }

// AllowsVariadic reports whether signatures using c may be variadic (Go slice
// variadic for CallConvGo, C variadic for CallConvCdecl; false for stdcall).
func (c CallConv) AllowsVariadic() bool { return c.Valid() && callConvInfos[c].allowsVariadic }

// SupportsNativeVariadic reports whether c is a native calling convention that
// supports C-style variadic (`...`) signatures.
func (c CallConv) SupportsNativeVariadic() bool { return c.IsNative() && c.AllowsVariadic() }

// WindowsOnly reports whether c is only valid on Windows targets.
func (c CallConv) WindowsOnly() bool { return c.Valid() && callConvInfos[c].windowsOnly }

// CAttr returns the optional C declaration attribute keyword for _cgo_export.h
// (e.g. "__stdcall" for CallConvStdcall, "" otherwise).
func (c CallConv) CAttr() string {
	if !c.Valid() {
		return ""
	}
	return callConvInfos[c].cAttr
}

// LinkOrigin returns the canonical directive.LinkOrigin associated with c.
func (c CallConv) LinkOrigin() LinkOrigin {
	if !c.Valid() {
		return LinkOriginGo
	}
	return callConvInfos[c].linkOrigin
}

func (c CallConv) String() string {
	if !c.Valid() {
		return "unknown"
	}
	return callConvInfos[c].name
}

// AllCallConvs returns all defined directive.CallConv values in enum order.
func AllCallConvs() []CallConv {
	out := make([]CallConv, len(callConvInfos))
	for i := range callConvInfos {
		out[i] = CallConv(i)
	}
	return out
}

// CallConvFromLinkOrigin maps a native foreign LinkOrigin (e.g. LinkOriginC,
// LinkOriginStdcall) to its corresponding native CallConv.
func CallConvFromLinkOrigin(origin LinkOrigin) (CallConv, bool) {
	for i, info := range callConvInfos {
		if info.native && info.linkOrigin == origin {
			return CallConv(i), true
		}
	}
	return CallConvGo, false
}

// CallConvFromDirectiveKind maps a calling-convention directive Kind (e.g.
// KindLLGoCdecl, KindLLGoStdcall) to its corresponding native CallConv.
func CallConvFromDirectiveKind(k Kind) (CallConv, bool) {
	if k == KindInvalid {
		return CallConvGo, false
	}
	for i, info := range callConvInfos {
		if info.directiveKind == k {
			return CallConv(i), true
		}
	}
	return CallConvGo, false
}

// Prefix distinguishes directive and builtin namespaces.
// `llgo` and `llgointernal` share identical syntax and lowering mechanics, but
// own disjoint instruction sets and enforce different package-scope boundaries.
type Prefix uint8

const (
	PrefixGo           Prefix = iota // //go:*   or standard Go linkname targets
	PrefixLLGo                       // //llgo:* or llgo.*   (public: allowed in all packages)
	PrefixLLGoInternal               // //llgointernal:* or llgointernal.* (restricted: runtime & stdlib ONLY)
)

// PackageScope identifies the privilege boundary of the package being parsed/checked.
// ScopeStdPatch covers standard-library packages under GOROOT/src (including unmodified
// stdlib, stdlib-vendored packages, and stdlib overlays/patches), matching Go's -std
// trust boundary where GOROOT is trusted toolchain input.
type PackageScope uint8

const (
	ScopeUser     PackageScope = iota // Ordinary user or third-party module package
	ScopeStdPatch                     // GOROOT standard-library package or stdlib overlay/patch
	ScopeRuntime                      // LLGo runtime implementation package
)

func (s PackageScope) AllowsInternal() bool { return s == ScopeStdPatch || s == ScopeRuntime }

// Kind identifies every recognized or deprecated directive.
// Each directive belongs exclusively to one prefix (never both llgo and llgointernal).
type Kind uint16

const (
	KindInvalid Kind = iota

	// #3337 public //llgo:* directives (allowed in ScopeUser, ScopeStdPatch, ScopeRuntime)
	KindLLGoCdecl       // //llgo:cdecl       (standalone `type T func(...)` or exported `func`)
	KindLLGoStdcall     // //llgo:stdcall     (standalone `type T func(...)` or exported `func`)
	KindLLGoLink        // //llgo:link local target (pull-only, placeholder body required)
	KindLLGoNonBlocking // //llgo:nonblocking

	// #3337 internal //llgointernal:* directives (restricted to ScopeRuntime & ScopeStdPatch ONLY)
	KindLLGoInternalTLS  // //llgointernal:tls (#2807 OS thread-local variable; runtime/stdlib only)
	KindLLGoInternalGLS  // //llgointernal:gls (#2532 goroutine-local variable; runtime/stdlib only)
	KindLLGoInternalWeak // //llgointernal:weak (weak symbol definition / extern_weak; runtime/stdlib only)

	// Standard Go directives honored by LLGo
	KindGoLinkname           // //go:linkname local [target] (C./stdcall./llvm./llgo.*/llgointernal.*)
	KindGoExport             // //export <name>
	KindGoWasmExport         // //go:wasmexport <name>
	KindGoWasmImport         // //go:wasmimport <module> <name>
	KindGoEmbed              // //go:embed <pattern...>
	KindGoNoInline           // //go:noinline
	KindGoNoEscape           // //go:noescape
	KindGoNoSplit            // //go:nosplit
	KindGoNoRace             // //go:norace
	KindGoNoInterface        // //go:nointerface
	KindGoNoWriteBarrier     // //go:nowritebarrier
	KindGoNoWriteBarrierRec  // //go:nowritebarrierrec
	KindGoYesWriteBarrierRec // //go:yeswritebarrierrec
	KindGoSystemStack        // //go:systemstack
	KindGoUintptrEscapes     // //go:uintptrescapes
	KindGoUintptrKeepAlive   // //go:uintptrkeepalive
	KindGoCgoImportDyn       // //go:cgo_import_dynamic
	KindGoCgoImportStatic    // //go:cgo_import_static
	KindGoCgoLDFlag          // //go:cgo_ldflag

	// Explicitly retired legacy directives (emit migration diag naming the #3337 replacement)
	KindDeprecated // //llgo:export, //llgo:skip, //llgo:skipall, //llgo:env, //llgo:type, LLGoPackage, LLGoFiles
)

// LinkOrigin classifies the target namespace of //go:linkname or //llgo:link.
type LinkOrigin uint8

const (
	LinkOriginGo           LinkOrigin = iota // Unprefixed or pkg.sym (standard gc semantics + #2879 var merge)
	LinkOriginC                              // C.<sym> (C and mangled C++ external/exported symbols)
	LinkOriginStdcall                        // stdcall.<sym> (Windows stdcall symbols)
	LinkOriginLLVM                           // llvm.<name> (dynamic portable & target-specific LLVM intrinsic)
	LinkOriginLLGo                           // llgo.<op>         (public user builtins)
	LinkOriginLLGoInternal                   // llgointernal.<op> (runtime & stdlib ONLY)
)

// BuiltinOp identifies the minimal compiler-recognized builtin instructions.
// Public `llgo.*` and internal `llgointernal.*` instruction sets are strictly disjoint.
type BuiltinOp uint16

const (
	BuiltinNone BuiltinOp = iota

	// Public llgo.* builtins (allowed in all packages)
	BuiltinFile // llgo.file
	BuiltinLine // llgo.line

	// Internal llgointernal.* builtins (allowed ONLY in ScopeRuntime & ScopeStdPatch)
	BuiltinSyscall // llgointernal.syscall

	// Compiler-synthesized internal op (not linkable from source)
	BuiltinInternalKeepAlive // Emitted for //go:uintptrescapes
)

// IsVarBuiltin reports whether op is a compile-time builtin attached to a
// package-level variable declaration (e.g. llgo.file, llgo.line).
func (op BuiltinOp) IsVarBuiltin() bool {
	return op == BuiltinFile || op == BuiltinLine
}

func (op BuiltinOp) Prefix() Prefix {
	switch op {
	case BuiltinFile, BuiltinLine:
		return PrefixLLGo
	case BuiltinSyscall:
		return PrefixLLGoInternal
	default:
		return PrefixGo
	}
}

func (op BuiltinOp) IsInternalOnly() bool { return op.Prefix() == PrefixLLGoInternal }

// LLVMIntrinsicSpec describes a dynamically resolved `llvm.<name>` intrinsic
// (portable or target-specific: llvm.ctpop, llvm.fshl, llvm.aarch64.*, llvm.x86.*, llvm.wasm.*).
type LLVMIntrinsicSpec struct {
	FullName  string // Exact overload name, e.g. "llvm.fshl.i32" or "llvm.aarch64.crc32cb"
	BaseName  string // Canonical base name without overload suffix
	ImmArgIdx []int  // Known immarg indices (also validated against LLVM IIT table in Stage 7)
}

// Directive is one parsed directive bound to a concrete Go AST node.
type Directive struct {
	Kind          Kind
	prefix        Prefix
	Pos           token.Pos
	Raw           string
	Target        ast.Node           // *ast.FuncDecl | *ast.TypeSpec | *ast.ValueSpec | *ast.ImportSpec
	LocalName     string             // Local identifier (including (*T).M / T.M for //llgo:link)
	LinkOrigin    LinkOrigin         // Valid for KindGoLinkname / KindLLGoLink
	LinkTarget    string             // External symbol or pkg.sym
	Builtin       BuiltinOp          // Non-zero when LinkOrigin is LinkOriginLLGo or LinkOriginLLGoInternal
	LLVMIntrinsic *LLVMIntrinsicSpec // Non-nil when LinkOrigin == LinkOriginLLVM
	WasmModule    string             // Valid for KindGoWasmImport
	WasmName      string             // Valid for KindGoWasmImport / KindGoWasmExport
	Patterns      []string           // Valid for KindGoEmbed
}

func (d *Directive) Prefix() Prefix { return d.prefix }

func (d *Directive) IsInternalOnly() bool {
	return d.prefix == PrefixLLGoInternal || d.LinkOrigin == LinkOriginLLGoInternal
}

func (d *Directive) AllowedIn(scope PackageScope) bool {
	return !d.IsInternalOnly() || scope.AllowsInternal()
}

func (d *Directive) IsLink() bool       { return d.Kind == KindGoLinkname || d.Kind == KindLLGoLink }
func (d *Directive) IsExport() bool     { return d.Kind == KindGoExport || d.Kind == KindGoWasmExport }
func (d *Directive) IsDeprecated() bool { return d.Kind == KindDeprecated }

// LLVMConfigReq records a validated, shell-free llvm-config invocation.
type LLVMConfigReq struct {
	Pos      token.Pos
	FlagKind string   // "llvm-config" | "CFLAGS" | "CPPFLAGS" | "CXXFLAGS" | "LDFLAGS"
	LinkMode string   // "" | "--link-shared" | "--link-static"
	Args     []string // Passed directly to exec.Command (never /bin/sh)
}

// CgoFlags holds parsed #cgo and #cgo llgo directives extracted from an `import "C"` preamble.
type CgoFlags struct {
	hasCCode        bool
	hasCReferences  bool
	CFLAGS          []string
	CPPFLAGS        []string
	CXXFLAGS        []string
	FFLAGS          []string
	LDFLAGS         []string
	PkgConfig       []string
	LLVMConfigCalls []LLVMConfigReq
	noEscape        map[string]bool // Go 1.21+ `#cgo noescape <fn>`
	noCallback      map[string]bool // Go 1.21+ `#cgo nocallback <fn>`
	DarwinFramework []string        // Auto-extracted from `//go:cgo_import_dynamic`
}

func cloneDirective(d Directive) Directive {
	if d.LLVMIntrinsic != nil {
		cp := *d.LLVMIntrinsic
		cp.ImmArgIdx = slices.Clone(cp.ImmArgIdx)
		d.LLVMIntrinsic = &cp
	}
	d.Patterns = slices.Clone(d.Patterns)
	return d
}

func cloneCgoFlags(c *CgoFlags) *CgoFlags {
	if c == nil {
		return nil
	}
	cp := *c
	cp.CFLAGS = slices.Clone(c.CFLAGS)
	cp.CPPFLAGS = slices.Clone(c.CPPFLAGS)
	cp.CXXFLAGS = slices.Clone(c.CXXFLAGS)
	cp.FFLAGS = slices.Clone(c.FFLAGS)
	cp.LDFLAGS = slices.Clone(c.LDFLAGS)
	cp.PkgConfig = slices.Clone(c.PkgConfig)
	if c.LLVMConfigCalls != nil {
		cp.LLVMConfigCalls = make([]LLVMConfigReq, len(c.LLVMConfigCalls))
		for i, req := range c.LLVMConfigCalls {
			req.Args = slices.Clone(req.Args)
			cp.LLVMConfigCalls[i] = req
		}
	}
	cp.noEscape = maps.Clone(c.noEscape)
	cp.noCallback = maps.Clone(c.noCallback)
	cp.DarwinFramework = slices.Clone(c.DarwinFramework)
	return &cp
}

func (c *CgoFlags) IsFlagOnly() bool            { return c == nil || (!c.hasCCode && !c.hasCReferences) }
func (c *CgoFlags) IsNoEscape(fn string) bool   { return c != nil && c.noEscape[fn] }
func (c *CgoFlags) IsNoCallback(fn string) bool { return c != nil && c.noCallback[fn] }

// FileDirectives is the frozen, read-only result of scanning one *ast.File.
// All query methods return isolated copies so callers cannot mutate the frozen snapshot.
type FileDirectives struct {
	all    []Directive
	byNode map[ast.Node][]int
	cgo    *CgoFlags
	diags  []diag.Diagnostic
}

func (fd *FileDirectives) All() []Directive {
	if fd == nil || len(fd.all) == 0 {
		return nil
	}
	out := make([]Directive, len(fd.all))
	for i, d := range fd.all {
		out[i] = cloneDirective(d)
	}
	return out
}

func (fd *FileDirectives) ForNode(n ast.Node) []Directive {
	if fd == nil {
		return nil
	}
	idxs := fd.byNode[n]
	if len(idxs) == 0 {
		return nil
	}
	out := make([]Directive, len(idxs))
	for i, idx := range idxs {
		out[i] = cloneDirective(fd.all[idx])
	}
	return out
}

func (fd *FileDirectives) HasCgo() bool { return fd != nil && fd.cgo != nil }

// HasKind reports whether the file contains a directive of the given kind
// without copying the directives returned by All.
func (fd *FileDirectives) HasKind(kind Kind) bool {
	if fd == nil {
		return false
	}
	for i := range fd.all {
		if fd.all[i].Kind == kind {
			return true
		}
	}
	return false
}

func (fd *FileDirectives) CgoFlags() *CgoFlags {
	if fd == nil {
		return nil
	}
	return cloneCgoFlags(fd.cgo)
}

func (fd *FileDirectives) Diagnostics() []diag.Diagnostic {
	if fd == nil {
		return nil
	}
	return slices.Clone(fd.diags)
}

// FilterDiagnostics returns a read-only snapshot retaining only diagnostics
// for which keep returns true. The receiver is never mutated.
func (fd *FileDirectives) FilterDiagnostics(keep func(diag.Diagnostic) bool) *FileDirectives {
	if fd == nil || keep == nil || len(fd.diags) == 0 {
		return fd
	}
	var kept []diag.Diagnostic
	changed := false
	for _, d := range fd.diags {
		if keep(d) {
			kept = append(kept, d)
		} else {
			changed = true
		}
	}
	if !changed {
		return fd
	}
	cp := *fd
	cp.diags = kept
	return &cp
}

// WithoutIgnoredNoInterface returns a read-only snapshot with //go:nointerface
// placement diagnostics removed (matching Go's behavior when GOEXPERIMENT=fieldtrack
// is disabled).
func (fd *FileDirectives) WithoutIgnoredNoInterface() *FileDirectives {
	return fd.FilterDiagnostics(func(d diag.Diagnostic) bool {
		name, ok := GoFuncPragmaPlacementDiag(d)
		return !(ok && name == "nointerface")
	})
}

// ParseFile parses and validates all Go, //llgo:*, and //llgointernal:* directives
// in a stdlib *ast.File, enforcing PackageScope privilege boundaries (rejecting any
// //llgointernal:* directive or llgointernal.* link target inside ScopeUser).
func ParseFile(fset *token.FileSet, file *ast.File, goos, goarch string, scope PackageScope) *FileDirectives {
	return parseFile(fset, file, goos, goarch, scope)
}

// IsAllowlistedNonBlockingC reports whether sym is an allowlisted C standard
// library function assumed to invoke no Go callbacks and perform no non-local
// jumps (e.g. sqrt, sin, abs, strlen, memcpy, malloc, free), eligible for the
// zero-CFence call fast path.
func IsAllowlistedNonBlockingC(sym string) bool {
	_, ok := allowlistedNonBlockingC[sym]
	return ok
}

// IsNoCFenceC reports whether sym is returns_twice or non-local-jump
// (setjmp, _setjmp, sigsetjmp, vfork, getcontext, longjmp, swapcontext, ...)
// and MUST NEVER be wrapped in a cold $cfence helper.
func IsNoCFenceC(sym string) bool {
	_, ok := noCFenceC[sym]
	return ok
}

// IsKnownBlockingOrReentrantC reports whether sym targets a known blocking,
// waiting, lock-acquiring, or callback-reentrant OS/libc API (such as read,
// write, poll, select, kevent, epoll_wait, sleep, nanosleep, pthread_join,
// qsort, bsearch, WaitForSingleObject, Sleep, GetQueuedCompletionStatusEx)
// that MUST NOT be annotated with //llgo:nonblocking in ordinary code.
func IsKnownBlockingOrReentrantC(sym string) bool {
	return isKnownBlockingOrReentrantC(sym)
}
