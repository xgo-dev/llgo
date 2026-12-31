// DES/flate lazy-table regression fixture.
//
// The baremetal source patches replace crypto/des's static Feistel box
// (2,048 B) and compress/flate's static fixed-Huffman decoder (2,068 B) with
// heap allocations filled under sync.Once on first use. This fixture checks
// the standard DES test vector and decodes a fixed-Huffman DEFLATE stream,
// running both first-use paths from several goroutines so the Once
// publication path is exercised on the fiber scheduler.
package main

import (
	"bytes"
	"compress/flate"
	"crypto/des"
	"io"
	"sync"
)

const wantText = "hello fixed huffman table"

// Raw DEFLATE stream for wantText: BFINAL=1, BTYPE=01 (fixed Huffman).
var fixedDeflate = []byte{
	0xcb, 0x48, 0xcd, 0xc9, 0xc9, 0x57, 0x48, 0xcb,
	0xac, 0x48, 0x4d, 0x51, 0xc8, 0x28, 0x4d, 0x4b,
	0xcb, 0x4d, 0xcc, 0x53, 0x28, 0x49, 0x4c, 0xca,
	0x49, 0x05, 0x00,
}

func main() {
	key := []byte{0x13, 0x34, 0x57, 0x79, 0x9b, 0xbc, 0xdf, 0xf1}
	plain := []byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef}
	wantCipher := []byte{0x85, 0xe8, 0x13, 0x54, 0x0f, 0x0a, 0xb4, 0x05}

	const n = 4
	var wg sync.WaitGroup
	results := make(chan bool, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := des.NewCipher(key)
			if err != nil {
				results <- false
				return
			}
			out := make([]byte, 8)
			c.Encrypt(out, plain)
			back := make([]byte, 8)
			c.Decrypt(back, out)

			r := flate.NewReader(bytes.NewReader(fixedDeflate))
			text, err := io.ReadAll(r)
			r.Close()
			ok := bytes.Equal(out, wantCipher) &&
				bytes.Equal(back, plain) &&
				err == nil && string(text) == wantText
			results <- ok
		}()
	}
	wg.Wait()
	close(results)
	ok := true
	for r := range results {
		ok = ok && r
	}
	if !ok {
		println("desflate_lazy FAIL")
		return
	}
	println("desflate_lazy ok")
}
