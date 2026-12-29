//go:build llgo && !darwin && !linux && !(windows && amd64) && !embedded && !wasm

package runtime

const ehReturnFlagEnabled = false
