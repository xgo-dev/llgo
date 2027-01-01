package reflectdata

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash/fnv"
	"runtime"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/typelayout"
)

// TypeSymbol returns the deterministic canonical RTTI global symbol name for t.
func TypeSymbol(pkgPath string, t goir.Type) string { return "rtti.type." + canonicalTypeKey(t) }

// ITabSymbol returns the deterministic canonical itable global symbol name for
// (iface, concrete).
func ITabSymbol(iface, concrete goir.Type) string {
	return "rtti.itab." + canonicalTypeKey(iface) + "." + canonicalTypeKey(concrete)
}

// TypeSymbolForReceiver returns the canonical RTTI global symbol name matching
// TypeSymbol for a named concrete receiver ("pkg.T") or pointer receiver ("*pkg.T"),
// used when resolving guarded devirtualization type checks (`$type.<recv>`).
func TypeSymbolForReceiver(recv string) string {
	if strings.HasPrefix(recv, "*") {
		elem := recv[1:]
		desc := "*N(" + strconv.Quote(elem) + ")"
		sum := sha256.Sum256([]byte(desc))
		return "rtti.type." + sanitizeHint(goir.TypePointer.String()) + "." + hex.EncodeToString(sum[:12])
	}
	desc := "N(" + strconv.Quote(recv) + ")"
	sum := sha256.Sum256([]byte(desc))
	return "rtti.type." + sanitizeHint(recv) + "." + hex.EncodeToString(sum[:12])
}

func sharedAlgKey(t goir.Type) string {
	if !t.Valid() {
		return ""
	}
	if t.Size() == 0 {
		return "mem0"
	}
	if isRegularMemory(t) {
		return "mem" + strconv.FormatInt(t.Size(), 10)
	}
	switch t.Kind() {
	case goir.TypeString:
		return "str"
	case goir.TypeFloat32:
		return "f32"
	case goir.TypeFloat64:
		return "f64"
	case goir.TypeComplex64:
		return "c64"
	case goir.TypeComplex128:
		return "c128"
	case goir.TypeInterface:
		if t.IsEmptyInterface() {
			return "nilinter"
		}
		return "inter"
	}
	return ""
}

// EqSymbol returns the deterministic canonical synthesized equality helper symbol for t.
func EqSymbol(pkgPath string, t goir.Type) string {
	if k := sharedAlgKey(t); k != "" {
		return "rtti.eq." + k
	}
	return "rtti.eq." + canonicalTypeKey(t)
}

// HashSymbol returns the deterministic canonical synthesized hash helper symbol for t.
func HashSymbol(pkgPath string, t goir.Type) string {
	if k := sharedAlgKey(t); k != "" {
		return "rtti.hash." + k
	}
	return "rtti.hash." + canonicalTypeKey(t)
}

// EqValSymbol returns the canonical 1-word *funcval global wrapping EqSymbol(pkgPath, t).
func EqValSymbol(pkgPath string, t goir.Type) string {
	if k := sharedAlgKey(t); k != "" {
		return "rtti.eqval." + k
	}
	return "rtti.eqval." + canonicalTypeKey(t)
}

// HashValSymbol returns the canonical 1-word *funcval global wrapping HashSymbol(pkgPath, t).
func HashValSymbol(pkgPath string, t goir.Type) string {
	if k := sharedAlgKey(t); k != "" {
		return "rtti.hashval." + k
	}
	return "rtti.hashval." + canonicalTypeKey(t)
}

// ThunkSymbol returns the canonical value-receiver *T -> T wrapper thunk symbol for methodSym.
func ThunkSymbol(methodSym string) string { return "rtti.thunk." + methodSym }

func parseGoMinor(ver string) int {
	s := strings.TrimSpace(ver)
	s = strings.TrimPrefix(s, "go")
	if !strings.HasPrefix(s, "1.") {
		return 0
	}
	rest := s[2:]
	n := 0
	for n < len(rest) && rest[n] >= '0' && rest[n] <= '9' {
		n++
	}
	if n == 0 {
		return 0
	}
	v, err := strconv.Atoi(rest[:n])
	if err != nil {
		return 0
	}
	return v
}

func resolveGoMinor(optVer string) int {
	if m := parseGoMinor(optVer); m > 0 {
		return m
	}
	if m := parseGoMinor(runtime.Version()); m > 0 {
		return m
	}
	return 27
}

func sanitizeHint(s string) string {
	var b strings.Builder
	b.Grow(min(len(s), 40))
	for i := range len(s) {
		if b.Len() >= 40 {
			break
		}
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "type"
	}
	return b.String()
}

func keyFromHintDesc(hint, desc string) string {
	sum := sha256.Sum256([]byte(desc))
	return sanitizeHint(hint) + "." + hex.EncodeToString(sum[:12])
}

func keyFromCanonicalDesc(t goir.Type, desc string) string {
	if !t.Valid() {
		return "invalid"
	}
	hint := t.Name()
	if hint == "" {
		hint = t.Kind().String()
	}
	return keyFromHintDesc(hint, desc)
}

func canonicalTypeKey(t goir.Type) string {
	if !t.Valid() {
		return "invalid"
	}
	return keyFromCanonicalDesc(t, encodeCanonicalType(t, nil))
}

func encodeCanonicalFuncParts(params, results []goir.Type, variadic bool, cc directive.CallConv, _ map[goir.TypeID]int) string {
	return goir.EncodeCanonicalFuncParts(params, results, variadic, cc)
}

// encodeCanonicalType delegates to goir.CanonicalTypeKey so Stage 2 summaries,
// Stage 3 IPA, Stage 4 devirtualize, and Stage 6 reflectdata share one exact
// injective structural type identity.
func encodeCanonicalType(t goir.Type, _ map[goir.TypeID]int) string {
	return goir.CanonicalTypeKey(t)
}

func typeHash32(desc string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(desc))
	return h.Sum32()
}

func isCoroFrameType(t goir.Type) bool {
	if !t.Valid() {
		return false
	}
	if t.Kind() == goir.TypeStruct && strings.HasSuffix(t.Name(), "$frame") {
		return true
	}
	if t.Kind() == goir.TypePointer && t.Name() == "" {
		elem := t.Elem()
		return elem.Valid() && elem.Kind() == goir.TypeStruct && strings.HasSuffix(elem.Name(), "$frame")
	}
	return false
}

func matchIndexedFieldPrefix(t goir.Type, prefix string) bool {
	n := t.NumFields()
	if n == 0 {
		return false
	}
	for i := range n {
		name := t.Field(i).Name
		if !strings.HasPrefix(name, prefix) || len(name) == len(prefix) {
			return false
		}
		v, err := strconv.Atoi(name[len(prefix):])
		if err != nil || v != i {
			return false
		}
	}
	return true
}

func matchTrailingNumberedPrefix(t goir.Type, start int, prefix string) bool {
	n := t.NumFields()
	for i := start; i < n; i++ {
		name := t.Field(i).Name
		if !strings.HasPrefix(name, prefix) || len(name) == len(prefix) {
			return false
		}
		for j := len(prefix); j < len(name); j++ {
			if name[j] < '0' || name[j] > '9' {
				return false
			}
		}
	}
	return true
}

// isUnambiguousInternalAuxStruct reports whether t is a compiler-synthesized
// auxiliary struct whose identity cannot appear in valid Go source code
// (coroutine $deferState/$deferNode* structs or anonymous empty-name GC-only
// structs).
func isUnambiguousInternalAuxStruct(t goir.Type) bool {
	if !t.Valid() || t.Kind() != goir.TypeStruct {
		return false
	}
	if name := t.Name(); name != "" {
		return strings.HasSuffix(name, "$deferState") || strings.Contains(name, "$deferNode")
	}
	if t.HasHostLayout() {
		return false
	}
	for i := range t.NumFields() {
		f := t.Field(i)
		if !f.Embedded && f.Name == "" {
			return true
		}
	}
	return false
}

// isSyntheticShapeStruct reports whether t has the exact unnamed struct layout
// of a compiler-synthesized internal aggregate (multi-return tuple struct
// struct{r0...}, closure capture env struct{cap0...}, defer wrapper env
// struct{a0...}, bound-method env struct{recv}, or select/map-iter buffer).
// Because goir.Package.AddStructType normalizes unexported field PkgPath to
// pkgPath, callers pair this with RTTI-use tracking so an explicitly boxed
// user struct that happens to reuse those field names still gets full RTTI.
func isSyntheticShapeStruct(t goir.Type) bool {
	if !t.Valid() || t.Kind() != goir.TypeStruct || t.Name() != "" || t.HasHostLayout() {
		return false
	}
	n := t.NumFields()
	if n == 0 {
		return false
	}
	for i := range n {
		f := t.Field(i)
		if f.Embedded || f.Tag != "" {
			return false
		}
	}
	if matchIndexedFieldPrefix(t, "r") || matchIndexedFieldPrefix(t, "cap") || matchIndexedFieldPrefix(t, "a") {
		return true
	}
	if n == 1 && t.Field(0).Name == "recv" {
		return true
	}
	if n == 4 && t.Field(0).Name == "dir" && t.Field(1).Name == "typ" &&
		t.Field(2).Name == "ch" && t.Field(3).Name == "val" {
		return true
	}
	if n >= 1 && t.Field(0).Name == "cases" && matchTrailingNumberedPrefix(t, 1, "val") {
		return true
	}
	if n == 13 && t.Field(0).Name == "key" && t.Field(1).Name == "elem" &&
		t.Field(2).Name == "typ" && t.Field(3).Name == "m" &&
		t.Field(12).Name == "started" {
		return true
	}
	return false
}

func isInternalAuxStruct(t goir.Type) bool {
	return isUnambiguousInternalAuxStruct(t) || isSyntheticShapeStruct(t)
}

func isInternalAuxPtr(t goir.Type) bool {
	return t.Valid() && t.Kind() == goir.TypePointer && t.Name() == "" && isInternalAuxStruct(t.Elem())
}

func isInternalAuxType(t goir.Type) bool {
	return isInternalAuxStruct(t) || isInternalAuxPtr(t)
}

func isUnambiguousInternalAuxType(t goir.Type) bool {
	if isUnambiguousInternalAuxStruct(t) {
		return true
	}
	return t.Valid() && t.Kind() == goir.TypePointer && t.Name() == "" && isUnambiguousInternalAuxStruct(t.Elem())
}

func isDataType(t goir.Type) bool {
	if !t.Valid() || !t.IsComplete() || isCoroFrameType(t) {
		return false
	}
	k := t.Kind()
	return k != goir.TypeVoid && k != goir.TypeMem && k != goir.TypeTuple
}

// structPkgPath returns the package path stored in abi.StructType.PkgPath:
// non-empty when at least one unexported struct field carries a package path
// (or belongs to a named struct with a declaring package), and empty when all
// fields are exported (matching cmd/compile/internal/reflectdata/reflect.go so
// reflect.Type.AssignableTo succeeds between named and identical unnamed
// exported-field structs).
func structPkgPath(t goir.Type) string {
	for i := range t.NumFields() {
		f := t.Field(i)
		if !isExportedName(f.Name) {
			if f.PkgPath != "" {
				return f.PkgPath
			}
			return typeDeclPkgPath(t)
		}
	}
	return ""
}

// interfacePkgPath returns the package path stored in abi.InterfaceType.PkgPath
// (the declaring package of a named non-predeclared interface, empty otherwise).
func interfacePkgPath(t goir.Type) string {
	if name := t.Name(); name != "" && name != "error" {
		pkgPath, _ := parseNamedTypeIdentity(name)
		return pkgPath
	}
	return ""
}

func alignUp(v, align int64) int64 {
	return typelayout.AlignUp(v, align)
}

func lowerCallConv(cc directive.CallConv) lir.CallConv {
	return typelayout.LowerCallConv(cc)
}

func isExportedName(name string) bool {
	r, _ := utf8.DecodeRuneInString(name)
	return r != utf8.RuneError && unicode.IsUpper(r)
}

func methodKey(name, pkgPath string) string {
	if isExportedName(name) {
		return name
	}
	return pkgPath + "." + name
}

func parseRecvPkgPath(recv, fallback string) string {
	base := strings.TrimPrefix(recv, "*")
	if strings.HasPrefix(base, "struct{") || strings.HasPrefix(base, "interface{") {
		return fallback
	}
	if pkg, _ := parseNamedTypeIdentity(base); pkg != "" {
		return pkg
	}
	return fallback
}

func typeMethodSetKey(t goir.Type) string {
	if !t.Valid() || t.Kind() == goir.TypeInterface {
		return ""
	}
	if name := t.Name(); name != "" {
		return name
	}
	if t.Kind() == goir.TypePointer {
		elem := t.Elem()
		if elem.Valid() && elem.Name() != "" && elem.Kind() != goir.TypeInterface {
			return "*" + elem.Name()
		}
	}
	return ""
}

func isLargeAggregate(t goir.Type) bool {
	return typelayout.IsLargeAggregate(t)
}

// encodeABIName encodes an internal/abi.Name payload (flags byte + varint len +
// name bytes + optional varint len + tag bytes).
func encodeABIName(name, tag string, exported, embedded bool) []byte {
	return encodeABINameWithPkg(name, tag, "", exported, embedded)
}

// encodeABINameWithPkg encodes an internal/abi.Name payload with optional
// trailing pkgPath offset (flag bit 1<<2) pointing immediately to an embedded
// abi.Name for pkgPath, matching Go's runtime.pkgPath and reflect.pkgPath.
func encodeABINameWithPkg(name, tag, pkgPath string, exported, embedded bool) []byte {
	var nameLen [binary.MaxVarintLen64]byte
	var tagLen [binary.MaxVarintLen64]byte
	nLen := binary.PutUvarint(nameLen[:], uint64(len(name)))
	tLen := 0
	var bits byte
	if exported {
		bits |= 1 << 0
	}
	if len(tag) > 0 {
		bits |= 1 << 1
		tLen = binary.PutUvarint(tagLen[:], uint64(len(tag)))
	}
	if len(pkgPath) > 0 {
		bits |= 1 << 2
	}
	if embedded {
		bits |= 1 << 3
	}
	headLen := 1 + nLen + len(name) + tLen + len(tag)
	var pkgRaw []byte
	extra := 0
	if len(pkgPath) > 0 {
		pkgRaw = encodeABINameWithPkg(pkgPath, "", "", false, false)
		extra = 4 + len(pkgRaw)
	}
	out := make([]byte, 0, headLen+extra)
	out = append(out, bits)
	out = append(out, nameLen[:nLen]...)
	out = append(out, name...)
	if len(tag) > 0 {
		out = append(out, tagLen[:tLen]...)
		out = append(out, tag...)
	}
	if len(pkgPath) > 0 {
		var offBuf [4]byte
		binary.LittleEndian.PutUint32(offBuf[:], uint32(int32(headLen+4)))
		out = append(out, offBuf[:]...)
		out = append(out, pkgRaw...)
	}
	return out
}

func parseMethodSym(sym string) (recv, method string, ok bool) {
	if !strings.HasPrefix(sym, "(") {
		return "", "", false
	}
	closeIdx := strings.LastIndex(sym, ").")
	if closeIdx <= 1 || closeIdx+2 >= len(sym) {
		return "", "", false
	}
	method = sym[closeIdx+2:]
	if strings.ContainsAny(method, "$./()[]") {
		return "", "", false
	}
	return sym[1:closeIdx], method, true
}
