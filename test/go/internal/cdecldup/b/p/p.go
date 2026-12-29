//go:build llgo

package p

// F is a native //llgo:cdecl function pointer type with the exact same
// short package name ("p") and type name ("F") as cdecldup/a/p.F.
//
//llgo:cdecl
type F func(int) int

func Impl(x int) int { return x + 200 }

//llgo:cdecl
type WidenS8Fn func(int8) int32

//llgo:cdecl
type WidenS16Fn func(int16) int32

//llgo:cdecl
type WidenU8Fn func(uint8) uint32

//llgo:cdecl
type AddF32Fn func(float32, float32) float32

//llgo:cdecl
type AddF64Fn func(float64, float64) float64

//llgo:link WidenS8 C.llgo_test_widen_s8
func WidenS8(x int8) int32 { panic("llgo:link") }

//llgo:link WidenS16 C.llgo_test_widen_s16
func WidenS16(x int16) int32 { panic("llgo:link") }

//llgo:link WidenU8 C.llgo_test_widen_u8
func WidenU8(x uint8) uint32 { panic("llgo:link") }

//llgo:link AddF32 C.llgo_test_add_f32
func AddF32(a, b float32) float32 { panic("llgo:link") }

//llgo:link AddF64 C.llgo_test_add_f64
func AddF64(a, b float64) float64 { panic("llgo:link") }
