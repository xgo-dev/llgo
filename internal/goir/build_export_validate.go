package goir

import (
	"fmt"
	"go/ast"
	gotypes "go/types"
	"strings"
	"unicode"

	"github.com/xgo-dev/llgo/directive"
)

// validateDirectExports validates all //export directives processed directly
// by Stage 2 (including standalone non-cgo //export files that bypass Stage 1.5
// CGo header probing), enforcing the same LLGO0160-LLGO0165 invariants as
// internal/cgo/export.go and rejecting Go-only managed types (string, slices,
// maps, channels, interfaces, Go-ABI closures) in non-cgo //export signatures.
func (b *pkgBuilder) validateDirectExports() error {
	isCgoPkg := false
	for _, f := range b.files {
		if f == nil {
			continue
		}
		if tf := b.fset.File(f.Pos()); tf != nil && strings.HasSuffix(tf.Name(), "_llgo_cgo_gotypes.go") {
			isCgoPkg = true
			break
		}
	}

	seenExports := make(map[string]string)
	for _, fd := range b.dirs {
		if fd == nil {
			continue
		}
		for _, d := range fd.All() {
			if d.Kind != directive.KindGoExport {
				continue
			}
			fnDecl, ok := d.Target.(*ast.FuncDecl)
			if !ok || fnDecl == nil || fnDecl.Name == nil {
				return fmt.Errorf("LLGO0160: //export must be attached to a top-level Go function")
			}
			if fnDecl.Recv != nil && len(fnDecl.Recv.List) > 0 {
				return fmt.Errorf("LLGO0160: cannot //export method %s: only package-level functions may be exported", fnDecl.Name.Name)
			}
			if fnDecl.Type.TypeParams != nil && len(fnDecl.Type.TypeParams.List) > 0 {
				return fmt.Errorf("LLGO0161: cannot //export generic function %s", fnDecl.Name.Name)
			}
			if !isValidExportCIdent(d.LinkTarget) || isExportCKeyword(d.LinkTarget) {
				return fmt.Errorf("LLGO0162: invalid //export C symbol name %q", d.LinkTarget)
			}
			if !ast.IsExported(fnDecl.Name.Name) {
				return fmt.Errorf("LLGO0163: cannot //export unexported Go function %s", fnDecl.Name.Name)
			}
			if prev, dup := seenExports[d.LinkTarget]; dup {
				return fmt.Errorf("LLGO0164: duplicate //export symbol %q (previously declared on %s)", d.LinkTarget, prev)
			}
			if fnDecl.Body == nil {
				return fmt.Errorf("LLGO0165: //export function %s must have a body", fnDecl.Name.Name)
			}
			fnObj, _ := b.info.Defs[fnDecl.Name].(*gotypes.Func)
			if fnObj == nil {
				return fmt.Errorf("LLGO0160: unresolved //export function %s", fnDecl.Name.Name)
			}
			sig, _ := fnObj.Type().(*gotypes.Signature)
			if sig == nil {
				return fmt.Errorf("LLGO0160: invalid signature for //export function %s", fnDecl.Name.Name)
			}
			if sig.Variadic() {
				return fmt.Errorf("LLGO0165: //export function %s cannot have variadic parameters", fnDecl.Name.Name)
			}
			seenExports[d.LinkTarget] = fnDecl.Name.Name
			if isCgoPkg {
				// CGo packages already passed internal/cgo export validation
				// (which permits GoString / GoSlice for []byte via _cgo_export.h).
				continue
			}
			for i := range sig.Params().Len() {
				pt := sig.Params().At(i).Type()
				if err := b.checkCExportType(pt, make(map[gotypes.Type]bool)); err != nil {
					return fmt.Errorf("LLGO0165: //export function %s has unsupported parameter type %s: %w", fnDecl.Name.Name, pt, err)
				}
			}
			for i := range sig.Results().Len() {
				rt := sig.Results().At(i).Type()
				if err := b.checkCExportType(rt, make(map[gotypes.Type]bool)); err != nil {
					return fmt.Errorf("LLGO0165: //export function %s has unsupported return type %s: %w", fnDecl.Name.Name, rt, err)
				}
			}
		}
	}
	return nil
}

func (b *pkgBuilder) checkCExportType(t gotypes.Type, visiting map[gotypes.Type]bool) error {
	if t == nil {
		return fmt.Errorf("nil type")
	}
	// Resolve named/alias wrapper to check underlying type while guarding cycles
	// (e.g. recursive C struct pointer `type Node struct { Next *Node }`).
	if visiting[t] {
		return nil
	}
	visiting[t] = true
	defer delete(visiting, t)

	if b.tpkg != nil {
		if tt := b.tpkg.Type(t); tt != nil && tt.CallConv().IsNative() {
			if sig, ok := t.Underlying().(*gotypes.Signature); ok {
				for i := range sig.Params().Len() {
					if err := b.checkCExportType(sig.Params().At(i).Type(), visiting); err != nil {
						return err
					}
				}
				for i := range sig.Results().Len() {
					if err := b.checkCExportType(sig.Results().At(i).Type(), visiting); err != nil {
						return err
					}
				}
				return nil
			}
		}
	}

	switch u := t.Underlying().(type) {
	case *gotypes.Basic:
		switch u.Kind() {
		case gotypes.Bool,
			gotypes.Int, gotypes.Int8, gotypes.Int16, gotypes.Int32, gotypes.Int64,
			gotypes.Uint, gotypes.Uint8, gotypes.Uint16, gotypes.Uint32, gotypes.Uint64, gotypes.Uintptr,
			gotypes.Float32, gotypes.Float64,
			gotypes.Complex64, gotypes.Complex128,
			gotypes.UnsafePointer:
			return nil
		default:
			return fmt.Errorf("Go-only basic type %s is not C-ABI compatible", u)
		}
	case *gotypes.Pointer:
		return b.checkCExportType(u.Elem(), visiting)
	case *gotypes.Array:
		return b.checkCExportType(u.Elem(), visiting)
	case *gotypes.Struct:
		for i := range u.NumFields() {
			if err := b.checkCExportType(u.Field(i).Type(), visiting); err != nil {
				return fmt.Errorf("field %s: %w", u.Field(i).Name(), err)
			}
		}
		return nil
	case *gotypes.Slice, *gotypes.Map, *gotypes.Chan, *gotypes.Interface, *gotypes.Signature:
		return fmt.Errorf("Go-only type %s cannot be exported directly without import \"C\"", u)
	default:
		return fmt.Errorf("unsupported type %T", u)
	}
}

func isValidExportCIdent(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if r > 0x7f || (i == 0 && !unicode.IsLetter(r) && r != '_') || (i > 0 && !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_') {
			return false
		}
	}
	return true
}

func isExportCKeyword(s string) bool {
	switch s {
	case "auto", "break", "case", "char", "const", "continue", "default", "do", "double", "else",
		"enum", "extern", "float", "for", "goto", "if", "inline", "int", "long", "register",
		"restrict", "return", "short", "signed", "sizeof", "static", "struct", "switch", "typedef",
		"union", "unsigned", "void", "volatile", "while", "_Bool", "_Complex", "_Imaginary":
		return true
	}
	return false
}
