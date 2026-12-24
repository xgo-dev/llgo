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

// EqSymbol returns the deterministic canonical synthesized equality helper symbol for t.
func EqSymbol(pkgPath string, t goir.Type) string { return "rtti.eq." + canonicalTypeKey(t) }

// HashSymbol returns the deterministic canonical synthesized hash helper symbol for t.
func HashSymbol(pkgPath string, t goir.Type) string { return "rtti.hash." + canonicalTypeKey(t) }

// EqValSymbol returns the canonical 1-word *funcval global wrapping EqSymbol(pkgPath, t).
func EqValSymbol(pkgPath string, t goir.Type) string { return "rtti.eqval." + canonicalTypeKey(t) }

// HashValSymbol returns the canonical 1-word *funcval global wrapping HashSymbol(pkgPath, t).
func HashValSymbol(pkgPath string, t goir.Type) string {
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

func encodeCanonicalFuncParts(params, results []goir.Type, variadic bool, cc directive.CallConv, active map[goir.TypeID]int) string {
	var sb strings.Builder
	sb.WriteString("func(")
	for i, pt := range params {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(encodeCanonicalType(pt, active))
	}
	if variadic {
		sb.WriteString("...")
	}
	sb.WriteString(")->(")
	for i, rt := range results {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(encodeCanonicalType(rt, active))
	}
	sb.WriteByte(')')
	if cc != directive.CallConvGo {
		sb.WriteByte('[')
		sb.WriteString(cc.String())
		sb.WriteByte(']')
	}
	return sb.String()
}

// encodeCanonicalType produces an injective, cycle-safe, untruncated structural
// encoding of t capturing all Go type-identity attributes (names, unexported
// package paths, embedded flags, struct tags, HostLayout, variadic, callconv).
func encodeCanonicalType(t goir.Type, active map[goir.TypeID]int) string {
	if !t.Valid() {
		return "invalid"
	}
	if name := t.Name(); name != "" {
		return "N(" + strconv.Quote(name) + ")"
	}
	if d, ok := active[t.ID()]; ok {
		return "$rec(" + strconv.Itoa(d) + ")"
	}
	if active == nil {
		active = make(map[goir.TypeID]int, 4)
	}
	active[t.ID()] = len(active)
	defer delete(active, t.ID())

	switch t.Kind() {
	case goir.TypePointer:
		return "*" + encodeCanonicalType(t.Elem(), active)
	case goir.TypeSlice:
		return "[]" + encodeCanonicalType(t.Elem(), active)
	case goir.TypeArray:
		return "[" + strconv.FormatInt(t.ArrayLen(), 10) + "]" + encodeCanonicalType(t.Elem(), active)
	case goir.TypeVector:
		return "vec[" + strconv.FormatInt(t.ArrayLen(), 10) + "]" + encodeCanonicalType(t.Elem(), active)
	case goir.TypeMap:
		return "map[" + encodeCanonicalType(t.Key(), active) + "]" + encodeCanonicalType(t.Elem(), active)
	case goir.TypeChan:
		return "chan(" + strconv.Itoa(int(t.ChanDir())) + ")" + encodeCanonicalType(t.Elem(), active)
	case goir.TypeStruct:
		var sb strings.Builder
		if t.HasHostLayout() {
			sb.WriteString("hoststruct{")
		} else {
			sb.WriteString("struct{")
		}
		for i := range t.NumFields() {
			if i > 0 {
				sb.WriteByte(';')
			}
			f := t.Field(i)
			sb.WriteString(strconv.Quote(f.Name))
			sb.WriteByte(':')
			sb.WriteString(strconv.Quote(f.PkgPath))
			sb.WriteByte(':')
			if f.Embedded {
				sb.WriteByte('1')
			} else {
				sb.WriteByte('0')
			}
			sb.WriteByte(':')
			sb.WriteString(strconv.Quote(f.Tag))
			sb.WriteByte(':')
			sb.WriteString(encodeCanonicalType(t.FieldType(i), active))
		}
		sb.WriteByte('}')
		return sb.String()
	case goir.TypeInterface:
		var sb strings.Builder
		sb.WriteString("interface{")
		for i := range t.NumMethods() {
			if i > 0 {
				sb.WriteByte(';')
			}
			m := t.Method(i)
			sb.WriteString(strconv.Quote(m.Name))
			sb.WriteByte(':')
			sb.WriteString(strconv.Quote(m.PkgPath))
			sb.WriteByte(':')
			sb.WriteString(encodeCanonicalType(t.MethodSig(i), active))
		}
		sb.WriteByte('}')
		return sb.String()
	case goir.TypeFunc:
		params := make([]goir.Type, t.NumParams())
		for i := range params {
			params[i] = t.Param(i)
		}
		results := make([]goir.Type, t.NumResults())
		for i := range results {
			results[i] = t.Result(i)
		}
		return encodeCanonicalFuncParts(params, results, t.IsVariadic(), t.CallConv(), active)
	default:
		return t.Kind().String()
	}
}

func typeHash32(desc string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(desc))
	return h.Sum32()
}

func alignUp(v, align int64) int64 {
	if align <= 1 {
		return v
	}
	return (v + align - 1) &^ (align - 1)
}

func lowerCallConv(cc directive.CallConv) lir.CallConv {
	switch cc {
	case directive.CallConvCdecl:
		return lir.CCC
	case directive.CallConvStdcall:
		return lir.CCStdcall
	default:
		return lir.CCGo
	}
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
	if br := strings.IndexByte(base, '['); br >= 0 {
		base = base[:br]
	}
	if dot := strings.LastIndexByte(base, '.'); dot > 0 {
		return base[:dot]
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
	if !t.Valid() {
		return false
	}
	switch t.Kind() {
	case goir.TypeArray, goir.TypeStruct:
		return t.Size() > maxScalarAggregateBytes
	}
	return false
}

// encodeABIName encodes an internal/abi.Name payload (flags byte + varint len +
// name bytes + optional varint len + tag bytes).
func encodeABIName(name, tag string, exported, embedded bool) []byte {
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
	if embedded {
		bits |= 1 << 3
	}
	out := make([]byte, 0, 1+nLen+len(name)+tLen+len(tag))
	out = append(out, bits)
	out = append(out, nameLen[:nLen]...)
	out = append(out, name...)
	if len(tag) > 0 {
		out = append(out, tagLen[:tLen]...)
		out = append(out, tag...)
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
	if strings.ContainsAny(method, "$./()") {
		return "", "", false
	}
	return sym[1:closeIdx], method, true
}
