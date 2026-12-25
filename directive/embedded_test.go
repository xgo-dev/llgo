package directive

import (
	"go/parser"
	"go/token"
	"testing"
)

func TestEmbeddedDirectivesAndVolatileBuiltins(t *testing.T) {
	src := `package firmware

import "unsafe"

//llgo:section .isr_vector
var vectors [4]uintptr

//llgo:weak
//llgo:section .ramfuncs
func DefaultHandler() {}

//llgo:interrupt
func SysTickHandler() {}

//llgo:interrupt machine
func MachineTimerISR() {}

//llgo:volatile
var uartDR uint32

//llgo:volatile
func writeMMIO(p *uint32, v uint32) { *p = v }

//go:linkname load32 llgo.volatileLoadUint32
func load32(p *uint32) uint32

//go:linkname store32 llgo.volatileStoreUint32
func store32(p *uint32, v uint32)

//go:linkname load8 llgo.volatileLoadUint8
func load8(p *uint8) uint8

//go:linkname store8 llgo.volatileStoreUint8
func store8(p *uint8, v uint8)

//go:linkname load16 llgo.volatileLoadUint16
func load16(p *uint16) uint16

//go:linkname store16 llgo.volatileStoreUint16
func store16(p *uint16, v uint16)

//go:linkname load64 llgo.volatileLoadUint64
func load64(p *uint64) uint64

//go:linkname store64 llgo.volatileStoreUint64
func store64(p *uint64, v uint64)

var _ = unsafe.Sizeof(uartDR)
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "firmware.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	fd := ParseFile(fset, file, "none", "arm", ScopeUser)
	if ds := fd.Diagnostics(); len(ds) != 0 {
		t.Fatalf("unexpected diagnostics: %v", ds)
	}

	var sawSecVar, sawSecFunc, sawWeak, sawIntDef, sawIntMach, sawVolVar, sawVolFunc bool
	var sawLoad32, sawStore32, sawLoad8, sawStore8, sawLoad16, sawStore16, sawLoad64, sawStore64 bool
	for _, d := range fd.All() {
		switch d.Kind {
		case KindLLGoSection:
			if d.LocalName == "vectors" && d.Section == ".isr_vector" {
				sawSecVar = true
			}
			if d.LocalName == "DefaultHandler" && d.Section == ".ramfuncs" {
				sawSecFunc = true
			}
		case KindLLGoWeak:
			if d.LocalName == "DefaultHandler" {
				sawWeak = true
			}
		case KindLLGoInterrupt:
			if d.LocalName == "SysTickHandler" && d.Interrupt == "default" {
				sawIntDef = true
			}
			if d.LocalName == "MachineTimerISR" && d.Interrupt == "machine" {
				sawIntMach = true
			}
		case KindLLGoVolatile:
			if d.LocalName == "uartDR" {
				sawVolVar = true
			}
			if d.LocalName == "writeMMIO" {
				sawVolFunc = true
			}
		case KindGoLinkname:
			switch d.Builtin {
			case BuiltinVolatileLoadUint32:
				sawLoad32 = true
			case BuiltinVolatileStoreUint32:
				sawStore32 = true
			case BuiltinVolatileLoadUint8:
				sawLoad8 = true
			case BuiltinVolatileStoreUint8:
				sawStore8 = true
			case BuiltinVolatileLoadUint16:
				sawLoad16 = true
			case BuiltinVolatileStoreUint16:
				sawStore16 = true
			case BuiltinVolatileLoadUint64:
				sawLoad64 = true
			case BuiltinVolatileStoreUint64:
				sawStore64 = true
			}
		}
	}
	if !sawSecVar || !sawSecFunc || !sawWeak || !sawIntDef || !sawIntMach || !sawVolVar || !sawVolFunc {
		t.Fatalf("missing embedded directive bindings: secVar=%v secFunc=%v weak=%v intDef=%v intMach=%v volVar=%v volFunc=%v",
			sawSecVar, sawSecFunc, sawWeak, sawIntDef, sawIntMach, sawVolVar, sawVolFunc)
	}
	if !sawLoad32 || !sawStore32 || !sawLoad8 || !sawStore8 || !sawLoad16 || !sawStore16 || !sawLoad64 || !sawStore64 {
		t.Fatalf("missing volatile builtin bindings")
	}
}

func TestEmbeddedDirectiveValidationRejections(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{"empty_section", "package p\n//llgo:section\nfunc f() {}\n"},
		{"bad_interrupt_mode", "package p\n//llgo:interrupt bogus\nfunc f() {}\n"},
		{"interrupt_on_method", "package p\ntype T struct{}\n//llgo:interrupt\nfunc (T) f() {}\n"},
		{"weak_with_arg", "package p\n//llgo:weak extra\nfunc f() {}\n"},
		{"volatile_with_arg", "package p\n//llgo:volatile extra\nvar x int\n"},
		{"internal_section_disjoint", "package p\n//llgointernal:section .foo\nfunc f() {}\n"},
		{"internal_volatile_builtin_disjoint", "package p\n//go:linkname ld llgointernal.volatileLoadUint32\nfunc ld(*uint32) uint32\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, "bad.go", tc.src, parser.ParseComments)
			if err != nil {
				t.Fatalf("ParseFile: %v", err)
			}
			fd := ParseFile(fset, file, "none", "arm", ScopeRuntime)
			if len(fd.Diagnostics()) == 0 {
				t.Fatalf("expected diagnostic for %s, got none", tc.name)
			}
		})
	}
}
