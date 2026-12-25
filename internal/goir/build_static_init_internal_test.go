package goir

import (
	"go/ast"
	"go/constant"
	gotypes "go/types"
	"testing"
)

func TestEncodeStaticAddrOrFunc_AVRTwoBytePointer(t *testing.T) {
	// Simulate an AVR-like 2-byte pointer typeRecord directly to verify
	// encodeStaticAddrOrFunc never slices buf[:8] on 16-bit pointers.
	pkg := NewPackage("example.com/avr", 4, 4)
	u8TID := pkg.AddBasicType(TypeUint8)
	ptr2TID := TypeID(len(pkg.types))
	pkg.types = append(pkg.types, typeRecord{
		id:      ptr2TID,
		kind:    TypePointer,
		size:    2,
		align:   2,
		hasPtrs: true,
		elemID:  u8TID,
	})

	addrExpr := &ast.BasicLit{Value: "0x0025"}
	info := &gotypes.Info{
		Types: map[ast.Expr]gotypes.TypeAndValue{
			addrExpr: {Value: constant.MakeUint64(0x0025)},
		},
	}
	b := &pkgBuilder{pkg: pkg, info: info}
	enc := staticInitEncoder{b: b}
	buf, relocs, ok := enc.encodeAddrOrFunc(addrExpr, pkg.Type(ptr2TID))
	if !ok {
		t.Fatal("encodeStaticAddrOrFunc returned ok=false for 2-byte pointer constant")
	}
	if len(relocs) != 0 {
		t.Fatalf("unexpected relocs: %+v", relocs)
	}
	if len(buf) != 2 || buf[0] != 0x25 || buf[1] != 0x00 {
		t.Fatalf("got bytes %x, want 2500", buf)
	}
}
