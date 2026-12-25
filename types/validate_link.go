package types

import (
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

func bindAndValidateDirectives(
	fset *token.FileSet,
	pkgPath string,
	spec *target.Spec,
	scope directive.PackageScope,
	dirs []*directive.FileDirectives,
	idx *declIndex,
	rawPkg *gotypes.Package,
	callConvs map[typeKey]directive.CallConv,
	ensureObj func(gotypes.Object) *Object,
	scopeErrorAtPos map[diag.Span]bool,
	bag *diag.Bag,
) {
	emitScopeError := func(pos token.Pos, msg string) {
		sp := spanFromPos(fset, pos)
		if scopeErrorAtPos[sp] {
			return
		}
		scopeErrorAtPos[sp] = true
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0203",
			Severity: diag.SeverityError,
			Span:     sp,
			Message:  msg,
		})
	}

	type funcCCEntry struct {
		fn   *gotypes.Func
		cc   directive.CallConv
		pos  token.Pos
		name string
	}
	funcCCs := make(map[*gotypes.Func]funcCCEntry)
	exportFromGoExport := make(map[*gotypes.Func]bool)

	for _, fd := range dirs {
		if fd == nil {
			continue
		}
		for _, d := range fd.All() {
			if !d.AllowedIn(scope) {
				emitScopeError(d.Pos, fmt.Sprintf("directive %q is restricted to runtime and standard-library packages and is forbidden in user packages", d.Raw))
				continue
			}

			switch d.Kind {
			case directive.KindLLGoCdecl, directive.KindLLGoStdcall:
				if fnDecl, ok := d.Target.(*ast.FuncDecl); ok {
					cc := directive.CallConvCdecl
					if d.Kind == directive.KindLLGoStdcall {
						cc = directive.CallConvStdcall
					}
					if fn := validateFuncCallConvDirective(fset, spec, d, fnDecl, cc, idx, bag); fn != nil {
						if prev, dup := funcCCs[fn]; dup && prev.cc != cc {
							bag.Add(diag.Diagnostic{
								Code:     "LLGO0201",
								Severity: diag.SeverityError,
								Span:     spanFromPos(fset, d.Pos),
								Message:  fmt.Sprintf("conflicting calling convention directives on function %q (%s vs %s)", fn.Name(), prev.cc, cc),
							})
						} else if !dup {
							funcCCs[fn] = funcCCEntry{fn: fn, cc: cc, pos: d.Pos, name: fn.Name()}
						}
					}
				} else {
					bindCallConvDirective(fset, pkgPath, spec, d, idx, callConvs, bag)
				}

			case directive.KindLLGoInternalTLS, directive.KindLLGoInternalGLS:
				bindStorageDirective(fset, d, idx, ensureObj, bag)

			case directive.KindLLGoSection:
				bindSectionDirective(fset, d, idx, ensureObj, bag)

			case directive.KindLLGoAlign:
				bindAlignDirective(fset, d, idx, ensureObj, bag)

			case directive.KindLLGoLink, directive.KindGoLinkname:
				bindLinkDirective(fset, spec, d, idx, rawPkg, ensureObj, bag)

			case directive.KindGoExport:
				if fn := bindExportDirective(fset, d, idx, ensureObj, bag); fn != nil {
					exportFromGoExport[fn] = true
				}

			case directive.KindGoWasmExport:
				bindWasmExportDirective(fset, d, idx, ensureObj, bag)

			case directive.KindGoWasmImport:
				bindWasmImportDirective(fset, d, idx, ensureObj, bag)

			case directive.KindLLGoNonBlocking:
				if fnDecl, ok := d.Target.(*ast.FuncDecl); ok {
					if fn := idx.funcObjByDecl[fnDecl]; fn != nil {
						ensureObj(fn).nonBlocking = true
					}
				}

			case directive.KindGoNoEscape:
				if fnDecl, ok := d.Target.(*ast.FuncDecl); ok {
					if fn := idx.funcObjByDecl[fnDecl]; fn != nil {
						ensureObj(fn).noEscape = true
					}
				}

			case directive.KindGoUintptrEscapes:
				if fnDecl, ok := d.Target.(*ast.FuncDecl); ok {
					if fn := idx.funcObjByDecl[fnDecl]; fn != nil {
						ensureObj(fn).uintptrEscapes = true
					}
				}

			case directive.KindLLGoInterrupt:
				bindInterruptDirective(fset, d, idx, ensureObj, bag)

			case directive.KindLLGoWeak:
				bindFlagDirective(d, idx, ensureObj, func(o *Object) { o.weak = true })

			case directive.KindLLGoVolatile:
				bindFlagDirective(d, idx, ensureObj, func(o *Object) { o.volatile = true })
			}
		}
	}

	if len(funcCCs) > 0 {
		entries := make([]funcCCEntry, 0, len(funcCCs))
		for _, e := range funcCCs {
			entries = append(entries, e)
		}
		slices.SortFunc(entries, func(a, b funcCCEntry) int {
			if a.pos < b.pos {
				return -1
			}
			if a.pos > b.pos {
				return 1
			}
			return strings.Compare(a.name, b.name)
		})
		for _, e := range entries {
			o := ensureObj(e.fn)
			if !o.hasLink || !o.link.IsExport || !o.link.IsForeign() {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0201",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, e.pos),
					Message:  fmt.Sprintf("//llgo:%s on function %q requires //export or a C/stdcall export linkname", e.cc, e.name),
				})
				continue
			}
			if e.cc == directive.CallConvStdcall {
				if exportFromGoExport[e.fn] {
					o.link.Origin = directive.LinkOriginStdcall
				} else if o.link.Origin == directive.LinkOriginC {
					bag.Add(diag.Diagnostic{
						Code:     "LLGO0201",
						Severity: diag.SeverityError,
						Span:     spanFromPos(fset, e.pos),
						Message:  fmt.Sprintf("conflicting calling convention on %q: C.* linkname cannot be combined with //llgo:stdcall", e.name),
					})
				}
			} else if e.cc == directive.CallConvCdecl && o.link.Origin == directive.LinkOriginStdcall {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0201",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, e.pos),
					Message:  fmt.Sprintf("conflicting calling convention on %q: stdcall.* linkname cannot be combined with //llgo:cdecl", e.name),
				})
			}
		}
	}
}

func validateFuncCallConvDirective(
	fset *token.FileSet,
	spec *target.Spec,
	d directive.Directive,
	fnDecl *ast.FuncDecl,
	cc directive.CallConv,
	idx *declIndex,
	bag *diag.Bag,
) *gotypes.Func {
	if fnDecl == nil || fnDecl.Recv != nil {
		return nil
	}
	fn := idx.funcObjByDecl[fnDecl]
	if fn == nil {
		return nil
	}
	if fnDecl.Type != nil && fnDecl.Type.TypeParams != nil && fnDecl.Type.TypeParams.NumFields() > 0 {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0201",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("//llgo:%s cannot be applied to generic function %q", cc, fn.Name()),
		})
		return nil
	}
	if fnDecl.Body == nil {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0201",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("//llgo:%s on function %q requires a function body", cc, fn.Name()),
		})
		return nil
	}
	if cc == directive.CallConvStdcall {
		if !spec.IsWindows() {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0201",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, d.Pos),
				Message:  fmt.Sprintf("//llgo:stdcall on %q is only supported on Windows targets (current target: %s/%s)", fn.Name(), spec.GOOS, spec.GOARCH),
			})
			return nil
		}
		if sig, ok := fn.Type().(*gotypes.Signature); ok && sig.Variadic() {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0201",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, d.Pos),
				Message:  fmt.Sprintf("//llgo:stdcall function %q cannot be variadic", fn.Name()),
			})
			return nil
		}
	}
	return fn
}

func bindSectionDirective(
	fset *token.FileSet,
	d directive.Directive,
	idx *declIndex,
	ensureObj func(gotypes.Object) *Object,
	bag *diag.Bag,
) {
	var rawObj gotypes.Object
	switch n := d.Target.(type) {
	case *ast.FuncDecl:
		if fn := idx.funcObjByDecl[n]; fn != nil {
			if n.Body == nil {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0207",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, d.Pos),
					Message:  fmt.Sprintf("//llgo:section function %q must have a body", fn.Name()),
				})
				return
			}
			rawObj = fn
		}
	case *ast.ValueSpec:
		if vars := idx.varObjBySpec[n]; len(vars) == 1 {
			rawObj = vars[0]
		}
	}
	if rawObj == nil {
		return
	}
	o := ensureObj(rawObj)
	if o.section != "" {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0204",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("duplicate //llgo:section directive on %q (%q vs %q)", rawObj.Name(), o.section, d.Section),
		})
		return
	}
	o.section = d.Section
}

func bindAlignDirective(
	fset *token.FileSet,
	d directive.Directive,
	idx *declIndex,
	ensureObj func(gotypes.Object) *Object,
	bag *diag.Bag,
) {
	vs, ok := d.Target.(*ast.ValueSpec)
	if !ok || vs == nil {
		return
	}
	vars := idx.varObjBySpec[vs]
	if len(vars) != 1 {
		return
	}
	v := vars[0]
	o := ensureObj(v)
	if o.align != 0 {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0204",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("duplicate //llgo:align directive on variable %q (%d vs %d)", v.Name(), o.align, d.Align),
		})
		return
	}
	o.align = d.Align
}

func bindInterruptDirective(
	fset *token.FileSet,
	d directive.Directive,
	idx *declIndex,
	ensureObj func(gotypes.Object) *Object,
	bag *diag.Bag,
) {
	fnDecl, ok := d.Target.(*ast.FuncDecl)
	if !ok || fnDecl == nil || fnDecl.Recv != nil {
		return
	}
	fn := idx.funcObjByDecl[fnDecl]
	if fn == nil {
		return
	}
	if fnDecl.Body == nil {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0207",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("//llgo:interrupt function %q must have a body", fn.Name()),
		})
		return
	}
	if sig, ok := fn.Type().(*gotypes.Signature); ok {
		if sig.Params().Len() != 0 || sig.Results().Len() != 0 {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0207",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, d.Pos),
				Message:  fmt.Sprintf("//llgo:interrupt function %q must have signature func() (no parameters or return values)", fn.Name()),
			})
			return
		}
	}
	ensureObj(fn).interrupt = d.Interrupt
}

func bindFlagDirective(
	d directive.Directive,
	idx *declIndex,
	ensureObj func(gotypes.Object) *Object,
	set func(*Object),
) {
	switch t := d.Target.(type) {
	case *ast.FuncDecl:
		if fn := idx.funcObjByDecl[t]; fn != nil {
			set(ensureObj(fn))
		}
	case *ast.ValueSpec:
		if vars := idx.varObjBySpec[t]; len(vars) == 1 {
			set(ensureObj(vars[0]))
		}
	}
}

func bindStorageDirective(
	fset *token.FileSet,
	d directive.Directive,
	idx *declIndex,
	ensureObj func(gotypes.Object) *Object,
	bag *diag.Bag,
) {
	sc := StorageTLS
	if d.Kind == directive.KindLLGoInternalGLS {
		sc = StorageGLS
	}
	vs, ok := d.Target.(*ast.ValueSpec)
	if !ok || vs == nil {
		return // directive.ParseFile already reported placement error.
	}
	vars := idx.varObjBySpec[vs]
	if len(vars) != 1 {
		return
	}
	v := vars[0]
	o := ensureObj(v)
	if o.storage != StorageDefault {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0204",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("conflicting or duplicate storage class directive on variable %q (%s vs %s)", v.Name(), o.storage, sc),
		})
		return
	}
	o.storage = sc
}

func bindLinkDirective(
	fset *token.FileSet,
	spec *target.Spec,
	d directive.Directive,
	idx *declIndex,
	rawPkg *gotypes.Package,
	ensureObj func(gotypes.Object) *Object,
	bag *diag.Bag,
) {
	rawObj, fnDecl, varSpec := idx.resolveLinkTarget(d, rawPkg)
	if rawObj == nil {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0205",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("link directive references undeclared local symbol %q", d.LocalName),
		})
		return
	}

	isPullOnly := d.Kind == directive.KindLLGoLink
	isExport := false

	switch o := rawObj.(type) {
	case *gotypes.Func:
		if fnDecl == nil {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0205",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, d.Pos),
				Message:  fmt.Sprintf("cannot locate declaration for linked function %q", d.LocalName),
			})
			return
		}
		if isPullOnly && fnDecl.Body == nil {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0205",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, d.Pos),
				Message:  fmt.Sprintf("//llgo:link target %q requires a placeholder function body (use //go:linkname for bodyless prototypes)", d.LocalName),
			})
			return
		}
		if d.LinkOrigin == directive.LinkOriginStdcall {
			if !spec.IsWindows() {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0205",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, d.Pos),
					Message:  fmt.Sprintf("stdcall link target %q is only supported on Windows targets (current target: %s/%s)", d.LinkTarget, spec.GOOS, spec.GOARCH),
				})
				return
			}
			if sig, ok := o.Type().(*gotypes.Signature); ok && sig.Variadic() {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0205",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, d.Pos),
					Message:  fmt.Sprintf("stdcall linked function %q cannot be variadic", d.LocalName),
				})
				return
			}
		}
		if !isPullOnly && (d.LinkOrigin == directive.LinkOriginC || d.LinkOrigin == directive.LinkOriginStdcall) && fnDecl.Body != nil {
			isExport = true
		}

	case *gotypes.Var:
		if d.LinkOrigin == directive.LinkOriginStdcall && !spec.IsWindows() {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0205",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, d.Pos),
				Message:  fmt.Sprintf("stdcall link target %q is only supported on Windows targets", d.LinkTarget),
			})
			return
		}
		if (d.LinkOrigin == directive.LinkOriginC || d.LinkOrigin == directive.LinkOriginStdcall) && varSpec != nil && len(varSpec.Values) > 0 {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0205",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, d.Pos),
				Message:  fmt.Sprintf("external C/stdcall linked variable %q cannot have a Go initializer", d.LocalName),
			})
			return
		}

	default:
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0205",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("link directive target %q must be a function, method, or package-level variable", d.LocalName),
		})
		return
	}

	obj := ensureObj(rawObj)
	if obj.hasLink {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0205",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("duplicate or conflicting link directive on %q", d.LocalName),
		})
		return
	}

	var llvmSpec *directive.LLVMIntrinsicSpec
	if d.LLVMIntrinsic != nil {
		cp := *d.LLVMIntrinsic
		cp.ImmArgIdx = slices.Clone(d.LLVMIntrinsic.ImmArgIdx)
		llvmSpec = &cp
	}

	obj.hasLink = true
	obj.link = LinkSpec{
		Origin:        d.LinkOrigin,
		TargetSym:     d.LinkTarget,
		Builtin:       d.Builtin,
		LLVMIntrinsic: llvmSpec,
		IsPullOnly:    isPullOnly,
		IsExport:      isExport,
	}
}

func bindExportDirective(
	fset *token.FileSet,
	d directive.Directive,
	idx *declIndex,
	ensureObj func(gotypes.Object) *Object,
	bag *diag.Bag,
) *gotypes.Func {
	fnDecl, ok := d.Target.(*ast.FuncDecl)
	if !ok || fnDecl == nil {
		return nil
	}
	if fnDecl.Recv != nil {
		return nil // Already reported by directive.ParseFile.
	}
	fn := idx.funcObjByDecl[fnDecl]
	if fn == nil {
		return nil
	}
	if fnDecl.Body == nil {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0206",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("//export function %q must have a function body", fn.Name()),
		})
		return nil
	}
	obj := ensureObj(fn)
	if obj.hasLink {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0206",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("conflicting linkage directive on //export function %q", fn.Name()),
		})
		return nil
	}
	obj.hasLink = true
	obj.link = LinkSpec{
		Origin:    directive.LinkOriginC,
		TargetSym: d.LinkTarget,
		IsExport:  true,
	}
	return fn
}

func bindWasmExportDirective(
	fset *token.FileSet,
	d directive.Directive,
	idx *declIndex,
	ensureObj func(gotypes.Object) *Object,
	bag *diag.Bag,
) {
	fnDecl, ok := d.Target.(*ast.FuncDecl)
	if !ok || fnDecl == nil || fnDecl.Recv != nil {
		return
	}
	fn := idx.funcObjByDecl[fnDecl]
	if fn == nil {
		return
	}
	if fnDecl.Body == nil {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0206",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("//go:wasmexport function %q must have a function body", fn.Name()),
		})
		return
	}
	obj := ensureObj(fn)
	if obj.hasLink {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0206",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("conflicting linkage directive on //go:wasmexport function %q", fn.Name()),
		})
		return
	}
	obj.hasLink = true
	obj.link = LinkSpec{
		Origin:    directive.LinkOriginGo,
		TargetSym: d.WasmName,
		IsExport:  true,
		WasmName:  d.WasmName,
	}
}

func bindWasmImportDirective(
	fset *token.FileSet,
	d directive.Directive,
	idx *declIndex,
	ensureObj func(gotypes.Object) *Object,
	bag *diag.Bag,
) {
	fnDecl, ok := d.Target.(*ast.FuncDecl)
	if !ok || fnDecl == nil || fnDecl.Recv != nil {
		return
	}
	fn := idx.funcObjByDecl[fnDecl]
	if fn == nil {
		return
	}
	if fnDecl.Body != nil {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0206",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("//go:wasmimport function %q must not have a function body", fn.Name()),
		})
		return
	}
	obj := ensureObj(fn)
	if obj.hasLink {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0206",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("conflicting linkage directive on //go:wasmimport function %q", fn.Name()),
		})
		return
	}
	obj.hasLink = true
	obj.link = LinkSpec{
		Origin:     directive.LinkOriginGo,
		TargetSym:  d.WasmName,
		IsExport:   false,
		WasmModule: d.WasmModule,
		WasmName:   d.WasmName,
	}
}

func applyCgoCallFlags(
	dirs []*directive.FileDirectives,
	rawPkg *gotypes.Package,
	idx *declIndex,
	ensureObj func(gotypes.Object) *Object,
) {
	var cgoList []*directive.CgoFlags
	for _, fd := range dirs {
		if fd != nil && fd.HasCgo() {
			if cf := fd.CgoFlags(); cf != nil {
				cgoList = append(cgoList, cf)
			}
		}
	}
	if len(cgoList) == 0 {
		return
	}

	applyForFunc := func(fn *gotypes.Func) {
		if fn == nil {
			return
		}
		// Restrict #cgo noescape / #cgo nocallback strictly to foreign C/stdcall linked
		// declarations (matched by external C symbol name) and cmd/cgo `_Cfunc_<sym>`
		// wrappers so ordinary Go functions sharing a C symbol name are never misclassified.
		var candidates []string
		o := ensureObj(fn)
		if o.hasLink && o.link.IsForeign() && o.link.TargetSym != "" {
			candidates = append(candidates, o.link.TargetSym)
		}
		if stripped, ok := strings.CutPrefix(fn.Name(), "_Cfunc_"); ok && stripped != "" {
			candidates = append(candidates, stripped)
		}
		if len(candidates) == 0 {
			return
		}
		for _, cf := range cgoList {
			for _, name := range candidates {
				if cf.IsNoEscape(name) {
					o.noEscape = true
				}
				if cf.IsNoCallback(name) {
					o.noCallback = true
				}
			}
		}
	}

	for fn := range idx.funcDeclByObj {
		applyForFunc(fn)
	}
	if rawPkg != nil && rawPkg.Scope() != nil {
		for _, name := range rawPkg.Scope().Names() {
			if fn, ok := rawPkg.Scope().Lookup(name).(*gotypes.Func); ok {
				applyForFunc(fn)
			}
		}
	}
}
