package reflectdata

import (
	"encoding/binary"
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

// isMachOX86 reports whether spec targets x86/x86_64 Mach-O (e.g. darwin/amd64,
// ios/amd64), where X86_64_RELOC_SUBTRACTOR / GENERIC_RELOC_SECTDIFF forbid
// undefined/external symbols in subtraction expressions.
func isMachOX86(spec *target.Spec) bool {
	if spec == nil {
		return false
	}
	triple := strings.ToLower(strings.TrimSpace(spec.Triple))
	isMachO := spec.IsDarwin() || spec.Caps().Has(target.CapMachO) ||
		spec.GOOS == "darwin" || spec.GOOS == "ios" ||
		strings.Contains(triple, "apple-darwin") ||
		strings.Contains(triple, "apple-macosx") ||
		strings.Contains(triple, "apple-ios")
	if !isMachO {
		return false
	}
	return spec.GOARCH == "amd64" || spec.GOARCH == "386" ||
		strings.HasPrefix(triple, "x86_64") ||
		strings.HasPrefix(triple, "i386") ||
		strings.HasPrefix(triple, "i686")
}

// useRel32RTTI reports whether this build can encode TypeOff, TextOff,
// Imethod.Typ, PtrToThis, and $typelinks using direct 4-byte base-relative
// signed offsets (RelocBaseRel32 / RelocBaseRel32Func) in read-only sections
// instead of pointer-sized indirect pointer slots.
//
// Gated on HideInternalSymbols (executable/archive builds where RTTI and Go
// method symbols are hidden so ELF PIC linkers accept PREL32 without dynamic
// relocations), non-Wasm/non-embedded 32/64-bit targets (Wasm separates linear
// memory from function table indices; 16-bit AVR is Harvard), and excluding
// Mach-O x86/x86_64 (whose subtractor relocations cannot reference external
// cross-object symbols).
func (e *emitter) useRel32RTTI() bool {
	return e.opts.HideInternalSymbols &&
		e.addrSize >= 4 &&
		e.opts.Target != nil &&
		!e.opts.Target.IsWasm() &&
		!e.opts.Target.IsBareMetal() &&
		!e.opts.Target.IsEmbedded() &&
		!isMachOX86(e.opts.Target)
}

type typeDescBuilder struct {
	e        *emitter
	buf      []byte
	relocs   []lir.Reloc
	ptrSlots map[string]int32
	nameOffs map[string]int32
}

func newTypeDescBuilder(e *emitter, fixedSize int64) *typeDescBuilder {
	return &typeDescBuilder{
		e:        e,
		buf:      make([]byte, fixedSize),
		ptrSlots: make(map[string]int32),
		nameOffs: make(map[string]int32),
	}
}

func (b *typeDescBuilder) putPtr(off int64, sym string) {
	if sym == "" {
		return
	}
	b.relocs = append(b.relocs, lir.Reloc{Offset: off, Sym: sym, Kind: lir.RelocAbsPtr})
}

func (b *typeDescBuilder) putPtrWithAddend(off int64, sym string, addend int64) {
	if sym == "" {
		return
	}
	b.relocs = append(b.relocs, lir.Reloc{Offset: off, Sym: sym, Addend: addend, Kind: lir.RelocAbsPtr})
}

func (b *typeDescBuilder) putBaseRel32(off int64, sym string) {
	if sym == "" {
		return
	}
	b.relocs = append(b.relocs, lir.Reloc{Offset: off, Sym: sym, Kind: lir.RelocBaseRel32})
}

func (b *typeDescBuilder) putBaseRel32Func(off int64, sym string) {
	if sym == "" {
		return
	}
	b.relocs = append(b.relocs, lir.Reloc{Offset: off, Sym: sym, Kind: lir.RelocBaseRel32Func})
}

func (b *typeDescBuilder) addIndirOff(sym string) int32 {
	return b.addIndirOffKind(sym, lir.RelocAbsPtr)
}

func (b *typeDescBuilder) addIndirFuncOff(sym string) int32 {
	return b.addIndirOffKind(sym, lir.RelocAbsFuncPtr)
}

func (b *typeDescBuilder) addIndirOffKind(sym string, kind uint8) int32 {
	if sym == "" {
		return 0
	}
	if off, ok := b.ptrSlots[sym]; ok {
		return off
	}
	ws := b.e.wordSize
	aligned := alignUp(int64(len(b.buf)), ws)
	if aligned > int64(len(b.buf)) {
		b.buf = append(b.buf, make([]byte, aligned-int64(len(b.buf)))...)
	}
	slotOff := int64(len(b.buf))
	b.buf = append(b.buf, make([]byte, ws)...)
	b.relocs = append(b.relocs, lir.Reloc{Offset: slotOff, Sym: sym, Kind: kind})
	off := reflectOffIndirTag | int32(slotOff)
	b.ptrSlots[sym] = off
	return off
}

func (b *typeDescBuilder) addNameOff(name, tag string, exported, embedded bool) int32 {
	return b.addNameOffWithPkg(name, tag, "", exported, embedded)
}

func (b *typeDescBuilder) addNameOffWithPkg(name, tag, pkgPath string, exported, embedded bool) int32 {
	raw := encodeABINameWithPkg(name, tag, pkgPath, exported, embedded)
	key := string(raw)
	if off, ok := b.nameOffs[key]; ok {
		return off
	}
	off := int32(len(b.buf))
	b.buf = append(b.buf, raw...)
	b.nameOffs[key] = off
	return off
}

// writeNameOff populates an abi.NameOff field at off using a direct 4-byte
// base-rel32 offset to a deduplicated LinkOnceODR rtti.name.* global when
// Rel32 RTTI is enabled, or embeds the abi.Name payload inline otherwise.
func (b *typeDescBuilder) writeNameOff(off int64, name, tag, pkgPath string, exported, embedded bool) {
	if b.e.useRel32RTTI() {
		nameSym := b.e.emitABINameGlobalWithPkg(name, tag, pkgPath, exported, embedded)
		b.putBaseRel32(off, nameSym)
		return
	}
	nameOff := b.addNameOffWithPkg(name, tag, pkgPath, exported, embedded)
	binary.LittleEndian.PutUint32(b.buf[off:off+4], uint32(nameOff))
}

func (b *typeDescBuilder) writeABITypeHeader(
	size, ptrData int64,
	hash uint32,
	tflag, align, fieldAlign, kind uint8,
	eqValSym, gcDataSym, strName string,
	strExported bool,
) {
	ws := b.e.wordSize
	if b.e.useRel32RTTI() && strName != "" && !strings.HasPrefix(strName, "*") {
		tflag |= tflagExtraStar
		strName = "*" + strName
	}
	b.e.putWord(b.buf[0:ws], uint64(size))
	b.e.putWord(b.buf[ws:2*ws], uint64(ptrData))
	binary.LittleEndian.PutUint32(b.buf[2*ws:2*ws+4], hash)
	b.buf[2*ws+4] = tflag
	b.buf[2*ws+5] = align
	b.buf[2*ws+6] = fieldAlign
	b.buf[2*ws+7] = kind
	b.putPtr(2*ws+8, eqValSym)
	b.putPtr(3*ws+8, gcDataSym)
	if strName != "" {
		b.writeNameOff(4*ws+8, strName, "", "", strExported, false)
	}
}

// writePtrToThis populates abi.Type.PtrToThis using a direct 4-byte base-rel32
// offset when supported, or appends an indirect pointer slot AFTER all
// kind-specific embedded payloads so LinkOnceODR cross-package deduplication
// never shifts offsets referenced by separate $imethods globals.
func (b *typeDescBuilder) writePtrToThis(ptrToThisSym string) {
	if ptrToThisSym == "" {
		return
	}
	ws := b.e.wordSize
	if b.e.useRel32RTTI() {
		b.putBaseRel32(4*ws+12, ptrToThisSym)
		return
	}
	ptrOff := b.addIndirOff(ptrToThisSym)
	binary.LittleEndian.PutUint32(b.buf[4*ws+12:4*ws+16], uint32(ptrOff))
}

func (b *typeDescBuilder) finish(sym string, vis lir.Visibility) {
	b.finishWithLinkage(sym, lir.LinkOnceODR, vis)
}

func (b *typeDescBuilder) finishWithLinkage(sym string, linkage lir.Linkage, vis lir.Visibility) {
	ws := b.e.wordSize
	if aligned := alignUp(int64(len(b.buf)), ws); aligned > int64(len(b.buf)) {
		b.buf = append(b.buf, make([]byte, aligned-int64(len(b.buf)))...)
	}
	b.e.addGlobalIfNew(lir.Global{
		Sym:     sym,
		TypeID:  b.e.cgu.AddArrayType(b.e.i8T, int64(len(b.buf))),
		Linkage: linkage,
		Vis:     vis,
		Const:   true,
		Align:   int32(ws),
		Data:    b.buf,
		Relocs:  b.relocs,
	})
}

func (e *emitter) emitStructFields(typeSym string, t goir.Type) string {
	n := t.NumFields()
	if n == 0 {
		return ""
	}
	fieldsSym := typeSym + "$fields"
	if e.seenGlobals[fieldsSym] {
		return fieldsSym
	}
	ws := e.wordSize
	data := make([]byte, int64(n)*e.fieldEntrySz)
	relocs := make([]lir.Reloc, 0, n*2)
	for i := range n {
		f, base := t.Field(i), int64(i)*e.fieldEntrySz
		nameSym := e.emitABINameGlobal(
			fmt.Sprintf("%s$f%d", typeSym, i),
			f.Name, f.Tag, isExportedName(f.Name), f.Embedded,
		)
		ft := t.FieldType(i)
		e.enqueueType(ft)
		relocs = append(relocs,
			lir.Reloc{Offset: base, Sym: nameSym, Kind: lir.RelocAbsPtr},
			lir.Reloc{Offset: base + ws, Sym: e.typeSym(ft), Kind: lir.RelocAbsPtr},
		)
		e.putWord(data[base+2*ws:base+3*ws], uint64(f.Offset))
	}
	e.addGlobalIfNew(lir.Global{
		Sym: fieldsSym, TypeID: e.cgu.AddArrayType(e.fieldEntryT, int64(n)),
		Linkage: lir.LinkOnceODR, Vis: lir.VisHidden, Const: true, Align: int32(ws), Data: data, Relocs: relocs,
	})
	return fieldsSym
}

// writeInlineInterfaceMethods populates [N]abi.Imethod directly inside the
// owning InterfaceType descriptor at imethodsOff using 4-byte base-rel32
// offsets for each method signature, eliminating separate $imethods globals
// and pointer-sized indirect slots.
func (e *emitter) writeInlineInterfaceMethods(t goir.Type, b *typeDescBuilder, imethodsOff int64) {
	n := t.NumMethods()
	ifacePkg := interfacePkgPath(t)
	for i := range n {
		m := t.Method(i)
		base := imethodsOff + int64(i)*e.imethodSz
		exported := isExportedName(m.Name)
		var namePkg string
		if !exported && m.PkgPath != "" && m.PkgPath != ifacePkg {
			namePkg = m.PkgPath
		}
		b.writeNameOff(base, m.Name, "", namePkg, exported, false)
		sigT := t.MethodSig(i)
		e.enqueueType(sigT)
		b.putBaseRel32(base+4, e.typeSym(sigT))
	}
}

func (e *emitter) emitInterfaceMethods(typeSym string, t goir.Type, b *typeDescBuilder) string {
	n := t.NumMethods()
	if n == 0 {
		return ""
	}
	imSym := typeSym + "$imethods"
	if e.seenGlobals[imSym] {
		return imSym
	}
	ifacePkg := interfacePkgPath(t)
	data := make([]byte, int64(n)*e.imethodSz)
	for i := range n {
		base := int64(i) * e.imethodSz
		sigT := t.MethodSig(i)
		e.enqueueType(sigT)
		typOff := b.addIndirOff(e.typeSym(sigT))
		binary.LittleEndian.PutUint32(data[base+4:base+8], uint32(typOff))
	}
	for i := range n {
		m := t.Method(i)
		base := int64(i) * e.imethodSz
		exported := isExportedName(m.Name)
		var namePkg string
		if !exported && m.PkgPath != "" && m.PkgPath != ifacePkg {
			namePkg = m.PkgPath
		}
		nameOff := b.addNameOffWithPkg(m.Name, "", namePkg, exported, false)
		binary.LittleEndian.PutUint32(data[base:base+4], uint32(nameOff))
	}
	e.addGlobalIfNew(lir.Global{
		Sym: imSym, TypeID: e.cgu.AddArrayType(e.imethodT, int64(n)),
		Linkage: lir.LinkOnceODR, Vis: lir.VisHidden, Const: true, Align: 4, Data: data,
	})
	return imSym
}
