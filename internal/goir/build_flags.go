package goir

import (
	"go/token"
	gotypes "go/types"

	"github.com/xgo-dev/llgo/directive"
)

func (b *pkgBuilder) hasGlobalSym(sym string) bool {
	for i := range b.pkg.NumGlobals() {
		if b.pkg.Global(i).Sym == sym {
			return true
		}
	}
	return false
}

// ensureExternWeakGlobal reports whether v refers to an extern_weak global
// (//llgointernal:weak on a foreign-linked variable) whose address may resolve
// to NULL at link time. For cross-package references it also registers a
// deduplicated External+Weak Global declaration in b.pkg so staticdata lowering
// emits extern_weak linkage and prove keeps nil checks sound even after
// cross-package inlining.
func (b *pkgBuilder) ensureExternWeakGlobal(v *gotypes.Var, sym string, elemTID TypeID) bool {
	obj := b.lookupObject(v)
	if obj == nil || !obj.IsWeak() {
		return false
	}
	ls, hasLS := obj.LinkSpec()
	if !hasLS || !ls.IsForeign() {
		return false
	}
	if v.Pkg() != b.rawPkg && !b.hasGlobalSym(sym) {
		align := int32(max(b.pkg.Type(elemTID).Align(), 1))
		b.pkg.AddGlobal(Global{
			Sym:      sym,
			TypeID:   elemTID,
			Storage:  obj.StorageClass(),
			External: true,
			Align:    align,
			Weak:     true,
		})
	}
	return true
}

// ensureExternWeakFunc reports whether fn refers to a weak external function
// declaration whose address may resolve to NULL at link time. For cross-package
// foreign weak declarations it also ensures a bodyless PolicyWeak Func
// declaration exists in b.pkg so LIR lowering emits extern_weak linkage.
func (b *pkgBuilder) ensureExternWeakFunc(fn *gotypes.Func, sym string, sig *gotypes.Signature) bool {
	obj := b.lookupObject(fn)
	if obj == nil || !obj.IsWeak() {
		return false
	}
	ls, hasLS := obj.LinkSpec()
	if fn.Pkg() == b.rawPkg {
		decl := b.funcDecls[fn]
		return decl == nil || decl.Body == nil || (hasLS && (ls.IsPullOnly || (ls.WasmModule != "" && ls.WasmName != "")))
	}
	if hasLS && ls.IsExport {
		return false
	}
	if hasLS && (ls.IsPullOnly || ls.IsForeign() || (ls.WasmModule != "" && ls.WasmName != "")) && !b.pkg.Func(sym).Valid() {
		cc := directive.CallConvGo
		if nativeCC, ok := directive.CallConvFromLinkOrigin(ls.Origin); ok {
			cc = nativeCC
		}
		pol := b.basePkgPolicy() | PolicyWeak
		if obj.IsNonBlocking() {
			pol |= PolicyNonBlocking
		}
		if obj.IsNoEscape() {
			pol |= PolicyNoEscape
		}
		if obj.IsUintptrEscapes() {
			pol |= PolicyUintptrEscapes
		}
		declSig := b.types.lowerFuncSig(sig, cc, true, ls.Variadic)
		fb := b.pkg.NewFuncBuilder(sym, declSig)
		fb.SetPolicy(pol)
		if ls.WasmModule != "" && ls.WasmName != "" {
			fb.SetWasmImport(ls.WasmModule, ls.WasmName)
		}
		b.pkg.AddFunc(fb)
	}
	return true
}

// ensureWasmImportDecl registers a deduplicated bodyless Func declaration with
// WasmImport provenance in b.pkg whenever a cross-package //go:wasmimport
// function is called, taken as a function value, or stored in a static global.
func (b *pkgBuilder) ensureWasmImportDecl(fn *gotypes.Func, sym string, sig *gotypes.Signature) {
	if fn == nil || sym == "" || sig == nil || fn.Pkg() == b.rawPkg || b.pkg.Func(sym).Valid() {
		return
	}
	obj := b.lookupObject(fn)
	if obj == nil {
		return
	}
	ls, hasLS := obj.LinkSpec()
	if !hasLS || ls.WasmModule == "" || ls.WasmName == "" {
		return
	}
	pol := b.basePkgPolicy() | b.funcPolicy[fn]
	if obj.IsNonBlocking() {
		pol |= PolicyNonBlocking
	}
	if obj.IsNoEscape() {
		pol |= PolicyNoEscape
	}
	if obj.IsUintptrEscapes() {
		pol |= PolicyUintptrEscapes
	}
	if obj.IsWeak() {
		pol |= PolicyWeak
	}
	declSig := b.types.lowerFuncSig(sig, directive.CallConvGo, true, ls.Variadic)
	fb := b.pkg.NewFuncBuilder(sym, declSig)
	fb.SetPolicy(pol)
	fb.SetWasmImport(ls.WasmModule, ls.WasmName)
	b.pkg.AddFunc(fb)
}

func (fl *funcLowerer) emitFuncAddr(fn *gotypes.Func, sym string, sig *gotypes.Signature, sigTID TypeID, pos token.Pos) int {
	var flags ValueFlags
	if fl.b.ensureExternWeakFunc(fn, sym, sig) {
		flags |= FlagExternWeak
	}
	fl.b.ensureWasmImportDecl(fn, sym, sig)
	return fl.emit(irVal{
		op:     OpFuncAddr,
		typeID: sigTID,
		auxSym: fl.b.internSym(sym),
		flags:  flags,
		pos:    pos,
		slotID: -1,
	})
}

// stdSyncMutexStateLoadFlags tags benign non-atomic reads of GOROOT sync
// synchronization fields with FlagRelaxedAtomic:
//   - internal/sync.Mutex.state in {TryLock,lockSlow,unlockSlow} (spin-reads)
//   - sync.Pool.local in (*sync.Pool).pin (load-consume paired with pinSlow's
//     atomic.StorePointer(&p.local, ...))
//
// Rationale: LLGo does not set Go's "race" build tag (internal/race.Enabled is
// false), so GOROOT's race.Acquire/race.Release hooks are compiled out;
// instead, the LLVM backend applies sanitize_thread per function (after
// inlining) to all compiled functions, so TSan observes all atomic CAS/Add/
// StorePointer and runtime semaphore happens-before edges. Tagging only these
// benign stdlib reads -- gated on genuine ScopeStdPatch + package provenance
// so user modules or //go:linkname cannot spoof them -- survives cross-package
// inlining and coroutine splitting, and lowers to barrier-free monotonic
// loads on normal desktop OS targets (and acquire under TSan for pointer
// load-consume so TSan models C11 consume-to-acquire promotion).
func (fl *funcLowerer) stdSyncMutexStateLoadFlags(sel *gotypes.Selection) ValueFlags {
	if sel == nil || fl.b.cfg.Scope != directive.ScopeStdPatch {
		return 0
	}
	var wantField, wantType string
	switch fl.b.rawPkg.Path() {
	case "internal/sync":
		switch fl.sym {
		case "(*internal/sync.Mutex).TryLock",
			"(*internal/sync.Mutex).lockSlow",
			"(*internal/sync.Mutex).unlockSlow":
			wantField, wantType = "state", "Mutex"
		default:
			return 0
		}
	case "sync":
		switch fl.sym {
		case "(*sync.Pool).pin", "(*sync.Pool).getSlow":
			wantField, wantType = "local", "Pool"
		default:
			return 0
		}
	default:
		return 0
	}
	field, ok := sel.Obj().(*gotypes.Var)
	if !ok || field == nil || field.Name() != wantField || field.Pkg() != fl.b.rawPkg {
		return 0
	}
	recv := gotypes.Unalias(sel.Recv())
	if ptr, ok := recv.(*gotypes.Pointer); ok {
		recv = gotypes.Unalias(ptr.Elem())
	}
	named, ok := recv.(*gotypes.Named)
	if !ok || named.Obj() == nil || named.Obj().Name() != wantType || named.Obj().Pkg() != fl.b.rawPkg {
		return 0
	}
	return FlagRelaxedAtomic
}
