//go:build llgo && !freestanding && wasm

package runtime

func rtGetArgs() []string { return osWasmArgs() }

func rtGetEnvs() []string { return osWasmEnvs() }
