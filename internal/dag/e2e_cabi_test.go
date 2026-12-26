package dag_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

// TestE2E_NativeCABI_BidirectionalClangInterop compiles a real C unit together
// with a Go package via dag.Driver and verifies bidirectional Clang <-> LLGo C
// ABI interop at both -O0 and -O2:
//   - Go calling C (//go:linkname ... C.* and //llgo:link ... C.*)
//   - C calling exported Go functions (//export and //go:linkname ... C.*)
//   - Small, HFA, mixed, padded vs real-[4]byte, and >64B byval/sret structs (S72)
//   - Narrow signed/unsigned scalars (int8, uint8, int16, uint16, bool)
//   - //llgo:cdecl callbacks (package funcs, non-capturing closures, indirect C fn ptr)
//   - Nested C -> Go -> C -> Go callbacks with heap allocation and panic unwind across C
//   - Direct and indirect variadic C calls (float32->double and narrow int promotion)
//   - Shared external C global variable and //llgo:align 64 global alignment
func TestE2E_NativeCABI_BidirectionalClangInterop(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, sharedE2ECache(t))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/cabie2e\n\ngo 1.24\n")

	cSrc := `#include <stdint.h>
#include <stdarg.h>
#include <stdbool.h>

typedef struct { int32_t a, b; } S8;
typedef struct { int32_t a, b, c; } S12;
typedef struct { int64_t a, b; } S16;
typedef struct { int64_t a, b, c; } S24;
typedef struct { int64_t a, b, c, d; } S32;
typedef struct { int64_t v[9]; } S72;
typedef struct { float x, y, z; } Vec3;
typedef struct { double x, y; } Vec2d;
typedef struct { int32_t a; float b; } Mix8;
typedef struct { int64_t a; double b; } Mix16;
typedef struct { float a; double b; } PadFD;
typedef struct { float a; uint8_t pad[4]; double b; } RealPadFD;
typedef struct { double a; float b; } TrailDF;
typedef struct { double a; float b; uint8_t pad[4]; } RealTrailDF;

int32_t c_shared_counter = 100;

S8 c_transform_s8(S8 v, int32_t k) { return (S8){ v.a + k, v.b * k }; }
S12 c_transform_s12(S12 v, int32_t k) { return (S12){ v.a + k, v.b + 2*k, v.c + 3*k }; }
S16 c_transform_s16(S16 v, int64_t k) { return (S16){ v.a + k, v.b - k }; }
S24 c_transform_s24(S24 v, int64_t k) { return (S24){ v.a + k, v.b + 2*k, v.c + 3*k }; }
S32 c_transform_s32(S32 v, int64_t k) { return (S32){ v.a + k, v.b + 2*k, v.c + 3*k, v.d + 4*k }; }
S72 c_transform_s72(S72 in, int64_t delta) {
	S72 out;
	for (int i = 0; i < 9; i++) {
		out.v[i] = in.v[i] + delta * (i + 1);
		in.v[i] = -999999;
	}
	return out;
}
Vec3 c_transform_vec3(Vec3 v, float s) { return (Vec3){ v.x*s, v.y*s + 1.0f, v.z*s + 2.0f }; }
Vec2d c_transform_vec2d(Vec2d v, double dx, double dy) { return (Vec2d){ v.x + dx, v.y + dy }; }
Mix8 c_transform_mix8(Mix8 v, int32_t da, float db) { return (Mix8){ v.a + da, v.b + db }; }
Mix16 c_transform_mix16(Mix16 v, int64_t da, double db) { return (Mix16){ v.a + da, v.b + db }; }
PadFD c_transform_padfd(PadFD v, float da, double db) { return (PadFD){ v.a + da, v.b + db }; }
RealPadFD c_transform_realpadfd(RealPadFD v, float da, double db) {
	return (RealPadFD){ v.a + da, { (uint8_t)(v.pad[0]+1), (uint8_t)(v.pad[1]+2), (uint8_t)(v.pad[2]+3), (uint8_t)(v.pad[3]+4) }, v.b + db };
}
TrailDF c_transform_traildf(TrailDF v, double da, float db) { return (TrailDF){ v.a + da, v.b + db }; }
RealTrailDF c_transform_realtraildf(RealTrailDF v, double da, float db) {
	return (RealTrailDF){ v.a + da, v.b + db, { (uint8_t)(v.pad[0]+1), (uint8_t)(v.pad[1]+1), (uint8_t)(v.pad[2]+1), (uint8_t)(v.pad[3]+1) } };
}
int8_t c_add_i8(int8_t a, int8_t b) { return (int8_t)(a + b); }
uint8_t c_add_u8(uint8_t a, uint8_t b) { return (uint8_t)(a + b); }
int16_t c_add_i16(int16_t a, int16_t b) { return (int16_t)(a + b); }
uint16_t c_add_u16(uint16_t a, uint16_t b) { return (uint16_t)(a + b); }
bool c_xor_bool(bool a, bool b) { return a != b; }

typedef S24 (*s24_fn)(S24, int64_t);
s24_fn c_get_s24_fn(void) { return c_transform_s24; }

extern S8 go_export_s8(S8 v);
extern S12 go_export_s12(S12 v);
extern S16 go_export_s16(S16 v);
extern S24 go_export_s24(S24 v);
extern S32 go_export_s32(S32 v);
extern S72 go_export_s72(S72 in, int64_t delta);
extern Vec3 go_export_vec3(Vec3 v);
extern Vec2d go_export_vec2d(Vec2d v);
extern Mix8 go_export_mix8(Mix8 v);
extern Mix16 go_export_mix16(Mix16 v);
extern Vec3 go_link_export_vec3(Vec3 v);
extern PadFD go_export_padfd(PadFD v);
extern RealPadFD go_export_realpadfd(RealPadFD v);
extern int8_t go_export_i8(int8_t a, int8_t b);
extern uint8_t go_export_u8(uint8_t a, uint8_t b);
extern int16_t go_export_i16(int16_t a, int16_t b);
extern uint16_t go_export_u16(uint16_t a, uint16_t b);
extern bool go_export_bool(bool a, bool b);

int32_t c_call_all_go_exports(void) {
	S8 r8 = go_export_s8((S8){10, 20});
	if (r8.a != 15 || r8.b != 40) return 1;
	S12 r12 = go_export_s12((S12){1, 2, 3});
	if (r12.a != 11 || r12.b != 22 || r12.c != 33) return 2;
	S16 r16 = go_export_s16((S16){100, 200});
	if (r16.a != 107 || r16.b != 193) return 3;
	S24 r24 = go_export_s24((S24){10, 20, 30});
	if (r24.a != 11 || r24.b != 22 || r24.c != 33) return 4;
	S32 r32 = go_export_s32((S32){1, 2, 3, 4});
	if (r32.a != 11 || r32.b != 22 || r32.c != 33 || r32.d != 44) return 5;
	Vec3 rv3 = go_export_vec3((Vec3){2.0f, 3.0f, 4.0f});
	if (rv3.x != 4.0f || rv3.y != 7.0f || rv3.z != 10.0f) return 6;
	Vec3 rlv3 = go_link_export_vec3((Vec3){1.0f, 2.0f, 3.0f});
	if (rlv3.x != 11.0f || rlv3.y != 22.0f || rlv3.z != 33.0f) return 10;
	Vec2d rv2 = go_export_vec2d((Vec2d){1.5, 2.5});
	if (rv2.x != 3.5 || rv2.y != 6.5) return 7;
	Mix8 rm8 = go_export_mix8((Mix8){7, 1.25f});
	if (rm8.a != 14 || rm8.b != 3.75f) return 8;
	Mix16 rm16 = go_export_mix16((Mix16){42, 3.5});
	if (rm16.a != 50 || rm16.b != 7.0) return 9;
	PadFD rpf = go_export_padfd((PadFD){1.5f, 2.25});
	if (rpf.a != 3.5f || rpf.b != 6.25) return 11;
	RealPadFD rrpf = go_export_realpadfd((RealPadFD){2.5f, {10, 20, 30, 40}, 8.75});
	if (rrpf.a != 4.5f || rrpf.pad[0] != 11 || rrpf.pad[3] != 41 || rrpf.b != 12.75) return 12;
	if ((int)go_export_i8(-20, -15) != -35 || (int)go_export_u8(200, 50) != 250) return 13;
	if ((int)go_export_i16(-1000, -234) != -1234 || (int)go_export_u16(40000, 20000) != 60000) return 14;
	if (go_export_bool(true, false) != true || go_export_bool(true, true) != false) return 15;
	S72 orig;
	for (int i = 0; i < 9; i++) orig.v[i] = (i + 1) * 10;
	S72 r72 = go_export_s72(orig, 3);
	for (int i = 0; i < 9; i++) {
		if (orig.v[i] != (i + 1) * 10 || r72.v[i] != (i + 1) * 10 + 3) return 20 + i;
	}
	c_shared_counter += 23;
	return 0;
}

typedef Vec3 (*vec3_cb)(Vec3, float);
typedef S24 (*s24_cb)(S24, int64_t);
typedef Mix16 (*mix16_cb)(Mix16, int64_t);
int32_t c_invoke_callbacks(vec3_cb cb_vec3, s24_cb cb_s24, mix16_cb cb_mix16) {
	Vec3 v = cb_vec3((Vec3){1.0f, 2.0f, 3.0f}, 4.0f);
	if (v.x != 4.0f || v.y != 8.0f || v.z != 12.0f) return 101;
	S24 s = cb_s24((S24){5, 6, 7}, 10);
	if (s.a != 15 || s.b != 26 || s.c != 37) return 102;
	Mix16 m = cb_mix16((Mix16){100, 1.5}, 5);
	if (m.a != 105 || m.b != 6.5) return 103;
	return 0;
}

typedef int64_t (*nest_cb)(int64_t);
int64_t c_nest_inner(nest_cb cb, int64_t x) { return cb(x + 10) + 1; }
int64_t c_nest_outer(nest_cb cb, int64_t x) { return cb(x + 100) + 2; }

typedef int32_t (*panic_cb)(int32_t);
int32_t c_invoke_panicking_cb(panic_cb cb, int32_t x) { return cb(x) + 1; }

int64_t c_var_check(int32_t tag, ...) {
	va_list ap;
	va_start(ap, tag);
	double f = va_arg(ap, double);
	int a_i8 = va_arg(ap, int);
	int a_u8 = va_arg(ap, int);
	int a_i16 = va_arg(ap, int);
	int a_u16 = va_arg(ap, int);
	int a_bool = va_arg(ap, int);
	va_end(ap);
	if (tag != 7 || f < 2.24 || f > 2.26 || a_i8 != -5 || a_u8 != 250 || a_i16 != -1234 || a_u16 != 60000 || a_bool != 1) return -1;
	return (int64_t)tag + a_i8 + a_u8 + a_i16 + a_u16 + a_bool;
}
typedef int64_t (*var_check_fn)(int32_t, ...);
var_check_fn c_get_var_check_fn(void) { return c_var_check; }
`
	writeTestFile(t, modDir, "cabi_helper.c", cSrc)

	goSrc := `package main

import (
	"structs"
	"unsafe"
)

type S8 struct { _ structs.HostLayout; A, B int32 }
type S12 struct { _ structs.HostLayout; A, B, C int32 }
type S16 struct { _ structs.HostLayout; A, B int64 }
type S24 struct { _ structs.HostLayout; A, B, C int64 }
type S32 struct { _ structs.HostLayout; A, B, C, D int64 }
type S72 struct { _ structs.HostLayout; V [9]int64 }
type Vec3 struct { _ structs.HostLayout; X, Y, Z float32 }
type Vec2d struct { _ structs.HostLayout; X, Y float64 }
type Mix8 struct { _ structs.HostLayout; A int32; B float32 }
type Mix16 struct { _ structs.HostLayout; A int64; B float64 }
type PadFD struct { _ structs.HostLayout; A float32; B float64 }
type RealPadFD struct { _ structs.HostLayout; A float32; Pad [4]byte; B float64 }
type TrailDF struct { _ structs.HostLayout; A float64; B float32 }
type RealTrailDF struct { _ structs.HostLayout; A float64; B float32; Pad [4]byte }

//llgo:cdecl
type S24Fn func(S24, int64) S24
//llgo:cdecl
type Vec3Cb func(Vec3, float32) Vec3
//llgo:cdecl
type Mix16Cb func(Mix16, int64) Mix16
//llgo:cdecl
type NestCb func(int64) int64
//llgo:cdecl
type PanicCb func(int32) int32
//llgo:cdecl
type VarCheckFn func(tag int32, __llgo_va_list ...any) int64

//go:linkname cSharedCounter C.c_shared_counter
var cSharedCounter int32

//llgo:align 64
var alignedBuf [64]byte

//llgo:link cTransformS8 C.c_transform_s8
func cTransformS8(v S8, k int32) S8 { panic("linked to C") }
//go:linkname cTransformS12 C.c_transform_s12
func cTransformS12(v S12, k int32) S12
//go:linkname cTransformS16 C.c_transform_s16
func cTransformS16(v S16, k int64) S16
//go:linkname cTransformS24 C.c_transform_s24
func cTransformS24(v S24, k int64) S24
//go:linkname cTransformS32 C.c_transform_s32
func cTransformS32(v S32, k int64) S32
//go:linkname cTransformS72 C.c_transform_s72
func cTransformS72(in S72, delta int64) S72
//go:linkname cTransformVec3 C.c_transform_vec3
func cTransformVec3(v Vec3, scale float32) Vec3
//go:linkname cTransformVec2d C.c_transform_vec2d
func cTransformVec2d(v Vec2d, dx, dy float64) Vec2d
//go:linkname cTransformMix8 C.c_transform_mix8
func cTransformMix8(v Mix8, da int32, db float32) Mix8
//go:linkname cTransformMix16 C.c_transform_mix16
func cTransformMix16(v Mix16, da int64, db float64) Mix16
//go:linkname cTransformPadFD C.c_transform_padfd
func cTransformPadFD(v PadFD, da float32, db float64) PadFD
//go:linkname cTransformRealPadFD C.c_transform_realpadfd
func cTransformRealPadFD(v RealPadFD, da float32, db float64) RealPadFD
//go:linkname cTransformTrailDF C.c_transform_traildf
func cTransformTrailDF(v TrailDF, da float64, db float32) TrailDF
//go:linkname cTransformRealTrailDF C.c_transform_realtraildf
func cTransformRealTrailDF(v RealTrailDF, da float64, db float32) RealTrailDF
//go:linkname cAddI8 C.c_add_i8
func cAddI8(a, b int8) int8
//go:linkname cAddU8 C.c_add_u8
func cAddU8(a, b uint8) uint8
//go:linkname cAddI16 C.c_add_i16
func cAddI16(a, b int16) int16
//go:linkname cAddU16 C.c_add_u16
func cAddU16(a, b uint16) uint16
//go:linkname cXorBool C.c_xor_bool
func cXorBool(a, b bool) bool
//go:linkname cGetS24Fn C.c_get_s24_fn
func cGetS24Fn() S24Fn
//go:linkname cCallAllGoExports C.c_call_all_go_exports
func cCallAllGoExports() int32
//go:linkname cInvokeCallbacks C.c_invoke_callbacks
func cInvokeCallbacks(cbVec3 Vec3Cb, cbS24 S24Fn, cbMix16 Mix16Cb) int32
//go:linkname cNestInner C.c_nest_inner
func cNestInner(cb NestCb, x int64) int64
//go:linkname cNestOuter C.c_nest_outer
func cNestOuter(cb NestCb, x int64) int64
//go:linkname cInvokePanickingCb C.c_invoke_panicking_cb
func cInvokePanickingCb(cb PanicCb, x int32) int32
//llgo:link cVarCheck C.c_var_check
func cVarCheck(tag int32, __llgo_va_list ...any) int64 { return 0 }
//go:linkname cGetVarCheckFn C.c_get_var_check_fn
func cGetVarCheckFn() VarCheckFn

//export go_export_s8
func GoExportS8(v S8) S8 { return S8{A: v.A + 5, B: v.B * 2} }
//export go_export_s12
func GoExportS12(v S12) S12 { return S12{A: v.A + 10, B: v.B + 20, C: v.C + 30} }
//export go_export_s16
func GoExportS16(v S16) S16 { return S16{A: v.A + 7, B: v.B - 7} }
//export go_export_s24
func GoExportS24(v S24) S24 { return S24{A: v.A + 1, B: v.B + 2, C: v.C + 3} }
//export go_export_s32
func GoExportS32(v S32) S32 { return S32{A: v.A + 10, B: v.B + 20, C: v.C + 30, D: v.D + 40} }
//export go_export_s72
func GoExportS72(in S72, delta int64) S72 {
	out := in
	for i := range 9 {
		out.V[i] = in.V[i] + delta
		in.V[i] = -777777
	}
	return out
}
//export go_export_vec3
func GoExportVec3(v Vec3) Vec3 { return Vec3{X: v.X * 2, Y: v.Y*2 + 1, Z: v.Z*2 + 2} }
//export go_export_vec2d
func GoExportVec2d(v Vec2d) Vec2d { return Vec2d{X: v.X + 2, Y: v.Y + 4} }
//export go_export_mix8
func GoExportMix8(v Mix8) Mix8 { return Mix8{A: v.A * 2, B: v.B * 3} }
//export go_export_mix16
func GoExportMix16(v Mix16) Mix16 { return Mix16{A: v.A + 8, B: v.B * 2} }
//export go_export_padfd
func GoExportPadFD(v PadFD) PadFD { return PadFD{A: v.A + 2.0, B: v.B + 4.0} }
//export go_export_realpadfd
func GoExportRealPadFD(v RealPadFD) RealPadFD {
	return RealPadFD{A: v.A + 2.0, Pad: [4]byte{v.Pad[0] + 1, v.Pad[1] + 1, v.Pad[2] + 1, v.Pad[3] + 1}, B: v.B + 4.0}
}
//export go_export_i8
func GoExportI8(a, b int8) int8 { return a + b }
//export go_export_u8
func GoExportU8(a, b uint8) uint8 { return a + b }
//export go_export_i16
func GoExportI16(a, b int16) int16 { return a + b }
//export go_export_u16
func GoExportU16(a, b uint16) uint16 { return a + b }
//export go_export_bool
func GoExportBool(a, b bool) bool { return a != b }
//go:linkname goLinkExportVec3 C.go_link_export_vec3
func goLinkExportVec3(v Vec3) Vec3 { return Vec3{X: v.X + 10, Y: v.Y + 20, Z: v.Z + 30} }

func goVec3Callback(v Vec3, s float32) Vec3 { return Vec3{X: v.X * s, Y: v.Y * s, Z: v.Z * s} }
func goS24Callback(v S24, k int64) S24      { return S24{A: v.A + k, B: v.B + 2*k, C: v.C + 3*k} }
func goInnerCb(x int64) int64               { buf := make([]int64, 4); buf[0] = x * 2; return buf[0] }
func goOuterCb(x int64) int64               { return cNestInner(NestCb(goInnerCb), x) + 5 }
func goPanicCb(x int32) int32 {
	if x > 0 {
		panic("boom-across-c")
	}
	return x + 42
}

func runRecoverAcrossC() (recovered string) {
	defer func() {
		if r := recover(); r != nil {
			if s, ok := r.(string); ok {
				recovered = s
			}
		}
	}()
	_ = cInvokePanickingCb(PanicCb(goPanicCb), 1)
	return "no-panic"
}

func main() {
	if r8 := cTransformS8(S8{A: 3, B: 4}, 5); r8.A != 8 || r8.B != 20 { panic("S8") }
	if r12 := cTransformS12(S12{A: 1, B: 2, C: 3}, 10); r12.A != 11 || r12.B != 22 || r12.C != 33 { panic("S12") }
	if r16 := cTransformS16(S16{A: 50, B: 60}, 7); r16.A != 57 || r16.B != 53 { panic("S16") }
	if r24 := cTransformS24(S24{A: 100, B: 200, C: 300}, 5); r24.A != 105 || r24.B != 210 || r24.C != 315 { panic("S24") }
	if r32 := cTransformS32(S32{A: 10, B: 20, C: 30, D: 40}, 2); r32.A != 12 || r32.D != 48 { panic("S32") }
	orig72 := S72{V: [9]int64{1, 2, 3, 4, 5, 6, 7, 8, 9}}
	out72 := cTransformS72(orig72, 10)
	for i := range 9 {
		if orig72.V[i] != int64(i+1) || out72.V[i] != int64(i+1)+10*int64(i+1) { panic("S72") }
	}
	if rv3 := cTransformVec3(Vec3{X: 1.5, Y: 2.5, Z: 3.5}, 2.0); rv3.X != 3.0 || rv3.Y != 6.0 || rv3.Z != 9.0 { panic("Vec3") }
	if rv2 := cTransformVec2d(Vec2d{X: 10.25, Y: 20.5}, 0.75, 1.5); rv2.X != 11.0 || rv2.Y != 22.0 { panic("Vec2d") }
	if rm8 := cTransformMix8(Mix8{A: 9, B: 2.5}, 3, 1.5); rm8.A != 12 || rm8.B != 4.0 { panic("Mix8") }
	if rm16 := cTransformMix16(Mix16{A: 1000, B: 1.25}, 24, 2.75); rm16.A != 1024 || rm16.B != 4.0 { panic("Mix16") }
	if rpf := cTransformPadFD(PadFD{A: 1.25, B: 10.5}, 0.75, 2.5); rpf.A != 2.0 || rpf.B != 13.0 { panic("PadFD") }
	if rrpf := cTransformRealPadFD(RealPadFD{A: 1.25, Pad: [4]byte{1, 2, 3, 4}, B: 10.5}, 0.75, 2.5); rrpf.A != 2.0 || rrpf.B != 13.0 || rrpf.Pad != [4]byte{2, 4, 6, 8} { panic("RealPadFD") }
	if rtf := cTransformTrailDF(TrailDF{A: 3.5, B: 1.5}, 1.5, 2.5); rtf.A != 5.0 || rtf.B != 4.0 { panic("TrailDF") }
	if rrtf := cTransformRealTrailDF(RealTrailDF{A: 3.5, B: 1.5, Pad: [4]byte{5, 6, 7, 8}}, 1.5, 2.5); rrtf.A != 5.0 || rrtf.B != 4.0 || rrtf.Pad != [4]byte{6, 7, 8, 9} { panic("RealTrailDF") }
	if cAddI8(-20, -15) != -35 || cAddU8(200, 50) != 250 || cAddI16(-1000, -234) != -1234 || cAddU16(40000, 20000) != 60000 || !cXorBool(true, false) || cXorBool(true, true) {
		panic("narrow")
	}
	if rInd := cGetS24Fn()(S24{A: 1, B: 2, C: 3}, 10); rInd.A != 11 || rInd.B != 22 || rInd.C != 33 { panic("indirect S24") }
	if cSharedCounter != 100 { panic("initial counter") }
	cSharedCounter = 200
	if rc := cCallAllGoExports(); rc != 0 { println("exports rc:", rc); panic("exports") }
	if cSharedCounter != 223 { panic("updated counter") }
	var goExpFn func(Vec3) Vec3 = GoExportVec3
	if GoExportVec3(Vec3{X: 1, Y: 2, Z: 3}).Z != 8.0 || goExpFn(Vec3{X: 3, Y: 4, Z: 5}).Z != 12.0 { panic("go export call") }
	cbMix := Mix16Cb(func(v Mix16, k int64) Mix16 { return Mix16{A: v.A + k, B: v.B + float64(k)} })
	if rc := cInvokeCallbacks(Vec3Cb(goVec3Callback), S24Fn(goS24Callback), cbMix); rc != 0 { println("cb rc:", rc); panic("cb") }
	if cNestOuter(NestCb(goOuterCb), 5) != 238 { panic("nested cb") }
	if runRecoverAcrossC() != "boom-across-c" || cInvokePanickingCb(PanicCb(goPanicCb), 0) != 43 { panic("unwind across C") }
	const wantVar = int64(7 - 5 + 250 - 1234 + 60000 + 1)
	if cVarCheck(7, float32(2.25), int8(-5), uint8(250), int16(-1234), uint16(60000), true) != wantVar { panic("direct vararg") }
	if cGetVarCheckFn()(7, float32(2.25), int8(-5), uint8(250), int16(-1234), uint16(60000), true) != wantVar { panic("indirect vararg") }
	if uintptr(unsafe.Pointer(&alignedBuf[0]))%64 != 0 { panic("align 64") }
	println("CABI_E2E_OK", cSharedCounter, wantVar)
}
`
	writeTestFile(t, modDir, "main.go", goSrc)

	for _, opt := range []build.OptLevel{build.OptO0, build.OptO2} {
		optName := "O0"
		if opt == build.OptO2 {
			optName = "O2"
		}
		t.Run(optName, func(t *testing.T) {
			binPath := filepath.Join(t.TempDir(), "cabie2e_"+optName)
			res, err := drv.Build(context.Background(), build.Config{
				Dir:        modDir,
				OutputPath: binPath,
				Target:     spec,
				Mode:       build.ModeExe,
				OptLevel:   opt,
				GCProfile:  "precise",
				CoroMode:   "stackless",
			}, ".")
			if err != nil {
				t.Fatalf("Build(%s/%s %s) failed: %v", runtime.GOOS, runtime.GOARCH, optName, err)
			}
			if got := runNativeBinary(t, res.OutputPath); !strings.Contains(got, "CABI_E2E_OK 223 59019") {
				t.Fatalf("unexpected binary output (%s): %q", optName, got)
			}
		})
	}
}

func TestE2E_NativeSiblingOverlayOverrideAndOverlayOnly(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, sharedE2ECache(t))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/cabiov\n\ngo 1.24\n")
	writeTestFile(t, modDir, "vals.h", "#define OV_BIAS 1\n")
	writeTestFile(t, modDir, "disk.c", "#include \"vals.h\"\n#include <stdint.h>\nint32_t c_from_disk(int32_t x) { return x + OV_BIAS; }\n")
	writeTestFile(t, modDir, "main.go", `package main

//go:linkname cFromDisk C.c_from_disk
func cFromDisk(x int32) int32
//go:linkname cOnlyOverlay C.c_only_overlay
func cOnlyOverlay(x int32) int32

func main() { println("OV_OK", cFromDisk(10), cOnlyOverlay(5)) }
`)
	overlay := map[string][]byte{
		filepath.Join(modDir, "vals.h"):         []byte("#define OV_BIAS 100\n"),
		filepath.Join(modDir, "overlay_only.c"): []byte("#include \"vals.h\"\n#include <stdint.h>\nint32_t c_only_overlay(int32_t x) { return x * 2 + OV_BIAS; }\n"),
	}
	res, err := drv.Build(context.Background(), build.Config{
		Dir: modDir, OutputPath: filepath.Join(t.TempDir(), "cabiov"), Target: spec,
		Mode: build.ModeExe, OptLevel: build.OptO2, GCProfile: "precise", CoroMode: "stackless", Overlay: overlay,
	}, ".")
	if err != nil {
		t.Fatalf("Build with native overlay failed: %v", err)
	}
	if got := runNativeBinary(t, res.OutputPath); !strings.Contains(got, "OV_OK 110 110") {
		t.Fatalf("expected OV_OK 110 110, got: %q", got)
	}
}

// TestE2E_CGoDirectABIAndWarmCache verifies import "C" direct ABI, os.Setenv
// propagation to C.getenv, package-level type C non-shadowing, defer C.f, and
// warm rebuild cache hit.
func TestE2E_CGoDirectABIAndWarmCache(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/cgodemo\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

/*
#include <stdlib.h>
#include <stdio.h>

static int add_scaled(int a, int b) { return a*10 + b; }
static int bump_c(int *p) { *p += 7; return *p; }
*/
import "C"

import (
	"os"
	"unsafe"
)

type C struct{ Tag int }

func checkDeferC() int {
	x := C.int(35)
	defer C.bump_c(&x)
	return int(C.bump_c(&x))
}

func main() {
	cs := C.CString("hello-cgo-direct-abi")
	C.puts(cs)
	rt := C.GoString(cs)
	C.free(unsafe.Pointer(cs))

	var local C
	local.Tag = 9
	const key = "LLGO_CGO_ENV_CHECK"
	if err := os.Setenv(key, "ok-env"); err != nil {
		panic(err)
	}
	ckey := C.CString(key)
	defer C.free(unsafe.Pointer(ckey))
	v1 := C.GoString(C.getenv(ckey))
	_ = os.Unsetenv(key)
	v2 := C.getenv(ckey) == nil

	println("abs:", C.abs(-42), "scaled:", C.add_scaled(3, 7), "rt:", rt, "env:", v1, v2, "def:", checkDeferC(), "tag:", local.Tag)
}
`)
	cfg := build.Config{
		Dir: modDir, OutputPath: filepath.Join(t.TempDir(), "cgodemo"), Target: spec,
		OptLevel: build.OptO2, GCProfile: "precise", CoroMode: "stackless",
	}
	resCold, _, err := drv.BuildWithMetrics(context.Background(), cfg, ".")
	if err != nil {
		t.Fatalf("cold CGo BuildWithMetrics failed: %v", err)
	}
	wantOut := "hello-cgo-direct-abi"
	wantErr := "abs: 42 scaled: 37 rt: hello-cgo-direct-abi env: ok-env true def: 42 tag: 9"
	if gotOut, gotErr := runNativeBinaryStreams(t, resCold.OutputPath); gotOut != wantOut || gotErr != wantErr {
		t.Fatalf("CGo output mismatch:\ngot  (%q, %q)\nwant (%q, %q)", gotOut, gotErr, wantOut, wantErr)
	}
	resWarm, mWarm, err := drv.BuildWithMetrics(context.Background(), cfg, ".")
	if err != nil {
		t.Fatalf("warm CGo BuildWithMetrics failed: %v", err)
	}
	if !mWarm.PlanCacheHit || mWarm.CGUsRebuilt != 0 || mWarm.Relinked {
		t.Fatalf("warm CGo rebuild expected cache hit, got %+v", mWarm)
	}
	if wOut, wErr := runNativeBinaryStreams(t, resWarm.OutputPath); wOut != wantOut || wErr != wantErr {
		t.Fatalf("warm CGo output mismatch: (%q, %q)", wOut, wErr)
	}
}

type captureIRBackend struct {
	mu      sync.Mutex
	realBE  *llvm.Backend
	irByCGU map[string]string
}

func (b *captureIRBackend) ID() string            { return "capture-ir" }
func (b *captureIRBackend) Fingerprint() [32]byte { return sha256.Sum256([]byte("capture-ir-v1")) }
func (b *captureIRBackend) Close() error          { return nil }
func (b *captureIRBackend) CompileCGU(cgu *lir.CGU, opts backend.Options) (*backend.CompileOutput, error) {
	var ir string
	var err error
	if b.realBE != nil {
		irOpts := opts
		irOpts.EmitIR, irOpts.EmitObject, irOpts.EmitBitcode = true, false, false
		out, cerr := b.realBE.CompileCGU(cgu, irOpts)
		if cerr != nil {
			return nil, cerr
		}
		ir = out.IR
	} else if ir, err = llvm.EmitIR(cgu, opts); err != nil {
		return nil, err
	}
	b.mu.Lock()
	if b.irByCGU == nil {
		b.irByCGU = make(map[string]string)
	}
	b.irByCGU[cgu.ID] = ir
	b.mu.Unlock()
	return &backend.CompileOutput{IR: ir, Object: []byte("stub")}, nil
}

// TestE2E_Win32StdcallDirectiveEndToEndIRAndASM compiles //llgo:stdcall and
// //export for windows/386 (i686-pc-windows-msvc) and checks x86_stdcallcc IR
// and Clang Win32 mangled assembly.
func TestE2E_Win32StdcallDirectiveEndToEndIRAndASM(t *testing.T) {
	clangPath, err := exec.LookPath("clang")
	if err != nil {
		t.Skip("clang not found in PATH")
	}

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/win32std\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import "structs"

type S8 struct { _ structs.HostLayout; A, B int32 }
type S24 struct { _ structs.HostLayout; A, B, C int64 }

//llgo:stdcall
//export WinAdd
func WinAdd(a, b int32) int32 { return a + b }

//llgo:stdcall
//export WinEchoS8
func WinEchoS8(k int32, v S8) S8 { return S8{A: v.A + k, B: v.B + k} }

//llgo:stdcall
//export WinEchoS24
func WinEchoS24(v S24) S24 { return v }

func main() {}
`)
	win32 := &target.Spec{GOOS: "windows", GOARCH: "386", Triple: "i686-pc-windows-msvc"}
	realBE, err := llvm.New(llvm.Config{ClangPath: clangPath})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer realBE.Close()
	capBE := &captureIRBackend{realBE: realBE}
	drv, err := dag.NewDriver(dag.DriverConfig{
		Backend: capBE, CacheDir: filepath.Join(t.TempDir(), "cache"), ClangPath: clangPath,
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	_, buildErr := drv.Build(context.Background(), build.Config{
		Dir: modDir, OutputPath: filepath.Join(t.TempDir(), "win32std.exe"), Target: win32,
		Mode: build.ModeExe, OptLevel: build.OptO0, GCProfile: "precise", CoroMode: "stackless",
	}, ".")

	var ir string
	for id, text := range capBE.irByCGU {
		if strings.Contains(id, "win32std") || strings.Contains(text, "@WinAdd") {
			ir = text
			break
		}
	}
	if ir == "" {
		t.Fatalf("failed to capture win32std LLVM IR (buildErr=%v)", buildErr)
	}
	for _, want := range []string{
		`define x86_stdcallcc i32 @WinAdd(i32 %p0, i32 %p1)`,
		`define x86_stdcallcc i64 @WinEchoS8(i32 %p0, ptr byval([8 x i8]) align 4 %p1)`,
		`define x86_stdcallcc void @WinEchoS24(ptr sret([24 x i8]) align 8 %p0, ptr byval([24 x i8]) align 4 %p1)`,
	} {
		if !strings.Contains(ir, want) {
			t.Fatalf("Win32 stdcall IR missing %q:\n%s", want, ir)
		}
	}

	cmd := exec.Command(clangPath, "--target=i686-pc-windows-msvc", "-O2", "-x", "ir", "-", "-S", "-o", "-")
	cmd.Stdin = strings.NewReader(ir)
	var asmBuf, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &asmBuf, &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("clang i686-pc-windows-msvc -S failed: %v\n%s", err, errBuf.String())
	}
	for _, want := range []string{`_WinAdd@8:`, `_WinEchoS8@12:`, `_WinEchoS24@24:`} {
		if !strings.Contains(asmBuf.String(), want) {
			t.Fatalf("Win32 stdcall ASM missing %q:\n%s", want, asmBuf.String())
		}
	}
}
