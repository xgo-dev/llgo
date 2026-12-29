//go:build llgo && !freestanding && !(amd64 || arm64 || wasm)

package runtime

import (
	"internal/abi"
	"unsafe"
)

func rtReflectCallNativeC(fn, stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset uint32, regArgs *abi.RegArgs, info rtReflectSigInfo, retKind uint8) {
	_, _, _, _, _, _, _ = fn, stackArgs, stackArgsSize, stackRetOffset, regArgs, info, retKind
	gopanic(plainError("runtime.reflectcall: unsupported native C ABI target for reflection call"))
}
