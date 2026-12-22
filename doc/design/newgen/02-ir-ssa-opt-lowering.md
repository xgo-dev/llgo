# Proposal 02: Two-Tier SSA IR (`goir` / `lir`), Shared `internal/ssa`, `ipa` & Zero-Backtracking Lowering

> **Parent**: [00-architecture-overview.md](./00-architecture-overview.md)  
> **Depends On**: [01-frontend-directives-cgo.md](./01-frontend-directives-cgo.md)  
> **Pipeline Stages**: Stage 2 (`goir`), Stage 3 (`ipa`), Stage 4 (`opt`), Stage 6 (`lower` → `lir`)  
> **Packages**: `internal/ssa`, `internal/goir`, `internal/ipa`, `internal/opt`, `internal/lower`, `internal/lir`

---

## 1. Core Architectural Principle: Zero-Backtracking Monotonic Lowering

LLGo NewGen prevents cross-stage pass oscillation structurally through four hard rules:
1. **Two Physically Distinct IR Packages (`internal/goir` and `internal/lir`)**: Go's type system prevents backends from ever receiving an unlowered Go op.
2. **One-Way Package `import` DAG**:
   ```text
   types -> internal/goir -> internal/ipa -> internal/opt -> internal/coro -> internal/lower -> internal/lir -> internal/backend/llvm
   ```
   `internal/lower` **cannot import** `internal/opt` or `internal/coro`; `internal/backend/llvm` imports **only** `internal/lir` and `target`.
3. **Immutable Stage Snapshots & Object-Oriented Handles**: Each stage produces a frozen package/module snapshot backed by flat cache-friendly arenas, while exposing clean OO methods directly on entities (`typ.HasHostLayout()`, `fn.DomTree()`, `fn.Verify()`, `val.Args()`, `facts.Func(sym).MaySuspend()`, `cgu.Verify()`) rather than procedural side-table helpers.
4. **Optimal Topological Pass Order (Each Major Pass Runs Exactly Once)**:
   - Pure-metadata `ipa` runs **before** `opt`, so `opt` executes `Specialize/Devirt/Inline` first and then runs **one** `Escape`, **one** `Prove (BCE+NilElim)`, and **one** `Loop Strip-Mining` on the final post-inline CFG.

---

## 2. Shared Graph & SSA Library (`internal/ssa`) — Concrete OO Definitions

To prevent duplicating dominator trees, loop detectors, liveness solvers, and CFG rewriters across `goir`, `opt`, `coro`, `lower`, and `lir`, `internal/ssa` operates on read-only structural views and exposes object-oriented analysis results:

```go
package ssa

type ValueID uint32
type BlockID uint32

const (
	NoValue ValueID = 0
	NoBlock BlockID = ^BlockID(0)
)

// FuncView exposes the minimal read-only CFG/SSA graph needed by shared analyses.
// Both *goir.Func and *lir.Func implement FuncView with zero allocation.
type FuncView interface {
	NumBlocks() int
	NumValues() int
	EntryBlock() BlockID
	Block(id BlockID) BlockView
	ValueBlock(v ValueID) BlockID
	ValueArgs(v ValueID) []ValueID
	IsPhi(v ValueID) bool
}

type BlockView interface {
	ID() BlockID
	Preds() []BlockID
	Succs() []BlockID
	Values() []ValueID
	TermArgs() []ValueID
}

// DomTree holds Cooper-Harvey-Kennedy immediate dominators and dominance frontiers.
type DomTree struct {
	rpo      []BlockID
	rpoIndex []int32
	idom     []BlockID
	children [][]BlockID
	frontier [][]BlockID // Computed lazily on first Frontier() call
}

func BuildDomTree(fn FuncView) *DomTree

func (d *DomTree) RPO() []BlockID               { return d.rpo }
func (d *DomTree) IDom(b BlockID) BlockID       { return d.idom[b] }
func (d *DomTree) Children(b BlockID) []BlockID { return d.children[b] }
func (d *DomTree) Dominates(a, b BlockID) bool
func (d *DomTree) Frontier(b BlockID) []BlockID
func (d *DomTree) Loops(fn FuncView) []*Loop    // Computes natural loop nesting forest
func (d *DomTree) VerifySSA(fn FuncView) error  // Checks dominance, Phi predecessors, and mem chains

// Loop describes one natural loop in the loop nesting forest.
type Loop struct {
	Header    BlockID
	Preheader BlockID // NoBlock if multiple outside entries
	Latches   []BlockID
	Exits     []BlockID
	Blocks    []BlockID
	Parent    *Loop
	Depth     int
}

func (l *Loop) Contains(b BlockID) bool
func (l *Loop) IsLatch(b BlockID) bool
func (l *Loop) IsExit(b BlockID) bool

// Liveness holds exact block-level live-in / live-out value bitsets.
type Liveness struct {
	liveIn  []BitSet
	liveOut []BitSet
}

func BuildLiveness(fn FuncView, isTracked func(ValueID) bool) *Liveness

func (l *Liveness) IsLiveIn(b BlockID, v ValueID) bool
func (l *Liveness) IsLiveOut(b BlockID, v ValueID) bool
func (l *Liveness) LiveIn(b BlockID) BitSet  { return l.liveIn[b] }
func (l *Liveness) LiveOut(b BlockID) BitSet { return l.liveOut[b] }
func (l *Liveness) Interference(fn FuncView, isTracked func(ValueID) bool) *InterferenceGraph

// InterferenceGraph stores symmetric value interference edges (used by Stage 5
// coro frame slot coloring and Stage 6.4 GC shadow-stack slot reuse).
type InterferenceGraph struct {
	adj []BitSet
}

func (ig *InterferenceGraph) Interferes(a, b ValueID) bool
func (ig *InterferenceGraph) Neighbors(v ValueID) BitSet
```

---

## 3. Layer 1: `internal/goir` (Go-Semantic SSA, Stage 2) — Concrete OO Definitions

### 3.1 Module, Type System & Arena-Backed OO SSA Structs

Dense contiguous slices back all types, blocks, values, and operand lists for cache locality and minimal GC pointer overhead, while method receivers on `*Package`, `*Type`, `*Func`, `*Block`, and `*Value` keep every compiler pass clean and object-oriented:

```go
package goir

import (
	"go/token"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/types"
)

type TypeID uint32
type SymID uint32

type TypeKind uint8

const (
	TypeVoid TypeKind = iota
	TypeBool
	TypeInt8; TypeInt16; TypeInt32; TypeInt64; TypeInt
	TypeUint8; TypeUint16; TypeUint32; TypeUint64; TypeUint; TypeUintptr
	TypeFloat32; TypeFloat64
	TypeComplex64; TypeComplex128
	TypeUnsafePtr; TypeString; TypePointer
	TypeArray; TypeSlice; TypeStruct; TypeMap; TypeChan
	TypeInterface // Empty or non-empty (len(Methods) == 0 -> any)
	TypeFunc      // Go funcval OR native cdecl/stdcall fn ptr (via CallConv)
	TypeVector    // Hardware SIMD fixed vector (simd/archsimd)
)

type FieldDesc struct {
	Name     string
	TypeID   TypeID
	Offset   int64 // Target-accurate byte offset (honors structs.HostLayout)
	Embedded bool
	Tag      string
}

type MethodDesc struct {
	Name    string
	SigID   TypeID
	PkgPath string
}

// Type represents a Go-semantic type inside a goir.Package (arena-backed).
type Type struct {
	ID         TypeID
	Kind       TypeKind
	Name       string             // Canonical named type identity (for RTTI / devirt)
	Size       int64              // Target byte size
	Align      int64              // Target byte alignment
	hostLayout bool
	callConv   directive.CallConv // Valid for TypeFunc (Go | Cdecl | Stdcall)
	variadic   bool
	hasPtrs    bool
	elemID     TypeID             // Pointer / Array / Slice / Map value / Chan / Vector
	keyID      TypeID             // Map key type
	ArrayLen   int64              // Array or Vector lane count
	ChanDir    uint8              // 1=Recv, 2=Send, 3=Both
	Fields     []FieldDesc
	Methods    []MethodDesc
	Params     []TypeID
	Results    []TypeID
	pkg        *Package
}

func (t *Type) HasHostLayout() bool          { return t.hostLayout }
func (t *Type) CallConv() directive.CallConv { return t.callConv }
func (t *Type) IsNativeFunc() bool           { return t.Kind == TypeFunc && t.callConv.IsNative() }
func (t *Type) IsVariadic() bool             { return t.variadic }
func (t *Type) HasPointers() bool            { return t.hasPtrs }
func (t *Type) IsEmptyInterface() bool       { return t.Kind == TypeInterface && len(t.Methods) == 0 }
func (t *Type) Elem() *Type                  { return t.pkg.Type(t.elemID) }
func (t *Type) Key() *Type                   { return t.pkg.Type(t.keyID) }
func (t *Type) FieldType(i int) *Type        { return t.pkg.Type(t.Fields[i].TypeID) }

// Op enumerates Layer-1 Go-semantic SSA operations (strictly shrunk by Stage 5 & 6).
type Op uint16

const (
	OpInvalid Op = iota

	// SSA plumbing & constants
	OpInitMem; OpParam; OpPhi
	OpConstInt; OpConstFloat; OpConstString; OpConstNil; OpConstZero
	OpGlobalAddr; OpFuncAddr; OpUndef

	// Memory & addressing
	OpAlloc; OpHeapAlloc
	OpLoad; OpStore; OpFieldAddr; OpIndexAddr; OpPtrAdd
	OpMemCopy; OpMemZero

	// Scalar arithmetic, bitwise, compare & conversions
	OpAdd; OpSub; OpMul; OpDiv; OpRem; OpNeg
	OpAnd; OpOr; OpXor; OpShl; OpShr; OpAndNot; OpNot
	OpCmpEQ; OpCmpNE; OpCmpLT; OpCmpLE; OpCmpGT; OpCmpGE
	OpConvert // Int/Float/Complex/Ptr/String/Slice/Rune conversions

	// Safety checks (eliminated by Stage 4 Prove)
	OpBoundsCheck; OpSliceBoundsCheck; OpNilCheck

	// Go aggregates, slices & strings
	OpSliceMake; OpSliceSub; OpSliceLen; OpSliceCap; OpSlicePtr; OpSliceAppend; OpSliceCopy
	OpStringLen; OpStringPtr; OpStringConcat; OpStringIndex
	OpMakeTuple; OpExtractTuple

	// Go maps (lowered to SwissMap fast/slow paths in Stage 6.1)
	OpMapMake; OpMapLookup; OpMapAssign; OpMapDelete; OpMapLen; OpMapClear
	OpMapIterInit; OpMapIterNext

	// Go concurrency & channels (lowered in Stage 5 coro + Stage 6.1)
	OpChanMake; OpChanSend; OpChanRecv; OpChanClose; OpChanLen; OpChanCap; OpChanSelect
	OpGoSpawn; OpPreemptCheck

	// Go interfaces & closures (devirtualized in Stage 4; lowered in Stage 6.1)
	OpMakeIface; OpIfaceData; OpIfaceType; OpTypeAssert; OpIfaceCall
	OpMakeClosure; OpClosureEnv

	// Go defer, panic & recover (lowered in Stage 6.3)
	OpDeferPush; OpDeferRun; OpPanic; OpRecover

	// Calls, C/C++/Python interop, atomics, SIMD & intrinsics
	OpCall; OpCallIndirect; OpForeignCall; OpPyCall
	OpAtomic; OpSIMD; OpIntrinsic; OpLLVMIntrinsic; OpKeepAlive

	// Stage 5 stackless-only ops (emitted ONLY by internal/coro, lowered in Stage 6.1)
	OpCoroAllocFrame; OpCoroSuspend
)

type ValueFlags uint32

const (
	FlagNoScan     ValueFlags = 1 << iota // Proven pointer-free allocation
	FlagInBounds                          // Proven in-bounds by Stage 4 Prove
	FlagNonNil                            // Proven non-nil by Stage 4 Prove
	FlagDStack                            // Routed to Per-G LIFO data side-stack
	FlagStackMap                          // Non-escaping small map allocated on stack/dstack
	FlagCWrapSafe                         // Requires lazy detach-M / per-site CFence check
	FlagNonBlock                          // //llgo:nonblocking or IsAllowlistedNonBlockingC
	FlagNoCFence                          // #cgo nocallback or IsNoCFenceC
	FlagNoEnterC                          // Coalesced by Stage 4 CWrapCoalesce
	FlagNoExitC                           // Coalesced by Stage 4 CWrapCoalesce
	FlagGuardedWPD                        // Carries 1-2 target guarded WPD hint
)

type TermKind uint8

const (
	TermInvalid TermKind = iota
	TermBr
	TermCondBr
	TermSwitch
	TermRet
	TermPanic
	TermUnreachable
)

// Value is an arena-allocated SSA instruction with object-oriented accessors.
type Value struct {
	ID      ssa.ValueID
	Op      Op
	TypeID  TypeID
	Mem     ssa.ValueID // Explicit incoming memory token (NoValue for pure ops)
	argOff  uint32
	argLen  uint16
	flags   ValueFlags
	AuxInt  int64
	AuxSym  SymID
	AuxType TypeID
	Pos     token.Pos
	fn      *Func
}

func (v *Value) Type() *Type                 { return v.fn.pkg.Type(v.TypeID) }
func (v *Value) Args() []ssa.ValueID         { return v.fn.args[v.argOff : v.argOff+uint32(v.argLen)] }
func (v *Value) Arg(i int) *Value            { return v.fn.Value(v.Args()[i]) }
func (v *Value) HasFlag(f ValueFlags) bool   { return v.flags&f != 0 }
func (v *Value) IsPure() bool                { return v.Mem == ssa.NoValue }
func (v *Value) IsNoScan() bool              { return v.HasFlag(FlagNoScan) }
func (v *Value) IsInBounds() bool            { return v.HasFlag(FlagInBounds) }
func (v *Value) IsNonNil() bool              { return v.HasFlag(FlagNonNil) }
func (v *Value) UsesDStack() bool            { return v.HasFlag(FlagDStack) }
func (v *Value) SymName() string             { return v.fn.pkg.Symbol(v.AuxSym) }

type Block struct {
	ID       ssa.BlockID
	preds    []ssa.BlockID
	succs    []ssa.BlockID
	values   []ssa.ValueID
	Term     TermKind
	TermArgs []ssa.ValueID
	Targets  []ssa.BlockID
	Switch   []int64
	fn       *Func
}

func (b *Block) Preds() []ssa.BlockID   { return b.preds }
func (b *Block) Succs() []ssa.BlockID   { return b.succs }
func (b *Block) ValueIDs() []ssa.ValueID { return b.values }

type FuncPolicy uint16

const (
	PolicyNoInline FuncPolicy = 1 << iota
	PolicyNoSplit
	PolicyNoEscape
	PolicyUintptrEscapes
	PolicyNoLoopPreempt // runtime, internal/runtime/maps, internal/runtime/atomic
	PolicySkipCrossInl  // runtime
	PolicyExported      // //export, //go:wasmexport, or C./stdcall. body
	PolicyNonBlocking
)

type Func struct {
	Sym            string
	SigID          TypeID
	policy         FuncPolicy
	TargetFeatures string // Non-empty for Stage 4 FMV clones (e.g. "+avx2")
	blocks         []Block
	values         []Value
	args           []ssa.ValueID // Flat operand arena shared across all Values
	pkg            *Package
}

func (fn *Func) Sig() *Type                     { return fn.pkg.Type(fn.SigID) }
func (fn *Func) Entry() *Block                  { return &fn.blocks[0] }
func (fn *Func) Block(id ssa.BlockID) *Block    { return &fn.blocks[id] }
func (fn *Func) Value(id ssa.ValueID) *Value    { return &fn.values[id] }
func (fn *Func) Blocks() []Block                { return fn.blocks }
func (fn *Func) SuppressLoopPreempt() bool      { return fn.policy&PolicyNoLoopPreempt != 0 }
func (fn *Func) SkipCrossPkgInline() bool       { return fn.policy&PolicySkipCrossInl != 0 }
func (fn *Func) IsExported() bool               { return fn.policy&PolicyExported != 0 }
func (fn *Func) DomTree() *ssa.DomTree          { return ssa.BuildDomTree(fn) }
func (fn *Func) Loops() []*ssa.Loop             { return fn.DomTree().Loops(fn) }
func (fn *Func) Liveness(track func(ssa.ValueID) bool) *ssa.Liveness {
	return ssa.BuildLiveness(fn, track)
}
func (fn *Func) Verify() error                  { return fn.DomTree().VerifySSA(fn) }

// PkgPolicy encapsulates compiling-runtime rules (centralized in goir/policy.go).
type PkgPolicy struct {
	pkgPath string
}

func (p PkgPolicy) SuppressLoopPreempt() bool // runtime, internal/runtime/maps, internal/runtime/atomic
func (p PkgPolicy) SkipCrossPkgInline() bool  // runtime
func (p PkgPolicy) SeedAllFuncsInReach() bool // runtime

type Global struct {
	Sym     string
	TypeID  TypeID
	Storage types.StorageClass // StorageDefault | StorageTLS (//llgointernal:tls) | StorageGLS (//llgointernal:gls)
	Const   bool
	Align   int32
	Data    []byte
}

// Package is the frozen Stage 2 output (read-only during Stages 3-6).
type Package struct {
	PkgPath  string
	types    []Type
	symbols  []string
	Globals  []Global
	Funcs    []*Func
	InitSyms []SymID
	Embeds   []EmbedBlob
	Summary  *RawSummary // Frozen L2 IPA metadata (cached on disk for Early Cutoff)
}

func (p *Package) Type(id TypeID) *Type { return &p.types[id] }
func (p *Package) Symbol(id SymID) string { return p.symbols[id] }
func (p *Package) Func(sym string) *Func
func (p *Package) Policy() PkgPolicy    { return PkgPolicy{pkgPath: p.PkgPath} }
func (p *Package) Verify() error
```

### 3.2 Stage 2 Passes & Centralized Compiling-Runtime Policy (Package-Parallel)
1. **Generic Monomorphization** (per-package concrete instantiations + canonical mangled names).
2. **`goir` SSA Construction** from frozen `*types.Package` + `*ast.File`/`*gotypes.Info` (which are immediately dropped once Stage 2 finishes):
   - Embeds `//go:embed` static data blobs (`string`, `[]byte`, `embed.FS`).
   - Applies `-ldflags -X` string global overrides and `-ldflags -k` (`GOEXPERIMENT=fieldtrack`) deterministically without mutating source ASTs.
   - Respects `AsmGlobalDefs` (assembly `GLOBL` symbols) and `-gcflags -d=converthash=qy` saturating float→uint conversion semantics.
3. **Centralized Compiling-Runtime Policy (`pkg.Policy()`)**:
   - `pkg.Policy().SuppressLoopPreempt()`: disables loop back-edge preemption checks inside `runtime`, `internal/runtime/maps`, and `internal/runtime/atomic` (matching Go's `-+` rule so internal spinlocks & SwissMap probe loops never yield mid-critical-section or infect stdlib into coroutines).
   - `pkg.Policy().SkipCrossPkgInline()` & `pkg.Policy().SeedAllFuncsInReach()` for `runtime`.
4. **Base `Mem2Reg` + Constant Folding / Simple DCE** (produces clean canonical SSA without cross-package assumptions).
5. **Emit Frozen `L2 RawSummary`**: Per-function local call edges, raw local suspend/safepoint flags, small-function candidate IR bodies, rich local escape summaries, factory-return concrete types, and concrete interface conversions.

---

## 4. Stage 3: Pure-Metadata Whole-Program IPA (`internal/ipa`) — OO `ProgramFacts`

Runs a fast fixed-point over `[]*goir.RawSummary` **without mutating any IR**, producing frozen, object-oriented query handles (`FuncFacts`, `IfaceSlotFacts`, `PkgSliceFacts`):

```go
package ipa

// EscapeSummary captures interprocedural escape & aliasing facts for a function or interface method.
type EscapeSummary struct {
	noEscapeParamMask    uint64
	retAliasParamMask    uint64
	envFieldNoEscapeMask uint64
}

func (e EscapeSummary) ParamEscapes(idx int) bool     { return e.noEscapeParamMask&(1<<idx) == 0 }
func (e EscapeSummary) ParamAliasesReturn(idx int) bool { return e.retAliasParamMask&(1<<idx) != 0 }
func (e EscapeSummary) EnvFieldEscapes(idx int) bool  { return e.envFieldNoEscapeMask&(1<<idx) == 0 }

// FuncFacts is the frozen, read-only IPA view of one function symbol.
type FuncFacts struct {
	reachable         bool
	maySuspend        bool
	maySafepoint      bool
	noNormalSafepoint bool
	escape            EscapeSummary
}

func (f FuncFacts) Reachable() bool        { return f.reachable }
func (f FuncFacts) MaySuspend() bool       { return f.maySuspend }
func (f FuncFacts) MaySafepoint() bool     { return f.maySafepoint }
func (f FuncFacts) IsPureLeaf() bool       { return f.noNormalSafepoint }
func (f FuncFacts) Escape() EscapeSummary  { return f.escape }

// IfaceSlotFacts is the frozen closed-world RTA/WPD view of one interface method slot.
type IfaceSlotFacts struct {
	monoTarget string
	biTargets  [2]string
	hasBi      bool
	escape     EscapeSummary
}

func (s IfaceSlotFacts) MonomorphicTarget() (string, bool)     { return s.monoTarget, s.monoTarget != "" }
func (s IfaceSlotFacts) BimorphicTargets() ([2]string, bool)   { return s.biTargets, s.hasBi }
func (s IfaceSlotFacts) Escape() EscapeSummary                 { return s.escape }

// ProgramFacts is the FROZEN, READ-ONLY output of Stage 3 whole-program IPA.
type ProgramFacts struct {
	funcs          map[string]FuncFacts
	ifaceSlots     map[string]IfaceSlotFacts
	factoryMethods map[string]string
	pkgSliceHash   map[string][32]byte
	hasCCallback   bool
}

func (p *ProgramFacts) Func(sym string) FuncFacts
func (p *ProgramFacts) IfaceSlot(slotKey string) IfaceSlotFacts
func (p *ProgramFacts) FactoryMethod(callSym, slotKey string) (string, bool)
func (p *ProgramFacts) HasCCallback() bool          { return p.hasCCallback }
func (p *ProgramFacts) SliceHash(pkgPath string) [32]byte
```

---

## 5. Stage 4: Single-Pass Forward Optimization (`internal/opt`)

Consumes frozen `*goir.Package` + frozen `*ipa.ProgramFacts` (package-parallel) and executes in **strict forward order — every pass runs once, never revisited**:

1. **`Intrinsics` Recognition**: Rewrites `math/bits` (`OnesCount`, `LeadingZeros`, `TrailingZeros`, `RotateLeft`, `ReverseBytes`, `Add`/`Sub`/`Mul`), `math` (`Sqrt`, `FMA`, `Abs`, `Floor`, `Ceil`, `Trunc`), and `internal/bytealg` into canonical hardware `goir.OpIntrinsic` ops.
2. **`Specialize` (optional, Phase 2)** & **`Devirt` (RTA + Factory + Guarded WPD Tagging)**:
   - Rewrites monomorphic `facts.IfaceSlot(k).MonomorphicTarget()` and `facts.FactoryMethod(call, k)` interface calls directly into static `OpCall`.
   - Tags remaining 1–2 target indirect interface calls with `FlagGuardedWPD` for sound guarded monomorphic/bimorphic devirtualization (`if fnPtr == @target { call @target } else { indirect }`).
3. **Single `Inline` (Intra- & Cross-Package)**: One unified cost-model inliner handling both same-package and cross-package small bodies (including cross-package `sync.Mutex.Lock` fast-path bridges), followed immediately by lightweight `Mem2Reg` + ConstFold/DCE cleanup.
4. **Single `Escape` Analysis**: Runs once with complete post-inline, post-devirt, interprocedural `FuncFacts.Escape()` + `IfaceSlotFacts.Escape()` visibility (honoring `internal/abi.NoEscape` and `#cgo noescape`):
   - Promotes non-escaping heap allocations and `MakeSlice` backing arrays to stack allocas with strict safety caps (**64 KiB** max single object/slice, **128 KiB** cumulative per-function budget — matching Go's `MaxImplicitStackVarSize` and protecting 512 KiB worker stacks);
   - Routes non-escaping large buffers (`io.Copy` 32 KiB) to **Per-G LIFO Data Side-Stack (`dstack`)**;
   - Routes small non-escaping maps to **stack-allocated SwissMap**;
   - Tags `FlagNoScan` and computes exact `NoCapture` parameter masks (`ParamAttr`).
5. **Single `Prove` (Extended BCE + `NilCheck` Elimination)**: Uses `fn.DomTree()` and `fn.Loops()` induction variables to prove bounds/subslice checks and non-nil invariants across post-inline code.
6. **`CombineBytes` + `ClosureOpt` + `CWrapCoalesce` + Zero-Sized Interface Elision**:
   - `CombineBytes`: merges byte loads/stores into wide loads + bswap;
   - `ClosureOpt`: eliminates non-escaping closure allocations, elides zero-sized interface boxing, and **hoists provably read-only closure `.env` field loads out of loops to block 0**;
   - `CWrapCoalesce`: merges consecutive blocking `ForeignCall` ops in the same basic block (separated only by pure/non-allocating/non-suspending ops) into a single outer `inCSince` enter/exit region (`FlagNoExitC` / `FlagNoEnterC`).
7. **Single `Loop Strip-Mining`**: Hoists `PreemptCheck` out of tight countable loops (marking proven pure-leaf inner loops safepoint-free); because inlining is already complete, Strip-Mining never needs incremental re-execution later.
8. **`FMV` (Function Multi-Versioning, Phase 2)**: Scans CPU-feature-guarded SIMD branches (`if archsimd.X86.AVX2() { ... }`) and outlines each guarded subgraph into a sibling `NoInline` function tagged with `TargetFeatures("+avx2" / "+avx512")`.

*(Stage 5 — `internal/coro` — runs next; see [03-concurrency-coro-scheduler.md](./03-concurrency-coro-scheduler.md).)*

---

## 6. Stage 6: Monotonic Lowering (`internal/lower`) → Layer 2 `internal/lir`

### 6.1 Ordered Lowering Sub-Steps
- **6.1 Go Data, RTTI, GLS & Interop Lowering**: Target- & Go-version-accurate RTTI (Go 1.24–1.27+), **compiler-synthesized per-struct `Eq`/`Hash`** (`rtti_eqhash`), **type-specialized SwissMap fast paths** (`fast32`/`fast64`/`faststr`/`fastptr` + `<=128B` direct access), `slice`/`string`/`iface`/`closure` (`swiftself`), `chan`/`select`, `//llgointernal:gls` per-goroutine slot lowering, `py.*` CPython C-API bridges, uniform `atomic` ops, and `nosuspend` guard sinking.
- **6.2 C & C++ Interop Lowering**: Physical `cabi` classification (`aapcs64`, `sysv_x64`, `win64`, `abi32`) into `sret`/`byval`/register-split signatures; `//llgointernal:tls` lowering to `lir.Global.TLSModel`; per-site epoch-token `CFence` split for blocking `ForeignCall`s (excluding `IsNoCFenceC`, `IsAllowlistedNonBlockingC`, `#cgo nocallback`); C/C++→Go `$ccb` boundary wrappers.
- **6.3 Defer & Exception Lowering**: Open-Coded Defer bitmasks + acyclic DWARF `invoke`/`landingpad` (or SJLJ / Windows SEH on non-DWARF targets).
- **6.4 `GCModeCaps`-Driven Precise GC Lowering (Single Pass)**:
  - Consults active `GCModeCaps` (skips shadow roots and/or write barriers for `bdwgc`, `nogc`, `arena`).
  - Inserts hybrid Yuasa+Dijkstra write barriers reusing dominating `tlsPtr` (`wb_ptr_tls` / `tlsPtr + offset` for `gc_mcache`/`cur_m`).
  - Runs one `fn.Liveness(...)` pass on `lir`: collapses interior-pointer / `GEP` / single-base `PHI`/`Select` aliases into one base root slot, skips non-heap & unmutated caller-rooted args (`swiftself` `.env` & `$iface` receivers), honors `KeepAlive`/`uintptrescapes`, and shrink-wraps `gcPush`/`gcPop` off non-safepoint fast paths.
- **6.5 `cgu.Verify()` Hard Gate**: Asserts zero remaining Go ops, physical layouts complete, valid `FuncSpec`, valid `invoke` unwind edges, and balanced `gcPush`/`gcPop`.

### 6.2 Layer 2: `internal/lir` Concrete OO Definitions (Sole Backend Input)

`internal/lir` contains **ZERO Go-semantic types or ops** and **ZERO coroutine/defer/analysis hacks**. Function metadata is carried by a slim 10-field `FuncSpec` with clean OO methods:

```go
package lir

import (
	"go/token"

	"github.com/xgo-dev/llgo/internal/ssa"
)

type TypeID uint32

// PhysKind enumerates strictly physical machine/LLVM-level types (ZERO Go types).
type PhysKind uint8

const (
	PhysVoid PhysKind = iota
	PhysI1; PhysI8; PhysI16; PhysI32; PhysI64
	PhysF32; PhysF64
	PhysPtr    // Opaque physical pointer
	PhysVec    // Fixed-width SIMD vector <ArrayLen x Elem>
	PhysArray  // [ArrayLen x Elem]
	PhysStruct // Packed or aligned physical field layout
)

type PhysType struct {
	ID       TypeID
	Kind     PhysKind
	Size     int64
	Align    int64
	elemID   TypeID
	ArrayLen int64
	Fields   []TypeID
	Packed   bool
	cgu      *CGU
}

func (t *PhysType) IsScalar() bool    { return t.Kind >= PhysI1 && t.Kind <= PhysPtr }
func (t *PhysType) IsVector() bool    { return t.Kind == PhysVec }
func (t *PhysType) IsAggregate() bool { return t.Kind == PhysArray || t.Kind == PhysStruct }
func (t *PhysType) Elem() *PhysType   { return t.cgu.Type(t.elemID) }
func (t *PhysType) FieldType(i int) *PhysType { return t.cgu.Type(t.Fields[i]) }

type CallConv uint8

const (
	CCGo CallConv = iota
	CCC
	CCStdcall
	CCWasm
	CCPreserveMost // Cold runtime slow paths (gc alloc slow, panic)
)

type Linkage uint8

const (
	LinkExternal Linkage = iota
	LinkInternal
	LinkPrivate
	LinkOnceODR
	LinkWeak
	LinkAvailableExternally
)

type Visibility uint8

const (
	VisDefault Visibility = iota
	VisHidden
)

type FuncAttr uint32

const (
	AttrNoInline FuncAttr = 1 << iota
	AttrAlwaysInline
	AttrCold
	AttrOptSize
	AttrNoUnwind
	AttrPreserveFP
	AttrNoReturn
)

type ParamAttr uint16

const (
	ParamSRet      ParamAttr = 1 << iota // Struct return pointer
	ParamByVal                           // Pass aggregate by value on stack
	ParamNoCapture                       // Pointer does not escape callee
	ParamReadOnly                        // Memory referenced by pointer is read-only
	ParamSwiftSelf                       // Closure env / MakeFunc context register (X20/R13)
)

type ParamSpec struct {
	TypeID    TypeID
	Attr      ParamAttr
	ByValSize int64 // Valid iff IsByVal()
}

func (p ParamSpec) IsSRet() bool      { return p.Attr&ParamSRet != 0 }
func (p ParamSpec) IsByVal() bool     { return p.Attr&ParamByVal != 0 }
func (p ParamSpec) IsNoCapture() bool { return p.Attr&ParamNoCapture != 0 }
func (p ParamSpec) IsReadOnly() bool  { return p.Attr&ParamReadOnly != 0 }
func (p ParamSpec) IsSwiftSelf() bool { return p.Attr&ParamSwiftSelf != 0 }

type FuncSig struct {
	CallConv CallConv
	Variadic bool
	Params   []ParamSpec
	Results  []TypeID // 0, 1, or small register-return tuple
}

type SectionAttr struct {
	Kind     uint8  // 0=Default, 1=Startup, 2=Ctor, 3=Named
	Priority uint16 // Valid for Ctor
	Name     string // Valid for Named
}

type PlatformAttr struct {
	WasmImportMod  string
	WasmImportName string
	WasmExportName string
	TargetFeatures string // e.g. "+avx2" for FMV clones
}

// FuncSpec is the slim, backend-agnostic function contract (10 clean fields).
type FuncSpec struct {
	Sym      string
	Sig      FuncSig
	Linkage  Linkage
	Vis      Visibility
	Attr     FuncAttr
	Section  SectionAttr
	Platform PlatformAttr
}

func (s *FuncSpec) HasAttr(a FuncAttr) bool { return s.Attr&a != 0 }
func (s *FuncSpec) IsNoUnwind() bool        { return s.HasAttr(AttrNoUnwind) }
func (s *FuncSpec) IsCold() bool            { return s.HasAttr(AttrCold) }
func (s *FuncSpec) IsExported() bool        { return s.Linkage == LinkExternal && s.Vis == VisDefault }

// Op enumerates strictly physical low-level SSA operations (ZERO Go/Coro/Defer ops).
type Op uint16

const (
	OpInvalid Op = iota

	// SSA & constants
	OpParam; OpPhi
	OpConstInt; OpConstFloat; OpConstNull; OpConstZero; OpUndef
	OpSymAddr

	// Physical memory
	OpStackAlloc
	OpLoad; OpStore
	OpGEP; OpFieldPtr
	OpMemcpy; OpMemmove; OpMemset

	// Integer & float arithmetic, bitwise, compare & physical casts
	OpIAdd; OpISub; OpIMul; OpSDiv; OpUDiv; OpSRem; OpURem
	OpFAdd; OpFSub; OpFMul; OpFDiv; OpFNeg
	OpAnd; OpOr; OpXor; OpShl; OpLShr; OpAShr
	OpICmp; OpFCmp // Predicate in AuxInt
	OpZExt; OpSExt; OpTrunc
	OpFPToSI; OpFPToUI; OpSIToFP; OpUIToFP; OpFPExt; OpFPTrunc
	OpPtrToInt; OpIntToPtr; OpBitCast; OpSelect
	OpExtractValue; OpInsertValue

	// Hardware atomics, fences, SIMD & LLVM intrinsics
	OpAtomicLoad; OpAtomicStore; OpAtomicRMW; OpAtomicCmpXchg; OpFence
	OpSIMD          // Fixed-vector hardware op (sub-op in AuxInt)
	OpHWIntrinsic   // Portable hardware op (ctpop, ctlz, cttz, bswap, fshl, sqrt, fma, ...)
	OpLLVMIntrinsic // Dynamic `llvm.<name>` intrinsic (AuxSym holds overload name; immargs validated in Stage 7)

	// Calls, inline asm & DWARF EH
	OpCall; OpCallIndirect; OpInlineAsm
	OpLandingPad // Must be first non-phi instruction in unwind target block
	OpResume     // Re-propagate uncaught foreign/Go exception
)

type TermKind uint8

const (
	TermInvalid TermKind = iota
	TermBr
	TermCondBr
	TermSwitch
	TermInvoke // Call/CallIndirect with NormalTarget (Targets[0]) & UnwindTarget (Targets[1])
	TermRet
	TermUnreachable
)

type Value struct {
	ID     ssa.ValueID
	Op     Op
	TypeID TypeID
	argOff uint32
	argLen uint16
	AuxInt int64  // Const value / predicate / atomic ordering / alignment / sub-op
	AuxSym string // Callee or global symbol
	Flags  uint32 // Volatile, InBounds, MustTail, NoUnwind, GuardedWPD, BranchWeights
	Pos    token.Pos
	fn     *Func
}

func (v *Value) Type() *PhysType     { return v.fn.cgu.Type(v.TypeID) }
func (v *Value) Args() []ssa.ValueID { return v.fn.args[v.argOff : v.argOff+uint32(v.argLen)] }
func (v *Value) Arg(i int) *Value    { return v.fn.Value(v.Args()[i]) }

type Block struct {
	ID       ssa.BlockID
	preds    []ssa.BlockID
	succs    []ssa.BlockID
	values   []ssa.ValueID
	Term     TermKind
	TermArgs []ssa.ValueID
	Targets  []ssa.BlockID // For TermInvoke: [normal, unwind]
	Switch   []int64
}

func (b *Block) Preds() []ssa.BlockID    { return b.preds }
func (b *Block) Succs() []ssa.BlockID    { return b.succs }
func (b *Block) ValueIDs() []ssa.ValueID { return b.values }

type Func struct {
	Spec   FuncSpec
	blocks []Block
	values []Value
	args   []ssa.ValueID
	cgu    *CGU
}

func (fn *Func) Entry() *Block                 { return &fn.blocks[0] }
func (fn *Func) Block(id ssa.BlockID) *Block   { return &fn.blocks[id] }
func (fn *Func) Value(id ssa.ValueID) *Value   { return &fn.values[id] }
func (fn *Func) Blocks() []Block               { return fn.blocks }
func (fn *Func) DomTree() *ssa.DomTree         { return ssa.BuildDomTree(fn) }
func (fn *Func) Liveness(track func(ssa.ValueID) bool) *ssa.Liveness
func (fn *Func) Verify() error

type Reloc struct {
	Offset int64
	Sym    string
	Addend int64
	Kind   uint8 // 1=AbsPtr, 2=Rel32
}

type TLSModel uint8

const (
	TLSNone TLSModel = iota
	TLSGeneralDynamic
	TLSLocalExec
	TLSInitialExec
)

type Global struct {
	Sym      string
	TypeID   TypeID
	Linkage  Linkage
	Vis      Visibility
	TLSModel TLSModel // Non-zero for //llgointernal:tls globals
	Const    bool
	Align    int32
	Section  string
	Data     []byte  // Raw static initializer bytes (nil => zeroinit)
	Relocs   []Reloc // Static pointer/offset relocations inside Data
}

func (g *Global) IsTLS() bool { return g.TLSModel != TLSNone }

// CGU is a deterministic, cache-keyed Codegen Unit handed directly to Stage 7 backends.
type CGU struct {
	ID      string
	Hash    [32]byte
	types   []PhysType
	Globals []Global
	Funcs   []*Func
}

func (c *CGU) Type(id TypeID) *PhysType { return &c.types[id] }
func (c *CGU) Func(sym string) *Func

// Verify enforces Stage 6.5 invariants: zero unlowered ops, physical layout validity,
// SSA dominance, valid invoke unwind targets, and balanced GC shadow-stack frames.
func (c *CGU) Verify() error
```

---

## 7. End-to-End SSA Samples (`Go` → `goir` → Post-`coro` `goir` → `lir`)

### Source Go Function

```go
package demo

import "unsafe"

//llgo:cdecl
type CmpFunc func(a, b unsafe.Pointer) int32

//go:linkname cBsearch C.bsearch
func cBsearch(key, base unsafe.Pointer, nel, width uintptr, cmp CmpFunc) unsafe.Pointer

func FindAfterRecv(ch <-chan int32, arr []int32, cmp CmpFunc) (found int32) {
    defer func() {
        if recover() != nil {
            found = -1
        }
    }()
    k := <-ch
    p := cBsearch(unsafe.Pointer(&k), unsafe.Pointer(&arr[0]), uintptr(len(arr)), 4, cmp)
    if p != nil {
        return *(*int32)(p)
    }
    return 0
}
```

### Layer 1: `goir` (Output of Stage 4 `opt`)

```text
; ProgramFacts: MaySuspend=true, MaySafepoint=true, Escape(arr)=NoEscape
func @demo.FindAfterRecv(ch: <-chan int32, arr: []int32, cmp: cdecl func(ptr,ptr)i32) -> (found: i32)
  entry(m0: mem):
    %found = alloc i32, zeroinit, name="found", m0                 ; -> m1
    %k     = alloc i32, nozero,   name="k",     m1                 ; -> m2
    %dp, m3 = defer.push @demo.FindAfterRecv$defer0(%found), m2
    %v, %ok, m4 = chan.recv ch, m3                                 ; [suspend-site #1]
    m5 = store %k, %v, m4
    %len = slice.len arr
    m6 = bounds.check 0 < %len, m5
    %base = slice.ptr arr
    %p, m7 = foreign.call cdecl @bsearch(%k, %base, %len, 4:u64, cmp), flags=[CWrapSafe], m6
    %nonnil = cmp.ne %p, nil
    br %nonnil, bb_hit(m7), bb_miss(m7)

  bb_hit(m8: mem):
    %val, m9 = load i32, %p, m8
    m10 = store %found, %val, m9
    br bb_ret(m10)

  bb_miss(m11: mem):
    m12 = store %found, 0:i32, m11
    br bb_ret(m12)

  bb_ret(m13: mem):
    m14 = defer.run %dp, m13
    %ret, m15 = load i32, %found, m14
    ret %ret, m15
```

### Stage 5: Post-`coro` `goir` (`CoroMode == Stackless`; skipped in `Stackful`/`Pthread`)

```text
; Precise frame (eligible for Per-G cframe <= 512B): pointers packed first -> PtrData=32, PtrBitmap=0b1001
type %frame.FindAfterRecv = struct {
    child:   ptr  @0   ; [GC ptr] child frame
    resume:  u64  @8   ; [non-GC] resume PC
    state:   i32  @16  ; [non-GC] state ID (1 = after chan.recv)
    flags:   u32  @20  ; [non-GC]
    arr_ptr: ptr  @24  ; [GC ptr] live slice.ptr across suspend-site #1
    arr_len: i64  @32  ; [non-GC]
    cmp:     ptr  @40  ; [non-GC] bare cdecl fn ptr
    found:   i32  @48  ; [non-GC] defer-visible local
    k:       i32  @52  ; [non-GC]
} ; size=56, align=8

func @demo.FindAfterRecv$coro(tls: ptr, frame: ptr, ch: <-chan int32, arr: []int32, cmp: ptr) -> i32
  entry(m0: mem):
    %is_resume = cmp.ne frame, nil
    br %is_resume, bb_resume_1(m0), bb_fast_entry(m0)

  bb_fast_entry(m1: mem):
    %v, %susp, m2 = call @runtime.chanRecv$coro(tls, nil, ch), m1
    br %susp, bb_suspend_1(m2), bb_after_recv(%v, m2)

  bb_suspend_1(m3: mem):                                           ; [cold] lazy alloc only on real park
    %f, m4 = coro.alloc_frame 56, @rtti.frame.FindAfterRecv, m3
    m5 = store.field %f.arr_ptr, slice.ptr(arr), m4
    ; ... save arr_len, cmp, state=1, resume=@demo.FindAfterRecv$resume ...
    ret 0:i32, m5

  bb_after_recv(%val: i32, m6: mem):                               ; continues directly to bsearch + defer
    ; ...
```

### Layer 2: `lir` (Output of Stage 6 `lower` — Sole Backend Input)

```text
; FuncSpec{Sym: "demo.FindAfterRecv$coro", Sig: Go(ptr,ptr,ptr,ptr,i64,ptr)->i32, Linkage: Internal, Attr: PreserveFP}
global internal @demo.bsearch.1$site : i32 = 0                     ; per-site 4B epoch token

func internal @demo.FindAfterRecv$coro(
    %tls: ptr, %frame: ptr, %ch: ptr, %arr_p: ptr, %arr_l: i64, %cmp: ptr
) -> i32 {
  entry:
    %eh_slot = stack.alloc [64 x i8], align 8
    %gc_slot = stack.alloc { ptr, i32, i32, ptr }, align 8         ; 1 live GC root slot
    %found   = stack.alloc i32, align 4
    %k       = stack.alloc i32, align 4
    store i32 0, %found
    ; ... fast/resume dispatch omitted ...

  bb_call_c:
    store ptr %arr_p, (gep %gc_slot, 16)
    call @runtime.gcPush1(%tls, %gc_slot) [nounwind]               ; shrink-wrapped precise root

    %s   = load i32, @demo.bsearch.1$site
    %tok = load i32, @__llgo_cfence_safe_token
    %ok  = icmp eq %s, %tok
    br %ok, bb_c_fast, bb_c_cold [likely]                          ; 0 setjmp for safe .so/.a

  bb_c_fast:
    %m = load ptr, (gep %tls, 0)
    store i64 1, (gep %m, 0)                                       ; in_c_since = 1 (lazy detach-M)
    %p1 = invoke cdecl ptr @bsearch(%k, %arr_p, %arr_l, 4:i64, %cmp)
            to bb_c_fast_exit unwind bb_lpad

  bb_c_fast_exit:
    store i64 0, (gep %m, 0)
    %det = load i32, (gep %m, 8)
    %nd  = icmp eq %det, 0
    br %nd, bb_c_join, bb_exit_slow [likely]

  bb_c_cold:
    %p2 = invoke go ptr @demo.bsearch.1$cfence(%k, %arr_p, %arr_l, 4:i64, %cmp)
            to bb_c_join unwind bb_lpad

  bb_c_join:
    %p = phi ptr [ %p1, bb_c_fast_exit ], [ %p2, bb_c_cold ]
    call @runtime.gcPop(%tls, %gc_slot) [nounwind]
    ; ... open-coded defer + ret ...

  bb_lpad:
    %ex = landingpad @__llgo_eh_personality catch-all
    call @__llgo_eh_enter_lpad(%eh_slot, %ex) [nounwind]
    call @demo.FindAfterRecv$defer0(%found)
    call @__llgo_eh_end_catch(%eh_slot)
    %rv = load i32, %found
    ret %rv
}
```
