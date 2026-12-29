//go:build llgo && !freestanding && !wasm

package runtime

func rtGetArgs() []string { return rtArgs }

func rtGetEnvs() []string { return rtEnvs }
