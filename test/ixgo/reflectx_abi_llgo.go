//go:build llgo

package ixgo

import (
	"reflect"
	"runtime"
	"strings"
	"sync"
	"unsafe"
)

// Low-level Go 1.24-1.27 internal/abi mirrors and RTTI name/offset helpers
// used by the reflectx dynamic type & method builder in reflectx_llgo.go.

//go:linkname rtReflectAddOff runtime.rtReflectAddOff
func rtReflectAddOff(ptr unsafe.Pointer) int32

//go:linkname rtReflectResolveOff runtime.rtReflectResolveOff
func rtReflectResolveOff(base unsafe.Pointer, off int32) unsafe.Pointer

//go:linkname rtReflectAddDynamicMethodOff runtime.rtReflectAddDynamicMethodOff
func rtReflectAddDynamicMethodOff(fn any) int32

const (
	abiKindMask        uint8 = 0x1F
	abiKindDirectIface uint8 = 1 << 5

	abiTFlagUncommon      uint8 = 1 << 0
	abiTFlagExtraStar     uint8 = 1 << 1
	abiTFlagNamed         uint8 = 1 << 2
	abiTFlagRegularMemory uint8 = 1 << 3
	abiTFlagDirectIface   uint8 = 1 << 5
)

type abiType struct {
	size       uintptr
	ptrBytes   uintptr
	hash       uint32
	tflag      uint8
	align      uint8
	fieldAlign uint8
	kind       uint8
	equal      func(unsafe.Pointer, unsafe.Pointer) bool
	gcData     *byte
	str        int32
	ptrToThis  int32
}

type abiName struct{ bytes *byte }

type abiUncommonType struct {
	pkgPath int32
	mcount  uint16
	xcount  uint16
	moff    uint32
	_       uint32
}

type abiMethod struct {
	name int32
	mtyp int32
	ifn  int32
	tfn  int32
}

type abiPtrType struct {
	abiType
	elem *abiType
}

type abiSliceType struct {
	abiType
	elem *abiType
}

type abiArrayType struct {
	abiType
	elem  *abiType
	slice *abiType
	len   uintptr
}

type abiChanType struct {
	abiType
	elem *abiType
	dir  int
}

type abiFuncType struct {
	abiType
	inCount  uint16
	outCount uint16
}

type abiStructField struct {
	name   abiName
	typ    *abiType
	offset uintptr
}

type abiStructType struct {
	abiType
	pkgPath abiName
	fields  []abiStructField
}

type abiIfaceWord struct {
	tab  unsafe.Pointer
	data unsafe.Pointer
}

// MethodSpec describes one dynamically bound method on a runtime-constructed
// named type (mirroring goplus/reflectx.Method).
type MethodSpec struct {
	Name    string
	Type    reflect.Type // method signature without receiver
	Pointer bool         // true for (*T) receiver, false for (T) receiver
	Func    func(args []reflect.Value) []reflect.Value
}

// Reporter abstracts *testing.T so the exact same scenario suite executes both
// under `llgo test` on native platforms and standalone on Wasmtime.
type Reporter interface {
	Fatalf(format string, args ...any)
	Errorf(format string, args ...any)
	Logf(format string, args ...any)
}

var (
	rtTypeTemplate = reflect.TypeOf(0)
	rttiPinMu      sync.Mutex
	rttiPins       []any
)

func pinRTTI(v any) {
	rttiPinMu.Lock()
	rttiPins = append(rttiPins, v)
	rttiPinMu.Unlock()
}

func rtypePtr(t reflect.Type) *abiType {
	w := *(*abiIfaceWord)(unsafe.Pointer(&t))
	return (*abiType)(w.data)
}

func toReflectType(t *abiType) reflect.Type {
	w := *(*abiIfaceWord)(unsafe.Pointer(&rtTypeTemplate))
	w.data = unsafe.Pointer(t)
	return *(*reflect.Type)(unsafe.Pointer(&w))
}

func alignUp(v, a uintptr) uintptr {
	return (v + a - 1) &^ (a - 1)
}

func abiMapTypeSize() uintptr {
	ws := unsafe.Sizeof(uintptr(0))
	cs := unsafe.Sizeof(abiType{})
	ver := runtime.Version()
	if len(ver) >= 6 && ver[:4] == "go1." && ver[4] == '2' && ver[5] >= '4' && ver[5] <= '6' {
		return alignUp(cs+7*ws+4, ws)
	}
	return alignUp(cs+10*ws+4, ws)
}

func baseKindTypeSize(k reflect.Kind) uintptr {
	switch k {
	case reflect.Struct:
		return unsafe.Sizeof(abiStructType{})
	case reflect.Pointer:
		return unsafe.Sizeof(abiPtrType{})
	case reflect.Slice:
		return unsafe.Sizeof(abiSliceType{})
	case reflect.Array:
		return unsafe.Sizeof(abiArrayType{})
	case reflect.Chan:
		return unsafe.Sizeof(abiChanType{})
	case reflect.Func:
		return unsafe.Sizeof(abiFuncType{})
	case reflect.Map:
		return abiMapTypeSize()
	default:
		return unsafe.Sizeof(abiType{})
	}
}

func encodeVarint(n int) []byte {
	var buf [10]byte
	i := 0
	for {
		b := byte(n & 0x7f)
		n >>= 7
		if n != 0 {
			b |= 0x80
		}
		buf[i] = b
		i++
		if n == 0 {
			break
		}
	}
	return buf[:i]
}

func makeABIName(s string, exported bool, pkgPath string) *byte {
	var flags byte
	if exported {
		flags |= 1 << 0
	}
	var pkgOff int32
	if pkgPath != "" {
		flags |= 1 << 2
		pkgOff = rtReflectAddOff(unsafe.Pointer(makeABIName(pkgPath, true, "")))
	}
	vl := encodeVarint(len(s))
	size := 1 + len(vl) + len(s)
	if pkgPath != "" {
		size += 4
	}
	buf := make([]byte, size)
	buf[0] = flags
	pos := 1 + copy(buf[1:], vl)
	pos += copy(buf[pos:], s)
	if pkgPath != "" {
		buf[pos] = byte(pkgOff)
		buf[pos+1] = byte(pkgOff >> 8)
		buf[pos+2] = byte(pkgOff >> 16)
		buf[pos+3] = byte(pkgOff >> 24)
	}
	pinRTTI(buf)
	return &buf[0]
}

func isExportedName(name string) bool {
	return len(name) > 0 && name[0] >= 'A' && name[0] <= 'Z'
}

func shortPkgName(pkgPath string) string {
	if i := strings.LastIndexByte(pkgPath, '/'); i >= 0 {
		return pkgPath[i+1:]
	}
	return pkgPath
}

func hashName(h uint32, s string) uint32 {
	if h == 0 {
		h = 2166136261
	}
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return h
}

func typeUncommon(t *abiType) *abiUncommonType {
	if t == nil || (t.tflag&abiTFlagUncommon) == 0 {
		return nil
	}
	return (*abiUncommonType)(unsafe.Add(unsafe.Pointer(t), baseKindTypeSize(reflect.Kind(t.kind&abiKindMask))))
}

func readABINameStr(p *byte) string {
	v := 0
	off := 1
	for i := 0; ; i++ {
		x := *(*byte)(unsafe.Add(unsafe.Pointer(p), off+i))
		v += int(x&0x7f) << (7 * i)
		if x&0x80 == 0 {
			off += i + 1
			break
		}
	}
	return unsafe.String((*byte)(unsafe.Add(unsafe.Pointer(p), off)), v)
}
