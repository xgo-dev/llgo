//go:build llgo && !freestanding && go1.27

package runtime

// Go 1.27+ GOROOT src/runtime/utf8.go decoderune uses uint indices.
func rtDecodeRune(s string, pos int) (rune, int) {
	r, next := decoderune(s, uint(pos))
	return r, int(next)
}
