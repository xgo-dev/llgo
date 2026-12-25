//go:build llgo && !freestanding && !go1.27

package runtime

// Go 1.24-1.26 GOROOT src/runtime/utf8.go decoderune uses int indices.
func rtDecodeRune(s string, pos int) (rune, int) {
	return decoderune(s, pos)
}
