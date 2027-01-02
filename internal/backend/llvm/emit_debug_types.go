package llvm

import (
	"fmt"
	stdpath "path"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/debugabi"
	"github.com/xgo-dev/llgo/internal/lir"
)

type dbgLocKey struct {
	line      uint32
	col       uint32
	scope     int
	inlinedAt int
}

type debugState struct {
	info            *lir.DebugInfo
	cuID            int
	defaultFileID   int
	fileMD          map[uint32]int
	pathFileMD      map[string]int
	debugTypeMD     map[lir.DebugTypeID]int
	physTypeMD      map[lir.TypeID]int
	voidPtrMD       int
	subprogramBySym map[string]*lir.DebugSubprogram
	globalBySym     map[string]*lir.DebugGlobal
	globalExprMD    []int
	inlSubprogramMD map[string]int
	fileScopeMD     map[uint64]int
	locCache        map[dbgLocKey]int
	mdNodes         []string
	usedDeclare     bool
	usedValue       bool
}

func (e *emitter) initDebugState() {
	if (!e.opts.DebugInfo && !e.lineTableOnly) || e.cgu.Debug == nil {
		return
	}
	d := e.cgu.Debug
	ds := &debugState{
		info:            d,
		fileMD:          make(map[uint32]int, len(d.Files)+2),
		pathFileMD:      make(map[string]int, len(d.Files)+2),
		debugTypeMD:     make(map[lir.DebugTypeID]int, len(d.Types)+8),
		physTypeMD:      make(map[lir.TypeID]int, 16),
		subprogramBySym: make(map[string]*lir.DebugSubprogram, len(d.Subprograms)),
		globalBySym:     make(map[string]*lir.DebugGlobal, len(d.Globals)),
		inlSubprogramMD: make(map[string]int),
		locCache:        make(map[dbgLocKey]int, 64),
	}
	for i := range d.Subprograms {
		sp := &d.Subprograms[i]
		ds.subprogramBySym[sp.Sym] = sp
	}
	if !e.lineTableOnly {
		for i := range d.Globals {
			dg := &d.Globals[i]
			ds.globalBySym[dg.Sym] = dg
		}
	}

	// Reserve !0 for DICompileUnit and !1 for the primary DIFile.
	ds.cuID = ds.allocMD()
	primaryPath := d.UnitName
	if len(d.Files) > 0 && d.Files[0] != "" {
		primaryPath = d.Files[0]
	}
	if primaryPath == "" {
		primaryPath = "llgo.go"
	}
	ds.defaultFileID = ds.internFilePath(primaryPath)
	for i, path := range d.Files {
		ds.fileMD[uint32(i+1)] = ds.internFilePath(path)
	}

	producer := d.Producer
	if producer == "" {
		producer = "LLGo"
	}
	isOpt := e.opts.OptLevel != backend.OptO0
	emissionKind := "FullDebug"
	if e.lineTableOnly {
		emissionKind = "LineTablesOnly"
	}
	// Use DW_LANG_C so stock LLDB/GDB expression evaluators (which lack a
	// native Go language plugin) inspect structs and evaluate field mutations.
	// Emit nameTableKind: None so ELF/Mach-O objects omit redundant .debug_names
	// accelerator tables (matching Go and standard Linux clang defaults).
	ds.mdNodes[ds.cuID] = fmt.Sprintf(
		`distinct !DICompileUnit(language: DW_LANG_C, file: !%d, producer: "%s", isOptimized: %t, runtimeVersion: 0, emissionKind: %s, nameTableKind: None)`,
		ds.defaultFileID, escapeLLVMString(producer), isOpt, emissionKind,
	)
	e.dbg = ds
}

func (ds *debugState) allocMD() int {
	id := len(ds.mdNodes)
	ds.mdNodes = append(ds.mdNodes, "")
	return id
}

func (ds *debugState) addMD(body string) int {
	id := len(ds.mdNodes)
	ds.mdNodes = append(ds.mdNodes, body)
	return id
}

func splitDIFilePath(p string) (dir, base string) {
	if p == "??" {
		return "", "??"
	}
	norm := stdpath.Clean(strings.ReplaceAll(p, "\\", "/"))
	if norm == "" || norm == "." {
		return ".", p
	}
	if norm == "??" {
		return "", "??"
	}
	dir = stdpath.Dir(norm)
	base = stdpath.Base(norm)
	if base == "" || base == "." || base == "/" {
		return ".", norm
	}
	if len(dir) == 2 && dir[1] == ':' {
		dir += "/"
	}
	return dir, base
}

func (ds *debugState) internFilePath(path string) int {
	if path == "" {
		return ds.defaultFileID
	}
	norm := stdpath.Clean(strings.ReplaceAll(path, "\\", "/"))
	if id, ok := ds.pathFileMD[norm]; ok {
		return id
	}
	dir, base := splitDIFilePath(norm)
	id := ds.addMD(fmt.Sprintf(
		`!DIFile(filename: "%s", directory: "%s")`,
		escapeLLVMString(base), escapeLLVMString(dir),
	))
	ds.pathFileMD[norm] = id
	return id
}

func (ds *debugState) mdFileForIdx(fileIdx uint32) int {
	if fileIdx == 0 {
		return ds.defaultFileID
	}
	if id, ok := ds.fileMD[fileIdx]; ok {
		return id
	}
	return ds.defaultFileID
}

func (ds *debugState) internLoc(line, col uint32, scope, inlinedAt int) int {
	key := dbgLocKey{line: line, col: col, scope: scope, inlinedAt: inlinedAt}
	if id, ok := ds.locCache[key]; ok {
		return id
	}
	var body string
	if inlinedAt >= 0 {
		body = fmt.Sprintf("!DILocation(line: %d, column: %d, scope: !%d, inlinedAt: !%d)", line, col, scope, inlinedAt)
	} else if col > 0 {
		body = fmt.Sprintf("!DILocation(line: %d, column: %d, scope: !%d)", line, col, scope)
	} else {
		body = fmt.Sprintf("!DILocation(line: %d, scope: !%d)", line, scope)
	}
	id := ds.addMD(body)
	ds.locCache[key] = id
	return id
}

// internFileScope wraps scope in a !DILexicalBlockFile when fileIdx refers to a
// different DIFile than baseFileID (such as //line directives mid-function).
func (ds *debugState) internFileScope(scope int, fileIdx uint32, baseFileID int) int {
	if fileIdx == 0 {
		return scope
	}
	fid := ds.mdFileForIdx(fileIdx)
	if fid == baseFileID {
		return scope
	}
	if ds.fileScopeMD == nil {
		ds.fileScopeMD = make(map[uint64]int, 8)
	}
	key := (uint64(uint32(scope)) << 32) | uint64(uint32(fid))
	if id, ok := ds.fileScopeMD[key]; ok {
		return id
	}
	id := ds.addMD(fmt.Sprintf("!DILexicalBlockFile(scope: !%d, file: !%d, discriminator: 0)", scope, fid))
	ds.fileScopeMD[key] = id
	return id
}

func (ds *debugState) internInlinedSubprogram(sym string, loc lir.SrcLoc) int {
	fileID := ds.mdFileForIdx(loc.FileIdx)
	key := fmt.Sprintf("%s\x00%d\x00%d", sym, fileID, loc.Line)
	if id, ok := ds.inlSubprogramMD[key]; ok {
		return id
	}
	subType := ds.addMD("!DISubroutineType(types: !{null})")
	spFlags := "DISPFlagDefinition | DISPFlagOptimized"
	id := ds.addMD(fmt.Sprintf(
		`distinct !DISubprogram(name: "%s", linkageName: "%s", scope: !%d, file: !%d, line: %d, type: !%d, scopeLine: %d, spFlags: %s, unit: !%d)`,
		escapeLLVMString(sym), escapeLLVMString(sym), fileID, fileID, loc.Line, subType, loc.Line, spFlags, ds.cuID,
	))
	ds.inlSubprogramMD[key] = id
	return id
}

func (e *emitter) mdVoidPtrType() int {
	ds := e.dbg
	if ds.voidPtrMD > 0 {
		return ds.voidPtrMD
	}
	ds.voidPtrMD = ds.addMD(fmt.Sprintf(
		"!DIDerivedType(tag: DW_TAG_pointer_type, baseType: null, size: %d)",
		e.rt.addrSize*8,
	))
	return ds.voidPtrMD
}

func dwarfEncodingName(enc lir.DebugEncoding) string {
	switch enc {
	case lir.DWATEAddress:
		return "DW_ATE_address"
	case lir.DWATEBoolean:
		return "DW_ATE_boolean"
	case lir.DWATEComplexFloat:
		return "DW_ATE_complex_float"
	case lir.DWATEFloat:
		return "DW_ATE_float"
	case lir.DWATESigned:
		return "DW_ATE_signed"
	case lir.DWATEUnsigned:
		return "DW_ATE_unsigned"
	default:
		return "DW_ATE_unsigned"
	}
}

func (e *emitter) mdTypeForDebugType(dtID lir.DebugTypeID) int {
	ds := e.dbg
	if dtID == 0 || int(dtID) > len(ds.info.Types) {
		return 0
	}
	if id, ok := ds.debugTypeMD[dtID]; ok {
		return id
	}
	dt := ds.info.Types[dtID-1]
	sizeBits := max(dt.SizeBytes, 0) * 8

	switch dt.Kind {
	case lir.DebugTypeBasic:
		name := dt.Name
		if name == "" {
			name = "int"
		}
		id := ds.addMD(fmt.Sprintf(
			`!DIBasicType(name: "%s", size: %d, encoding: %s)`,
			escapeLLVMString(name), sizeBits, dwarfEncodingName(dt.Encoding),
		))
		ds.debugTypeMD[dtID] = id
		return id

	case lir.DebugTypePointer:
		if dt.Elem == 0 && dt.Name == "" {
			id := e.mdVoidPtrType()
			ds.debugTypeMD[dtID] = id
			return id
		}
		id := ds.allocMD()
		ds.debugTypeMD[dtID] = id
		elemMD := e.mdTypeForDebugType(dt.Elem)
		baseStr := "null"
		if elemMD > 0 {
			baseStr = fmt.Sprintf("!%d", elemMD)
		}
		ptrBits := sizeBits
		if ptrBits == 0 {
			ptrBits = e.rt.addrSize * 8
		}
		namePart := ""
		if dt.Name != "" {
			namePart = fmt.Sprintf(`name: "%s", `, escapeLLVMString(dt.Name))
		}
		ds.mdNodes[id] = fmt.Sprintf(
			"!DIDerivedType(tag: DW_TAG_pointer_type, %sbaseType: %s, size: %d)",
			namePart, baseStr, ptrBits,
		)
		return id

	case lir.DebugTypeTypedef:
		id := ds.allocMD()
		ds.debugTypeMD[dtID] = id
		elemMD := e.mdTypeForDebugType(dt.Elem)
		baseStr := "null"
		if elemMD > 0 {
			baseStr = fmt.Sprintf("!%d", elemMD)
		}
		ds.mdNodes[id] = fmt.Sprintf(
			`!DIDerivedType(tag: DW_TAG_typedef, name: "%s", file: !%d, baseType: %s)`,
			escapeLLVMString(dt.Name), ds.defaultFileID, baseStr,
		)
		return id

	case lir.DebugTypeArray:
		id := ds.allocMD()
		ds.debugTypeMD[dtID] = id
		elemMD := e.mdTypeForDebugType(dt.Elem)
		if elemMD == 0 {
			elemMD = ds.addMD(`!DIBasicType(name: "uint8", size: 8, encoding: DW_ATE_unsigned)`)
		}
		subrange := ds.addMD(fmt.Sprintf("!DISubrange(count: %d)", dt.Count))
		elems := ds.addMD(fmt.Sprintf("!{!%d}", subrange))
		ds.mdNodes[id] = fmt.Sprintf(
			"!DICompositeType(tag: DW_TAG_array_type, baseType: !%d, size: %d, elements: !%d)",
			elemMD, sizeBits, elems,
		)
		return id

	case lir.DebugTypeStruct:
		id := ds.allocMD()
		ds.debugTypeMD[dtID] = id
		memberIDs := make([]string, 0, len(dt.Fields))
		for fi, fld := range dt.Fields {
			fMD := e.mdTypeForDebugType(fld.Type)
			if fMD == 0 {
				fMD = e.mdVoidPtrType()
			}
			var fSizeBits int64
			if fld.Type > 0 && int(fld.Type) <= len(ds.info.Types) {
				fSizeBits = max(ds.info.Types[fld.Type-1].SizeBytes, 0) * 8
			}
			fname := fld.Name
			if fname == "" {
				fname = fmt.Sprintf("f%d", fi)
			}
			mID := ds.addMD(fmt.Sprintf(
				`!DIDerivedType(tag: DW_TAG_member, name: "%s", scope: !%d, file: !%d, baseType: !%d, size: %d, offset: %d)`,
				escapeLLVMString(fname), id, ds.defaultFileID, fMD, fSizeBits, fld.OffsetBytes*8,
			))
			memberIDs = append(memberIDs, fmt.Sprintf("!%d", mID))
		}
		elemsMD := ds.addMD("!{" + strings.Join(memberIDs, ", ") + "}")
		alignBits := max(dt.AlignBytes, 1) * 8
		namePart := ""
		if dt.Name != "" {
			namePart = fmt.Sprintf(`name: "%s", `, escapeLLVMString(dt.Name))
		}
		ds.mdNodes[id] = fmt.Sprintf(
			"!DICompositeType(tag: DW_TAG_structure_type, %sfile: !%d, size: %d, align: %d, elements: !%d)",
			namePart, ds.defaultFileID, sizeBits, alignBits, elemsMD,
		)
		return id

	default:
		return 0
	}
}

func (e *emitter) mdTypeForPhysType(tid lir.TypeID) int {
	ds := e.dbg
	if !e.cgu.ValidTypeID(tid) {
		return 0
	}
	if id, ok := ds.physTypeMD[tid]; ok {
		return id
	}
	pt := e.cgu.Type(tid)
	switch pt.Kind() {
	case lir.PhysVoid:
		return 0
	case lir.PhysI1:
		id := ds.addMD(`!DIBasicType(name: "bool", size: 8, encoding: DW_ATE_boolean)`)
		ds.physTypeMD[tid] = id
		return id
	case lir.PhysI8:
		id := ds.addMD(`!DIBasicType(name: "int8", size: 8, encoding: DW_ATE_signed)`)
		ds.physTypeMD[tid] = id
		return id
	case lir.PhysI16:
		id := ds.addMD(`!DIBasicType(name: "int16", size: 16, encoding: DW_ATE_signed)`)
		ds.physTypeMD[tid] = id
		return id
	case lir.PhysI32:
		id := ds.addMD(`!DIBasicType(name: "int32", size: 32, encoding: DW_ATE_signed)`)
		ds.physTypeMD[tid] = id
		return id
	case lir.PhysI64:
		id := ds.addMD(`!DIBasicType(name: "int64", size: 64, encoding: DW_ATE_signed)`)
		ds.physTypeMD[tid] = id
		return id
	case lir.PhysF32:
		id := ds.addMD(`!DIBasicType(name: "float32", size: 32, encoding: DW_ATE_float)`)
		ds.physTypeMD[tid] = id
		return id
	case lir.PhysF64:
		id := ds.addMD(`!DIBasicType(name: "float64", size: 64, encoding: DW_ATE_float)`)
		ds.physTypeMD[tid] = id
		return id
	case lir.PhysPtr:
		id := e.mdVoidPtrType()
		ds.physTypeMD[tid] = id
		return id
	case lir.PhysArray, lir.PhysVec:
		id := ds.allocMD()
		ds.physTypeMD[tid] = id
		elemMD := e.mdTypeForPhysType(pt.Elem().ID())
		if elemMD == 0 {
			elemMD = ds.addMD(`!DIBasicType(name: "uint8", size: 8, encoding: DW_ATE_unsigned)`)
		}
		subrange := ds.addMD(fmt.Sprintf("!DISubrange(count: %d)", pt.ArrayLen()))
		elems := ds.addMD(fmt.Sprintf("!{!%d}", subrange))
		ds.mdNodes[id] = fmt.Sprintf(
			"!DICompositeType(tag: DW_TAG_array_type, baseType: !%d, size: %d, elements: !%d)",
			elemMD, max(pt.Size(), 0)*8, elems,
		)
		return id
	case lir.PhysStruct:
		id := ds.allocMD()
		ds.physTypeMD[tid] = id
		memberIDs := make([]string, 0, pt.NumFields())
		var off int64
		for fi := range pt.NumFields() {
			ft := e.cgu.Type(pt.FieldID(fi))
			al := max(ft.Align(), 1)
			if !pt.IsPacked() {
				off = (off + al - 1) &^ (al - 1)
			}
			fMD := e.mdTypeForPhysType(ft.ID())
			if fMD == 0 {
				fMD = e.mdVoidPtrType()
			}
			mID := ds.addMD(fmt.Sprintf(
				`!DIDerivedType(tag: DW_TAG_member, name: "f%d", scope: !%d, file: !%d, baseType: !%d, size: %d, offset: %d)`,
				fi, id, ds.defaultFileID, fMD, max(ft.Size(), 0)*8, off*8,
			))
			memberIDs = append(memberIDs, fmt.Sprintf("!%d", mID))
			off += ft.Size()
		}
		elemsMD := ds.addMD("!{" + strings.Join(memberIDs, ", ") + "}")
		ds.mdNodes[id] = fmt.Sprintf(
			"!DICompositeType(tag: DW_TAG_structure_type, file: !%d, size: %d, align: %d, elements: !%d)",
			ds.defaultFileID, max(pt.Size(), 0)*8, max(pt.Align(), 1)*8, elemsMD,
		)
		return id
	default:
		return e.mdVoidPtrType()
	}
}

func (e *emitter) mdTypeForVar(dv lir.DebugVar) int {
	if dv.DebugType != 0 {
		if id := e.mdTypeForDebugType(dv.DebugType); id > 0 {
			return id
		}
	}
	if id := e.mdTypeForPhysType(dv.TypeID); id > 0 {
		return id
	}
	return e.mdVoidPtrType()
}

func (e *emitter) debugVarSizeBits(dv lir.DebugVar) int64 {
	if dv.DebugType != 0 && int(dv.DebugType) <= len(e.dbg.info.Types) {
		if sz := e.dbg.info.Types[dv.DebugType-1].SizeBytes; sz > 0 {
			return sz * 8
		}
	}
	if e.cgu.ValidTypeID(dv.TypeID) {
		if sz := e.cgu.Type(dv.TypeID).Size(); sz > 0 {
			return sz * 8
		}
	}
	return 0
}

func (e *emitter) mdSubroutineType(sp *lir.DebugSubprogram, fn *lir.Func) int {
	ds := e.dbg
	var retStr string
	if sp.RetDebugType != 0 {
		if rMD := e.mdTypeForDebugType(sp.RetDebugType); rMD > 0 {
			retStr = fmt.Sprintf("!%d", rMD)
		}
	}
	if retStr == "" && len(fn.Spec.Sig.Results) == 1 {
		if rMD := e.mdTypeForPhysType(fn.Spec.Sig.Results[0]); rMD > 0 {
			retStr = fmt.Sprintf("!%d", rMD)
		}
	}
	if retStr == "" {
		retStr = "null"
	}
	typesList := []string{retStr}
	// Collect ordered logical user parameter types (ArgIdx 1..N).
	maxArg := int32(0)
	for _, dv := range sp.Vars {
		if dv.ArgIdx > maxArg {
			maxArg = dv.ArgIdx
		}
	}
	if maxArg > 0 {
		byArg := make(map[int32]lir.DebugVar, maxArg)
		for _, dv := range sp.Vars {
			if dv.ArgIdx > 0 {
				byArg[dv.ArgIdx] = dv
			}
		}
		for ai := int32(1); ai <= maxArg; ai++ {
			if dv, ok := byArg[ai]; ok {
				if pMD := e.mdTypeForVar(dv); pMD > 0 {
					typesList = append(typesList, fmt.Sprintf("!%d", pMD))
					continue
				}
			}
			typesList = append(typesList, "null")
		}
	}
	listID := ds.addMD("!{" + strings.Join(typesList, ", ") + "}")
	return ds.addMD(fmt.Sprintf("!DISubroutineType(types: !%d)", listID))
}

func (e *emitter) emitGlobalDebugMD(g *lir.Global) int {
	if e.dbg == nil || e.lineTableOnly || g.ExternDecl || g.Linkage == lir.LinkExternWeak {
		return 0
	}
	dg, ok := e.dbg.globalBySym[g.Sym]
	if !ok {
		return 0
	}
	ds := e.dbg
	typeMD := 0
	if dg.DebugType != 0 {
		typeMD = e.mdTypeForDebugType(dg.DebugType)
	}
	if typeMD == 0 {
		typeMD = e.mdTypeForPhysType(dg.TypeID)
	}
	if typeMD == 0 {
		return 0
	}
	fileID := ds.mdFileForIdx(dg.Loc.FileIdx)
	line := dg.Loc.Line
	if line == 0 {
		line = 1
	}
	// Omit linkageName under DW_LANG_C so GNU GDB indexes the global by its
	// Go source name (DW_AT_name) instead of overriding it with the mangled
	// symbol; DW_AT_location still binds directly to the ELF symbol address.
	gvID := ds.addMD(fmt.Sprintf(
		`distinct !DIGlobalVariable(name: "%s", scope: !%d, file: !%d, line: %d, type: !%d, isLocal: %t, isDefinition: true)`,
		escapeLLVMString(dg.Name), ds.cuID, fileID, line, typeMD, dg.IsLocal,
	))
	exprID := ds.addMD(fmt.Sprintf(`!DIGlobalVariableExpression(var: !%d, expr: !DIExpression())`, gvID))
	ds.globalExprMD = append(ds.globalExprMD, exprID)
	return exprID
}

func (e *emitter) needsNativeDebuggerABIRecord() bool {
	if e.dbg == nil || e.lineTableOnly || e.rt.isWasm {
		return false
	}
	if e.rt.addrSize != 4 && e.rt.addrSize != 8 {
		return false
	}
	return !e.definedGlobals[debugabi.NativeRecordSymbol]
}

func (e *emitter) emitNativeDebuggerABIRecord() string {
	if !e.needsNativeDebuggerABIRecord() {
		return ""
	}
	byteOrder := debugabi.ByteOrderLittle
	if e.rt.isBigEndian {
		byteOrder = debugabi.ByteOrderBig
	}
	raw, err := debugabi.NewRecord(uint8(e.rt.addrSize), byteOrder).MarshalBinary()
	if err != nil {
		return ""
	}
	e.out.WriteByte('\n')
	fmt.Fprintf(&e.out, "@%s = linkonce_odr constant [%d x i8] c\"", debugabi.NativeRecordSymbol, len(raw))
	for _, b := range raw {
		if b >= 0x20 && b <= 0x7e && b != '"' && b != '\\' {
			e.out.WriteByte(b)
		} else {
			fmt.Fprintf(&e.out, "\\%02X", b)
		}
	}
	e.out.WriteString("\"")
	if e.rt.isCOFF {
		e.out.WriteString(", comdat")
	}
	e.out.WriteString(", align 1\n")
	return "@" + debugabi.NativeRecordSymbol
}

func (e *emitter) emitDebugTrailer() {
	ds := e.dbg
	if ds == nil {
		return
	}

	if !e.lineTableOnly && len(ds.info.Types) > 0 {
		retained := make([]string, 0, len(ds.info.Types))
		seen := make(map[int]bool, len(ds.info.Types))
		for i := range ds.info.Types {
			dtID := lir.DebugTypeID(i + 1)
			if mdID := e.mdTypeForDebugType(dtID); mdID > 0 && !seen[mdID] {
				seen[mdID] = true
				retained = append(retained, "!"+strconv.Itoa(mdID))
			}
		}
		if len(retained) > 0 {
			retainedListID := ds.addMD("!{" + strings.Join(retained, ", ") + "}")
			cu := ds.mdNodes[ds.cuID]
			if strings.HasSuffix(cu, ")") {
				ds.mdNodes[ds.cuID] = cu[:len(cu)-1] + fmt.Sprintf(", retainedTypes: !%d)", retainedListID)
			}
		}
	}

	if len(ds.globalExprMD) > 0 {
		refs := make([]string, len(ds.globalExprMD))
		for i, id := range ds.globalExprMD {
			refs[i] = "!" + strconv.Itoa(id)
		}
		globalsListID := ds.addMD("!{" + strings.Join(refs, ", ") + "}")
		cu := ds.mdNodes[ds.cuID]
		if strings.HasSuffix(cu, ")") {
			ds.mdNodes[ds.cuID] = cu[:len(cu)-1] + fmt.Sprintf(", globals: !%d)", globalsListID)
		}
	}

	if ds.usedDeclare || ds.usedValue {
		e.out.WriteByte('\n')
		if ds.usedDeclare {
			e.out.WriteString("declare void @llvm.dbg.declare(metadata, metadata, metadata)\n")
		}
		if ds.usedValue {
			e.out.WriteString("declare void @llvm.dbg.value(metadata, metadata, metadata)\n")
		}
	}

	dwarfVer := int(ds.info.DWARFVersion)
	if dwarfVer < 2 || dwarfVer > 5 {
		dwarfVer = 4
	}
	// Mach-O dsymutil/Apple LLDB universally expect DWARF 4 by default.
	if (e.rt.isMachO || e.rt.isCOFF) && dwarfVer > 4 {
		dwarfVer = 4
	}
	dwarfFlagID := ds.addMD(fmt.Sprintf(`!{i32 7, !"Dwarf Version", i32 %d}`, dwarfVer))
	infoFlagID := ds.addMD(`!{i32 2, !"Debug Info Version", i32 3}`)

	e.out.WriteString("\n!llvm.dbg.cu = !{!")
	e.out.WriteString(strconv.Itoa(ds.cuID))
	e.out.WriteString("}\n!llvm.module.flags = !{!")
	e.out.WriteString(strconv.Itoa(dwarfFlagID))
	e.out.WriteString(", !")
	e.out.WriteString(strconv.Itoa(infoFlagID))
	e.out.WriteString("}\n")

	for i, body := range ds.mdNodes {
		e.out.WriteByte('!')
		e.out.WriteString(strconv.Itoa(i))
		e.out.WriteString(" = ")
		e.out.WriteString(body)
		e.out.WriteByte('\n')
	}
}
