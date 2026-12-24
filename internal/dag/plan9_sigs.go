package dag

import (
	"fmt"
	"go/ast"
	gotypes "go/types"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/plan9asm"
	"github.com/xgo-dev/llgo/target"
)

// extractPlan9AsmSigs inspects Go function and method declarations in files
// (both body-less assembly stubs and Go-implemented package functions callable
// from assembly, plus //go:linkname aliases) and lowers their signatures to
// exact Go ABI0 frame slot layouts (including receiver slots, struct field
// alignment, and trailing struct/array padding) for Stage 7 Plan 9 assembly
// translation.
func extractPlan9AsmSigs(
	pkgPath string,
	files []*ast.File,
	fileDirs []*directive.FileDirectives,
	info *gotypes.Info,
	spec *target.Spec,
) map[string]plan9asm.FuncSig {
	if info == nil || len(files) == 0 {
		return nil
	}
	linkTargets := extractPlan9LinkTargets(fileDirs)
	out := make(map[string]plan9asm.FuncSig)
	for _, f := range files {
		if f == nil {
			continue
		}
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Name == nil || fd.Name.Name == "_" {
				continue
			}
			fnObj, ok := info.Defs[fd.Name].(*gotypes.Func)
			if !ok || fnObj == nil {
				continue
			}
			sig, ok := fnObj.Type().(*gotypes.Signature)
			if !ok || sig == nil {
				continue
			}
			if sig.TypeParams().Len() > 0 || sig.RecvTypeParams().Len() > 0 {
				continue
			}
			if fd.Body != nil {
				if fd.Name.Name == "init" && sig.Recv() == nil {
					continue
				}
				if sigSlotCountExceeds(sig, spec, 64) {
					continue
				}
			}
			fsig := goSigToPlan9AsmSig(sig, spec)
			for _, sym := range plan9AsmSymKeys(pkgPath, fnObj, sig) {
				out[sym] = fsig
			}
			if sig.Recv() == nil {
				for _, target := range linkTargets[fd.Name.Name] {
					out[target] = fsig
				}
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func extractPlan9LinkTargets(fileDirs []*directive.FileDirectives) map[string][]string {
	var out map[string][]string
	for _, fd := range fileDirs {
		if fd == nil {
			continue
		}
		for _, d := range fd.All() {
			if d.Kind != directive.KindGoLinkname || d.LocalName == "" || d.LinkTarget == "" {
				continue
			}
			if out == nil {
				out = make(map[string][]string)
			}
			out[d.LocalName] = append(out[d.LocalName], d.LinkTarget)
		}
	}
	return out
}

func sigSlotCountExceeds(sig *gotypes.Signature, spec *target.Spec, limit int) bool {
	wordSize, maxAlign := plan9TargetWidths(spec)
	var total int64
	checkTuple := func(t *gotypes.Tuple) bool {
		if t == nil {
			return false
		}
		for i := range t.Len() {
			sz, _ := abiLayout(t.At(i).Type(), wordSize, maxAlign)
			if sz > int64(limit)*wordSize {
				return true
			}
			total += max(sz, 1)
			if total > int64(limit)*wordSize {
				return true
			}
		}
		return false
	}
	if recv := sig.Recv(); recv != nil {
		if sz, _ := abiLayout(recv.Type(), wordSize, maxAlign); sz > int64(limit)*wordSize {
			return true
		}
	}
	return checkTuple(sig.Params()) || checkTuple(sig.Results())
}

func plan9AsmSymKeys(pkgPath string, fnObj *gotypes.Func, sig *gotypes.Signature) []string {
	name := fnObj.Name()
	if sig.Recv() == nil {
		if pkgPath == "" {
			return []string{name}
		}
		return []string{pkgPath + "." + name}
	}

	recvType := gotypes.Unalias(sig.Recv().Type())
	isPtr := false
	if ptr, ok := recvType.(*gotypes.Pointer); ok {
		isPtr = true
		recvType = gotypes.Unalias(ptr.Elem())
	}
	typeName := ""
	if named, ok := recvType.(*gotypes.Named); ok && named.Obj() != nil {
		typeName = named.Obj().Name()
	} else {
		typeName = strings.TrimSpace(recvType.String())
	}
	if typeName == "" {
		return nil
	}

	var keys []string
	if isPtr {
		if pkgPath != "" {
			keys = append(keys,
				"(*"+pkgPath+"."+typeName+")."+name,
				pkgPath+".(*"+typeName+")."+name,
			)
		}
		keys = append(keys, "(*"+typeName+")."+name)
	} else {
		if pkgPath != "" {
			keys = append(keys,
				"("+pkgPath+"."+typeName+")."+name,
				pkgPath+"."+typeName+"."+name,
			)
		}
		keys = append(keys, typeName+"."+name, "("+typeName+")."+name)
	}
	return keys
}

func plan9TargetWidths(spec *target.Spec) (wordSize, maxAlign int64) {
	wordSize, maxAlign = 8, 8
	if spec != nil {
		if ws := spec.WordSize(); ws > 0 {
			wordSize = ws
		}
		if ia := spec.Info().I64Align; ia > 0 {
			maxAlign = ia
		} else {
			maxAlign = wordSize
		}
	}
	return wordSize, maxAlign
}

func alignUp64(off, align int64) int64 {
	if align <= 1 {
		return off
	}
	rem := off % align
	if rem == 0 {
		return off
	}
	return off + (align - rem)
}

// abiLayout computes exact Go gc-ABI (size, align) including trailing struct
// padding and trailing zero-sized field padding (which go/types.StdSizes omits).
func abiLayout(t gotypes.Type, wordSize, maxAlign int64) (size, align int64) {
	u := gotypes.Unalias(t).Underlying()
	switch x := u.(type) {
	case *gotypes.Basic:
		switch x.Kind() {
		case gotypes.Bool, gotypes.Int8, gotypes.Uint8:
			return 1, 1
		case gotypes.Int16, gotypes.Uint16:
			return 2, min(2, maxAlign)
		case gotypes.Int32, gotypes.Uint32, gotypes.Float32:
			return 4, min(4, maxAlign)
		case gotypes.Int64, gotypes.Uint64, gotypes.Float64:
			return 8, min(8, maxAlign)
		case gotypes.Complex64:
			return 8, min(4, maxAlign)
		case gotypes.Complex128:
			return 16, min(8, maxAlign)
		case gotypes.Int, gotypes.Uint, gotypes.Uintptr, gotypes.UnsafePointer:
			return wordSize, min(wordSize, maxAlign)
		case gotypes.String:
			return 2 * wordSize, min(wordSize, maxAlign)
		default:
			return wordSize, min(wordSize, maxAlign)
		}
	case *gotypes.Pointer, *gotypes.Map, *gotypes.Chan, *gotypes.Signature:
		return wordSize, min(wordSize, maxAlign)
	case *gotypes.Slice:
		return 3 * wordSize, min(wordSize, maxAlign)
	case *gotypes.Interface:
		return 2 * wordSize, min(wordSize, maxAlign)
	case *gotypes.Array:
		elemSz, elemAl := abiLayout(x.Elem(), wordSize, maxAlign)
		return x.Len() * elemSz, max(elemAl, 1)
	case *gotypes.Struct:
		n := x.NumFields()
		if n == 0 {
			return 0, 1
		}
		var off int64
		var maxA int64 = 1
		var lastSz int64
		for i := range n {
			fsz, fal := abiLayout(x.Field(i).Type(), wordSize, maxAlign)
			off = alignUp64(off, fal)
			off += fsz
			maxA = max(maxA, fal)
			lastSz = fsz
		}
		// Go ABI pads a trailing zero-sized field inside a non-empty struct so
		// its address remains strictly inside the struct allocation.
		if off > 0 && lastSz == 0 {
			off++
		}
		return alignUp64(off, maxA), maxA
	default:
		return wordSize, min(wordSize, maxAlign)
	}
}

func goSigToPlan9AsmSig(sig *gotypes.Signature, spec *target.Spec) plan9asm.FuncSig {
	wordSize, maxAlign := plan9TargetWidths(spec)
	var fsig plan9asm.FuncSig
	var off int64

	appendItem := func(dst *[]plan9asm.Slot, name string, t gotypes.Type) {
		sz, al := abiLayout(t, wordSize, maxAlign)
		off = alignUp64(off, al)
		appendFlattenedTypeSlots(dst, name, t, off, wordSize, maxAlign)
		off += sz
	}

	if recv := sig.Recv(); recv != nil {
		rName := recv.Name()
		if rName == "" {
			rName = "recv"
		}
		appendItem(&fsig.Params, rName, recv.Type())
	}
	if params := sig.Params(); params != nil {
		for i := range params.Len() {
			v := params.At(i)
			pName := v.Name()
			if pName == "" {
				pName = fmt.Sprintf("arg%d", i)
			}
			appendItem(&fsig.Params, pName, v.Type())
		}
	}

	// Go ABI0 aligns the start of the results area to the Go pointer/word boundary
	// after the full aligned size (including trailing struct padding) of all params.
	off = alignUp64(off, wordSize)
	if results := sig.Results(); results != nil {
		for i := range results.Len() {
			v := results.At(i)
			rName := v.Name()
			if rName == "" {
				rName = fmt.Sprintf("ret%d", i)
			}
			appendItem(&fsig.Results, rName, v.Type())
		}
	}
	return fsig
}

func appendFlattenedTypeSlots(
	dst *[]plan9asm.Slot,
	name string,
	t gotypes.Type,
	baseOff int64,
	wordSize, maxAlign int64,
) {
	wordKind := plan9asm.SlotI64
	if wordSize == 4 {
		wordKind = plan9asm.SlotI32
	}
	add := func(slotName string, kind plan9asm.SlotKind, off int64) {
		*dst = append(*dst, plan9asm.Slot{
			Name:      slotName,
			Kind:      kind,
			Offset:    off,
			HasOffset: true,
		})
	}

	u := gotypes.Unalias(t).Underlying()
	switch x := u.(type) {
	case *gotypes.Basic:
		switch x.Kind() {
		case gotypes.Bool, gotypes.Int8, gotypes.Uint8:
			add(name, plan9asm.SlotI8, baseOff)
		case gotypes.Int16, gotypes.Uint16:
			add(name, plan9asm.SlotI16, baseOff)
		case gotypes.Int32, gotypes.Uint32:
			add(name, plan9asm.SlotI32, baseOff)
		case gotypes.Int64, gotypes.Uint64:
			add(name, plan9asm.SlotI64, baseOff)
		case gotypes.Int, gotypes.Uint:
			add(name, wordKind, baseOff)
		case gotypes.Uintptr:
			add(name, plan9asm.SlotUintptr, baseOff)
		case gotypes.Float32:
			add(name, plan9asm.SlotF32, baseOff)
		case gotypes.Float64:
			add(name, plan9asm.SlotF64, baseOff)
		case gotypes.Complex64:
			add(name+"_re", plan9asm.SlotF32, baseOff)
			add(name+"_im", plan9asm.SlotF32, baseOff+4)
		case gotypes.Complex128:
			add(name+"_re", plan9asm.SlotF64, baseOff)
			add(name+"_im", plan9asm.SlotF64, baseOff+8)
		case gotypes.String:
			add(name+"_base", plan9asm.SlotPtr, baseOff)
			add(name+"_len", wordKind, baseOff+wordSize)
		case gotypes.UnsafePointer:
			add(name, plan9asm.SlotPtr, baseOff)
		default:
			add(name, wordKind, baseOff)
		}
	case *gotypes.Pointer, *gotypes.Map, *gotypes.Chan, *gotypes.Signature:
		add(name, plan9asm.SlotPtr, baseOff)
	case *gotypes.Slice:
		add(name+"_base", plan9asm.SlotPtr, baseOff)
		add(name+"_len", wordKind, baseOff+wordSize)
		add(name+"_cap", wordKind, baseOff+2*wordSize)
	case *gotypes.Interface:
		add(name+"_tab", plan9asm.SlotPtr, baseOff)
		add(name+"_data", plan9asm.SlotPtr, baseOff+wordSize)
	case *gotypes.Struct:
		var fieldOff int64
		for i := range x.NumFields() {
			f := x.Field(i)
			fsz, fal := abiLayout(f.Type(), wordSize, maxAlign)
			fieldOff = alignUp64(fieldOff, fal)
			appendFlattenedTypeSlots(dst, name+"_"+f.Name(), f.Type(), baseOff+fieldOff, wordSize, maxAlign)
			fieldOff += fsz
		}
	case *gotypes.Array:
		n := x.Len()
		if n <= 0 {
			return
		}
		elemSz, _ := abiLayout(x.Elem(), wordSize, maxAlign)
		for i := range n {
			appendFlattenedTypeSlots(dst, fmt.Sprintf("%s_%d", name, i), x.Elem(), baseOff+i*elemSz, wordSize, maxAlign)
		}
	default:
		add(name, wordKind, baseOff)
	}
}
