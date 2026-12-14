//go:build !go1.23

package sha256

// The Go 1.20–1.22 amd64 implementation uses AVX2 rounds whose indexed
// scratch stores Plan9Asm cannot model. Use the same generic implementation
// provided by those GOROOTs for architectures without an assembly block.
func block(dig *digest, p []byte) {
	blockGeneric(dig, p)
}
