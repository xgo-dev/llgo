//go:build llgo && wasm && (wasip1 || (js && !llgo.wasm.reflect.libffi)) && !llgo.wasm.emscripten.memory64

package wasmexportabi

import (
	"reflect"
	"testing"
)

func TestWasmReflectSetGoCallbackIncompatibleABI(t *testing.T) {
	defer func() {
		if got := recover(); got != "reflect.Set: C callback with a different ABI must be a direct function reference" {
			t.Fatalf("setting an incompatible Go uintptr entry panicked with %v", got)
		}
	}()
	var fn nativeWordText
	reflect.ValueOf(&fn).Elem().Set(reflect.ValueOf(wordText))
}
