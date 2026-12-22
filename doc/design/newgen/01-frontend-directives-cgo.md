# Proposal 01: Frontend (Public `directive`/`types`/`packages`), Stdlib `go/ast`+`go/parser`+`go/types`, `#3337` Directives & Direct CGo

> **Parent**: [00-architecture-overview.md](./00-architecture-overview.md)  
> **Pipeline Stage**: Stage 1 (Front)  
> **Packages**: `directive/` (public L0), `types/` (public L1), `packages/` (public L2), `internal/parser`, `internal/cgo`

---

## 1. Goals

1. **Zero `go`-subprocess package loading** via public `packages/` with full support for `go.mod`, `go.work`, `replace`, `vendor`, `//go:embed`, build tags, sibling native files, and in-memory file overlays (`xgo`/IDE embedding) — while supporting a non-blocking streaming `LoadGraph` mode for `internal/dag` so ASTs are never retained across all packages simultaneously.
2. **Standard-Library Go Frontend**: Build directly on standard-library `go/ast`, `go/parser`, and `go/types` (automatically inheriting the latest Go language specification from the host Go toolchain while honoring each module's `go` directive via `types.Config.GoVersion` down to Go 1.24+).
3. **Object-oriented, method-first public APIs**: Expose frozen OO domain types (`types.Package`, `types.Type`, `types.Object`, `directive.FileDirectives`, `packages.Graph`, `packages.GraphNode`) so semantic queries live directly on the owning entity (`t.HasHostLayout()`, `t.CallConv()`, `t.Layout()`, `obj.LinkSpec()`, `obj.IsTLS()`, `cgo.IsFlagOnly()`) instead of procedural side-table lookups.
4. **Full `#3337` & Cross-Language Interop Surface**: Supports `//llgo:*` public directives, runtime/stdlib-patch-only `//llgointernal:*` (`tls`, `gls`), dynamic `llvm.*` intrinsics, C/C++ bindings (with sibling `.cc`/`.cpp`/`.mm` compilation and zero-overhead `import "C"`), and Python (`py.*`) bindings — remaining 100% compatible with `go build`, `go vet`, and `go list`.

---

## 2. Standard-Library Frontend Architecture (`go/ast + go/parser + go/types`)

LLGo NewGen builds its frontend directly on Go's standard library (`go/ast`, `go/parser`, `go/types`):
- **Zero-Conversion Ecosystem Interop**: Public packages `directive`, `types`, and `packages` speak standard `*ast.File`, `*gotypes.Package`, `gotypes.Type`, and `gotypes.Object` directly, allowing `xgo`, `llcppg`, `gopls`/LSP, and Go linters to integrate with zero AST/type translation layers.
- **Automatic Go Spec Currency**: Language additions in Go 1.24–1.27+ are inherited directly from the Go standard library while per-module `go 1.2x` semantics are enforced via `types.Config.GoVersion`.
- **Fast Incremental Performance via L1 `ExportData`**: Downstream packages import already-checked upstream packages directly from binary L1 `ExportData` without re-parsing or re-typechecking upstream sources, and `internal/dag` releases `*ast.File` and `*gotypes.Info` immediately after Stage 2 builds `Canonical goir`.

---

## 3. Concrete Frontend & AST-Extension Type Definitions (For Review)

Parsed syntax trees remain standard `*go/ast.File` values. LLGo metadata (`#3337` directives, `//llgointernal:tls`/`gls`, `#cgo llgo`, `//go:embed`, `//go:linkname` across `C.`/`stdcall.`/`py.`/`llvm.`/`llgo.`/`llgointernal.`, calling conventions, and `structs.HostLayout`) is exposed through immutable, object-oriented handles (`*directive.FileDirectives`, `*types.Type`, `*types.Object`, `*types.Package`, `*packages.GraphNode`).

### 3.1 `directive` Package (Public L0 — Authoritative `#3337` & `#cgo` AST Attachment)

```go
package directive

import (
	"go/ast"
	"go/token"

	"github.com/xgo-dev/llgo/diag"
)

// CallConv classifies calling conventions attached to named function types
// (valid ONLY on standalone `type Name func(...)` declarations per #3337).
type CallConv uint8

const (
	CallConvGo      CallConv = iota // Standard Go funcval calling convention
	CallConvCdecl                   // //llgo:cdecl   (bare C function pointer)
	CallConvStdcall                 // //llgo:stdcall (Windows 386/ABI bare function pointer)
)

func (c CallConv) IsNative() bool { return c == CallConvCdecl || c == CallConvStdcall }
func (c CallConv) String() string

// Prefix distinguishes directive and builtin namespaces.
// `llgo` and `llgointernal` share identical syntax and lowering mechanics, but
// own disjoint instruction sets and enforce different package-scope boundaries.
type Prefix uint8

const (
	PrefixGo           Prefix = iota // //go:*   or standard Go linkname targets
	PrefixLLGo                       // //llgo:* or llgo.*   (public: allowed in all packages)
	PrefixLLGoInternal               // //llgointernal:* or llgointernal.* (restricted: runtime & stdlib patch ONLY)
)

// PackageScope identifies the privilege boundary of the package being parsed/checked.
type PackageScope uint8

const (
	ScopeUser     PackageScope = iota // Ordinary user or third-party module package
	ScopeStdPatch                     // Standard-library overlay / patch package
	ScopeRuntime                      // LLGo runtime implementation package
)

func (s PackageScope) AllowsInternal() bool { return s == ScopeStdPatch || s == ScopeRuntime }

// Kind identifies every recognized or deprecated directive.
// Each directive belongs exclusively to one prefix (normally never both llgo and llgointernal).
type Kind uint16

const (
	KindInvalid Kind = iota

	// #3337 public //llgo:* directives (allowed in ScopeUser, ScopeStdPatch, ScopeRuntime)
	KindLLGoCdecl       // //llgo:cdecl   (standalone `type T func(...)` only)
	KindLLGoStdcall     // //llgo:stdcall (standalone `type T func(...)` only)
	KindLLGoLink        // //llgo:link local target (pull-only, placeholder body required)
	KindLLGoNonBlocking // //llgo:nonblocking

	// #3337 internal //llgointernal:* directives (restricted to ScopeRuntime & ScopeStdPatch ONLY)
	KindLLGoInternalTLS // //llgointernal:tls (#2807 OS thread-local variable; runtime/stdlib-patch only)
	KindLLGoInternalGLS // //llgointernal:gls (#2532 goroutine-local variable; runtime/stdlib-patch only)

	// Standard Go directives honored by LLGo
	KindGoLinkname        // //go:linkname local [target] (C./stdcall./py./llvm./llgo.*/llgointernal.*)
	KindGoExport          // //export <name>
	KindGoWasmExport      // //go:wasmexport <name>
	KindGoWasmImport      // //go:wasmimport <module> <name>
	KindGoEmbed           // //go:embed <pattern...>
	KindGoNoInline        // //go:noinline
	KindGoNoEscape        // //go:noescape
	KindGoNoSplit         // //go:nosplit
	KindGoUintptrEscapes  // //go:uintptrescapes
	KindGoCgoImportDyn    // //go:cgo_import_dynamic
	KindGoCgoImportStatic // //go:cgo_import_static
	KindGoCgoLDFlag       // //go:cgo_ldflag

	// Explicitly retired legacy directives (emit migration diag naming the #3337 replacement)
	KindDeprecated // //llgo:export, //llgo:skip, //llgo:skipall, //llgo:env, //llgo:type, LLGoPackage, LLGoFiles
)

type LinkOrigin uint8

const (
	LinkOriginGo           LinkOrigin = iota // Unprefixed or pkg.sym (standard gc semantics + #2879 var merge)
	LinkOriginC                              // C.<sym> (C and mangled C++ external/exported symbols)
	LinkOriginStdcall                        // stdcall.<sym> (Windows stdcall symbols)
	LinkOriginPy                             // py.<module>.<sym> (Python CPython C-API binding)
	LinkOriginLLVM                           // llvm.<name> (dynamic portable & target-specific LLVM intrinsic)
	LinkOriginLLGo                           // llgo.<op>         (public user builtins)
	LinkOriginLLGoInternal                   // llgointernal.<op> (runtime & stdlib-patch ONLY)
)

// BuiltinOp identifies the minimal compiler-recognized builtin instructions.
// Public `llgo.*` and internal `llgointernal.*` instruction sets are strictly disjoint.
type BuiltinOp uint16

const (
	BuiltinNone BuiltinOp = iota

	// Public llgo.* builtins (allowed in all packages)
	BuiltinAsm     // llgo.asm
	BuiltinSyscall // llgo.syscall

	// Internal llgointernal.* builtins (allowed ONLY in ScopeRuntime & ScopeStdPatch)
	BuiltinFuncAddr   // llgointernal.funcAddr
	BuiltinFuncPCABI0 // llgointernal.funcPCABI0

	// Compiler-synthesized internal op (not linkable from source)
	BuiltinInternalKeepAlive // Emitted for //go:uintptrescapes
)

func (op BuiltinOp) Prefix() Prefix {
	switch op {
	case BuiltinAsm, BuiltinSyscall:
		return PrefixLLGo
	case BuiltinFuncAddr, BuiltinFuncPCABI0:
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
	LinkTarget    string             // External symbol, pkg.sym, or py.<mod>.<sym>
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
	LDFLAGS         []string
	PkgConfig       []string
	LLVMConfigCalls []LLVMConfigReq
	noEscape        map[string]bool // Go 1.21+ `#cgo noescape <fn>`
	noCallback      map[string]bool // Go 1.21+ `#cgo nocallback <fn>`
	DarwinFramework []string        // Auto-extracted from `//go:cgo_import_dynamic`
}

func (c *CgoFlags) IsFlagOnly() bool        { return !c.hasCCode && !c.hasCReferences }
func (c *CgoFlags) IsNoEscape(fn string) bool   { return c.noEscape[fn] }
func (c *CgoFlags) IsNoCallback(fn string) bool { return c.noCallback[fn] }

// FileDirectives is the frozen, read-only result of scanning one *ast.File.
type FileDirectives struct {
	all    []Directive
	byNode map[ast.Node][]int
	cgo    *CgoFlags
	diags  []diag.Diagnostic
}

// ParseFile parses and validates all Go, //llgo:*, and //llgointernal:* directives
// in a stdlib *ast.File, enforcing PackageScope privilege boundaries (rejecting any
// //llgointernal:* directive or llgointernal.* link target inside ScopeUser).
func ParseFile(fset *token.FileSet, file *ast.File, goos, goarch string, scope PackageScope) *FileDirectives

func (fd *FileDirectives) All() []Directive
func (fd *FileDirectives) ForNode(n ast.Node) []Directive
func (fd *FileDirectives) HasCgo() bool              { return fd.cgo != nil }
func (fd *FileDirectives) CgoFlags() *CgoFlags       { return fd.cgo }
func (fd *FileDirectives) Diagnostics() []diag.Diagnostic

// Symbol classification helpers (also exposed as methods on types.Object / types.LinkSpec).
func IsAllowlistedNonBlockingC(sym string) bool // sqrt, sin, abs, strlen, memcpy, malloc, free, ...
func IsNoCFenceC(sym string) bool               // setjmp, sigsetjmp, vfork, getcontext, longjmp, ...
```

### 3.2 `internal/parser` (Stage 1 Thin Wrapper over Stdlib `go/parser`)

```go
package parser

import (
	"go/ast"

	"github.com/xgo-dev/llgo/directive"
)

// ParsedFile pairs a standard-library *ast.File with its validated directives
// and content digest. Released immediately after Stage 2 emits Canonical goir.
type ParsedFile struct {
	Filename   string
	ContentSHA [32]byte
	AST        *ast.File                 // Standard library go/ast.File
	Directives *directive.FileDirectives // Authoritative #3337 & #cgo parse result
}

func (f *ParsedFile) HasCgo() bool          { return f.Directives != nil && f.Directives.HasCgo() }
func (f *ParsedFile) IsFlagOnlyCgo() bool   { return f.HasCgo() && f.Directives.CgoFlags().IsFlagOnly() }
```

### 3.3 `types` Package (Public L1 — Object-Oriented Frozen `Package`, `Type`, `Object` over Stdlib `go/types`)

Rather than exposing procedural lookup functions like `res.HostLayout(t)` or `res.CallConv(t)`, `github.com/xgo-dev/llgo/types` provides lightweight, immutable, object-oriented **`*types.Type`** and **`*types.Object`** handles backed by a frozen **`*types.Package`** snapshot:

```go
package types

import (
	"go/ast"
	"go/token"
	gotypes "go/types"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

// LayoutInfo records exact target-specific physical ABI layout.
type LayoutInfo struct {
	Size         int64
	Align        int64
	HostLayout   bool
	FieldOffsets []int64 // Byte offset per struct field (nil for non-structs)
}

func (l LayoutInfo) FieldOffset(i int) int64 { return l.FieldOffsets[i] }

// StorageClass classifies global variable storage duration for runtime/stdlib-patch vars.
type StorageClass uint8

const (
	StorageDefault StorageClass = iota // Normal process-wide global variable
	StorageTLS                         // //llgointernal:tls (OS thread-local variable, #2807)
	StorageGLS                         // //llgointernal:gls (goroutine-local slot on runtime.g, #2532)
)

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
func (s LinkSpec) IsPython() bool        { return s.Origin == directive.LinkOriginPy }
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

func (t *Type) GoType() gotypes.Type         { return t.raw }
func (t *Type) Underlying() *Type            // Resolves through named/alias types
func (t *Type) HasHostLayout() bool          { return t.hostLayout }
func (t *Type) CallConv() directive.CallConv { return t.callConv }
func (t *Type) IsNativeFunc() bool           { return t.callConv.IsNative() }
func (t *Type) Layout() LayoutInfo           { return t.layout }
func (t *Type) Size() int64                  { return t.layout.Size }
func (t *Type) Align() int64                 { return t.layout.Align }
func (t *Type) FieldOffset(i int) int64      { return t.layout.FieldOffset(i) }

// Object is an immutable, object-oriented handle combining a stdlib go/types.Object
// with its validated LLGo linkage and call-attribute semantics.
type Object struct {
	raw         gotypes.Object
	typ         *Type
	link        LinkSpec
	hasLink     bool
	storage     StorageClass
	nonBlocking bool
	noEscape    bool
	noCallback  bool
}

func (o *Object) GoObject() gotypes.Object   { return o.raw }
func (o *Object) Name() string               { return o.raw.Name() }
func (o *Object) Type() *Type                { return o.typ }
func (o *Object) LinkSpec() (LinkSpec, bool) { return o.link, o.hasLink }
func (o *Object) StorageClass() StorageClass { return o.storage }
func (o *Object) IsTLS() bool                { return o.storage == StorageTLS }
func (o *Object) IsGLS() bool                { return o.storage == StorageGLS }
func (o *Object) IsNonBlocking() bool        { return o.nonBlocking }
func (o *Object) IsNoEscape() bool           { return o.noEscape }
func (o *Object) IsNoCallback() bool         { return o.noCallback }

// Config configures stdlib go/types + LLGo semantic validation.
type Config struct {
	Target    *target.Spec
	GoVersion string                 // Per-module go directive (minimum "go1.24")
	Scope     directive.PackageScope // ScopeUser | ScopeStdPatch | ScopeRuntime
	Importer  gotypes.Importer       // Backed by L1 ExportData cache in compiler builds
}

// Package is the FROZEN, READ-ONLY checked package snapshot produced by types.Check.
// All internal maps are unexported and immutable after Check returns (lock-free reads).
type Package struct {
	raw        *gotypes.Package
	typesMap   map[gotypes.Type]*Type
	objectsMap map[gotypes.Object]*Object
	exportData []byte   // Serialized L1 ExportData (go/types + LLGo extensions)
	exportHash [32]byte // Deterministic L1 cache key
	diags      []diag.Diagnostic
}

func (p *Package) GoPackage() *gotypes.Package         { return p.raw }
func (p *Package) Path() string                        { return p.raw.Path() }
func (p *Package) Type(t gotypes.Type) *Type           // Returns frozen OO *Type handle
func (p *Package) Object(obj gotypes.Object) *Object   // Returns frozen OO *Object handle
func (p *Package) Lookup(name string) *Object          // Package-scope symbol lookup
func (p *Package) ExportData() []byte                  { return p.exportData }
func (p *Package) ExportHash() [32]byte                { return p.exportHash }
func (p *Package) Diagnostics() []diag.Diagnostic      { return p.diags }

// Check runs stdlib go/types and LLGo #3337 validation (mirroring stdlib go/types.Config.Check).
// info is populated strictly for the caller (Stage 2 goir) and is NOT retained
// inside *Package so GC frees *ast.File and *gotypes.Info right after Stage 2.
func (c *Config) Check(
	fset *token.FileSet,
	pkgPath string,
	files []*ast.File,
	dirs []*directive.FileDirectives,
	info *gotypes.Info,
) (*Package, error)
```

### 3.4 `packages` Package (Public L2 — Streaming `LoadGraph` vs. Full `Load`)

```go
package packages

import (
	"go/ast"
	"go/token"
	gotypes "go/types"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
	"github.com/xgo-dev/llgo/types"
)

type LoadMode uint32

const (
	NeedName       LoadMode = 1 << iota
	NeedFiles               // GoFiles, AsmFiles, NativeFiles, HeaderFiles, EmbedFiles
	NeedImports             // Import path graph
	NeedDirectives          // Parsed *directive.FileDirectives
	NeedSyntax              // Parsed []*ast.File (stdlib go/ast)
	NeedTypes               // Frozen *types.Package (and optional *gotypes.Info)
	NeedEmbed               // Expanded //go:embed file entries & hashes
)

type Config struct {
	Dir       string
	Target    *target.Spec
	Toolchain *toolchain.Set
	BuildTags []string
	ModMode   string            // "" | "readonly" | "vendor" | "mod"
	ModFile   string            // Optional -modfile override
	Overlay   map[string][]byte // Virtual files (runtime overlay, IDE/xgo buffers)
	Tests     bool              // Include internal & external _test packages
	Mode      LoadMode          // Used by Load(); ignored by LoadGraph()
}

// GraphNode is the lightweight metadata unit returned by LoadGraph (zero AST/types retained).
type GraphNode struct {
	ID              string   // Canonical package ID (distinguishes foo vs foo_test)
	PkgPath         string
	Name            string
	Dir             string
	GoVersion       string   // Module's `go 1.2x` version
	GoFiles         []string // Build-tag-filtered .go source paths
	AsmFiles        []string // Plan 9 .s files
	NativeFiles     []string // Sibling .c / .cc / .cpp / .cxx / .S / .m / .mm / .asm files
	HeaderFiles     []string // Sibling .h / .hh / .hpp headers (for cache digest)
	AsmGlobalDefs   []string // Plan 9 GLOBL symbols discovered in AsmFiles
	DarwinFramework []string // Auto-extracted from //go:cgo_import_dynamic
	Imports         []string // Direct dependency GraphNode IDs
	scope           directive.PackageScope
	hasImportC      bool
	isTestPkg       bool
}

func (n *GraphNode) Scope() directive.PackageScope { return n.scope }
func (n *GraphNode) HasImportC() bool              { return n.hasImportC }
func (n *GraphNode) IsTest() bool                  { return n.isTestPkg }
func (n *GraphNode) HasNativeSources() bool        { return len(n.NativeFiles) > 0 }
func (n *GraphNode) HasPlan9Asm() bool             { return len(n.AsmFiles) > 0 }

// Graph is the complete dependency DAG produced in 5-20 ms with zero `go` subprocesses.
type Graph struct {
	Roots []*GraphNode
	Nodes map[string]*GraphNode
}

func (g *Graph) Node(id string) *GraphNode
func (g *Graph) TopologicalOrder() []*GraphNode

// LoadGraph resolves the workspace/module/file DAG WITHOUT retaining ASTs or types.Info.
// internal/dag consumes cfg.LoadGraph to stream Stage 1 -> Stage 2 and free ASTs per package.
func (c *Config) LoadGraph(patterns ...string) (*Graph, error)

// Package is the full read-only snapshot returned by cfg.Load() for IDE/LSP/xgo/llcppg tools.
type Package struct {
	GraphNode
	Fset       *token.FileSet
	Syntax     []*ast.File
	Directives []*directive.FileDirectives
	Types      *types.Package
	TypesInfo  *gotypes.Info
}

// Load resolves and populates packages according to c.Mode for external tooling.
func (c *Config) Load(patterns ...string) ([]*Package, error)
```

---

## 4. `llgo` vs. `llgointernal` Prefix & Scope Contract

`llgointernal` shares the **exact same directive and linkname mechanism** as `llgo` (`//llgointernal:<directive>` parallels `//llgo:<directive>`, and `llgointernal.<op>` parallels `llgo.<op>`), but enforces two strict separation rules:

1. **Disjoint Instruction Sets**: Directives and builtin operations belong exclusively to **either** the `llgo` prefix **or** the `llgointernal` prefix — never both.
   - **`llgo` (Public)**: `//llgo:cdecl`, `//llgo:stdcall`, `//llgo:link`, `//llgo:nonblocking`, and `llgo.asm` / `llgo.syscall`.
   - **`llgointernal` (Internal)**: `//llgointernal:tls` (#2807), `//llgointernal:gls` (#2532), `llgointernal.funcAddr`, `llgointernal.funcPCABI0` (and any future low-level runtime/stdlib-only primitives).
2. **Strict Package-Scope Enforcement**:
   - `llgo` is permitted in any package (`ScopeUser`, `ScopeStdPatch`, `ScopeRuntime`).
   - `llgointernal` is permitted **ONLY** in **LLGo runtime implementation packages (`ScopeRuntime`) and standard-library overlay/patch packages (`ScopeStdPatch`)**. Any `//llgointernal:*` directive or `llgointernal.*` link target in user or third-party code (`ScopeUser`) is rejected in Stage 1 (`d.AllowedIn(scope) == false`) with a compile-time diagnostic.

### 4.1 Cross-Language Interop & Intrinsic Link Targets
- **C & C++ Bindings (`C.<sym>`, `stdcall.<sym>`)**: Supports plain C symbols, mangled C++ symbols (e.g., Itanium/MSVC mangling via `//go:linkname` or `//llgo:link`), `structs.HostLayout`, companion `.c`/`.cc`/`.cpp`/`.cxx`/`.S`/`.m`/`.mm` sibling sources compiled with `#cgo CFLAGS`/`CXXFLAGS`, and seamless C++ exception/`noexcept` isolation via DWARF EH + per-site `CFence`.
- **Python Bindings (`py.<module>.<sym>`)**: Parsed in `directive` as `LinkOriginPy` and lowered in Stage 6.1 (`internal/lower`) to CPython C-API module import, attribute resolution, and call bridges.
- **Dynamic LLVM Intrinsics (`llvm.<name>`)**: Parsed as `LinkOriginLLVM` (`LLVMIntrinsicSpec`) for both portable (`llvm.ctpop`, `llvm.fshl`, `llvm.memcpy`, ...) and target-specific (`llvm.aarch64.*`, `llvm.x86.*`, `llvm.wasm.*`) intrinsics, lowered to `lir.OpLLVMIntrinsic` and dynamically resolved via `llvm::Intrinsic::lookupIntrinsicID` in Stage 7.

---

## 5. Workspace, Overlay & Native Source Discovery Rules

- Supports `go.mod` (`go`, `toolchain`, `require`, `replace`, `exclude`), `go.work` (`use`, `replace`), `vendor/modules.txt`, `-mod=readonly|vendor|mod`, `-modfile`, and `$GOMODCACHE` case-escaped paths (`!a`) using `golang.org/x/mod/modfile`, `golang.org/x/mod/module`, and `go/build/constraint`.
- Virtual overlays (`map[string][]byte` + `-overlay <json>`) power `internal/runtime/overlay` (`runtime`, `plugin`, `runtime/cgo`), `#cgo llgo` preprocessing, and programmatic callers (`build.Config.Overlay`).
- Standard Go file filtering (`GOOS`/`GOARCH` filename suffixes, `//go:build` constraints, `llgo` build tag, `internal/` visibility, `_test.go` internal/external test separation).
- **`//go:embed` Pattern Expansion**: Expands `embed.FS` / `string` / `[]byte` patterns (synthesizing parent directory entries and hashing content into L1 cache keys).
- **Sibling Native Sources & Headers**: Auto-discovers `.c`, `.cc`, `.cpp`, `.cxx`, `.S`, `.m`, `.mm`, `.asm` sibling files in package directories (keeping lowercase `.s` strictly as Go Plan 9 assembly; invoking C++ mode for `.cc`/`.cpp`/`.cxx`/`.mm` with `#cgo CXXFLAGS`) and hashes sibling `.h`/`.hh`/`.hpp`/`.hxx` headers into package cache digests.
- **Plan 9 Assembly `GLOBL` Discovery**: Scans `.s` files for `GLOBL` symbols so Go stub variable declarations backed by assembly globals never emit duplicate zero-init definitions.
- **Darwin Framework Auto-Extraction**: Scans `//go:cgo_import_dynamic` directives (e.g., `crypto/x509/internal/macos`, `net`) for `/System/Library/Frameworks/<Name>.framework/...` and records `-framework <Name>` for Stage 7 linking.
- **Differential Verification Harness**: CI continuously diffs `packages.LoadGraph` against `go list -json` across `go.work`, `replace`, `vendor`, and stdlib packages.

---

## 6. `#cgo llgo` Directive Design (Verified Compatible with Stock Go 1.27.4)

Because `go/build`'s `saveCgo()` cuts on `:` **before** evaluating build tags and skips unmatched lines immediately, both forms below are **100% accepted by `go build`, `go vet`, and `go list`** when placed inside an `import "C"` preamble:

1. **Primary structured form (`#3339`)**:
   ```c
   // #cgo llgo[,constraints] llvm-config: [--link-shared | --link-static] [component ...]
   ```
   Expands automatically to `CPPFLAGS`, `CXXFLAGS`, and `LDFLAGS` (normalizing Windows `.lib`/`-LIBPATH:` flags).
2. **Variable-expansion form**:
   ```c
   // #cgo llgo[,constraints] CFLAGS:  ${llvm-config --cflags}
   // #cgo llgo[,constraints] LDFLAGS: ${llvm-config --ldflags --libs core}
   ```
   - Must reside inside an `import "C"` preamble; every OR-clause in build constraints must require `llgo`; colon `:` is mandatory.
   - `${...}` expansion is strictly whitelisted to `llvm-config` and `pkg-config`, executed directly via `exec.Command` (never `/bin/sh`), honoring `LLGO_LLVM_CONFIG` → `LLVM_CONFIG` → `PATH`; any error aborts with `file:line`, full argv, and stderr.
3. **Standard Go 1.21+ `#cgo noescape <fn>` and `#cgo nocallback <fn>`**:
   - Colon-less `#cgo noescape` automatically attaches `//go:noescape` to the direct C binding for Stage 4 escape analysis.
   - `#cgo nocallback` marks the C function callback-free, skipping per-site C-boundary unwind fence (`CFence`) generation completely.
4. **Zero-CGo Fast Path for Flag-Only `import "C"`**:
   - When `cgo.IsFlagOnly()` is true (empty C code body and zero `C.<ident>` references in Go AST, e.g., pure `//go:linkname ... C.foo` binding packages replacing `LLGoPackage`), `internal/parser` harvests the resolved flags directly and **bypasses `cmd/cgo` completely** — zero CGo build/runtime overhead while remaining 100% valid Go.

---

## 7. Semantic Validation Rules (`types/`) & Zero-Overhead Direct CGo (`internal/cgo`)

### 7.1 Type Checker Validation Rules (`types.Config.Check`)
1. **Native Function Pointer Types (`cdecl` / `stdcall`)**: Enforces calling-convention agreement across assignments, conversions, parameters, returns, and cross-package imports; rejects capturing Go closures, non-Windows `stdcall`, and variadic `stdcall`.
2. **`structs.HostLayout`**: Recognized by canonical package path + type identity (including aliases, anonymous structs, and concrete generic instantiations); exposed cleanly as `t.HasHostLayout()` and `t.Layout()` without narrowing addressable Go field storage widths.
3. **`//go:linkname` & `//llgo:link` (`#2879`)**:
   - `C.<sym>` / `stdcall.<sym>` func with body = export; prototype = external import.
   - `C.<sym>` / `stdcall.<sym>` var = external storage (Go initializer rejected); unprefixed var = Go `gc` merge rules (shared zero-init, conflicting non-zero static init rejected).
   - `//llgo:link` method receiver compatibility with target parameter 0; `__llgo_va_list ...any` allowed only as final parameter on `C.*` declarations.
4. **Binary L1 `ExportData` Cache**: Serializes `go/types` export data + LLGo extension metadata so downstream packages never re-parse or re-typecheck upstream sources.

### 7.2 Zero-Overhead Direct CGo (`internal/cgo`)
For packages that actually reference `C.<ident>` or `//export`:
1. **Classic & Go 1.28 `-binding` Dual Mode**: Invokes matched GOROOT `pkg/tool/<os>_<arch>/cgo` on the preprocessed `#cgo llgo` overlay (no `go` driver binary required), supporting classic `_cgo_gotypes.go + *.cgo2.c` and Go 1.28 `cgo -binding` (`_cgo_gotypes.go + _cgo_trampolines.s`, with graceful fallback).
2. **Direct C-ABI Wrapper Synthesis**: Emits direct C-ABI entry points (`_llgo_<cgoSym>(p0, p1, ...)`), completely eliminating `_cgo_frame` struct packing and `_cgo_runtime_cgocall`.
3. **Per-Call-Site Unwind Fence & Allowlist Integration**: Emits per-site 4-byte epoch checks (`site != __llgo_cfence_safe_token`) routing only first-call probes and unsafe libraries to a cold `noinline` fence helper; `obj.IsNoCallback()`, `spec.IsAllowlistedNonBlocking()`, `spec.IsNoCFence()`, and `obj.IsNonBlocking()` calls emit zero fence overhead.
4. **`_cgoCheckPointer` Closure Elision (`RewriteCgo1Go`)**: Unwraps `cmd/cgo`'s synthetic `func() R { _cgoCheckPointer(...); return _Cfunc_f(...) }()` IIFE closures directly into `_Cfunc_f(...)`, eliminating stack closure construction and cross-package inlining blockers.
