//go:build llgo && (embedded || wasm || (windows && !amd64))

package runtime

const ehReturnFlagEnabled = true
