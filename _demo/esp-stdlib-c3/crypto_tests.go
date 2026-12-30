//go:build crypto

package main

import (
	"bytes"
	"crypto/hmac"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// testCrypto checks crypto/sha256, crypto/hmac and crypto/rand. It is a
// separate build variant because any crypto package pulls
// crypto/internal/fips140/drbg (Go's FIPS 140 module), whose static state
// is a 64 KiB .bss block: together with regexp/json it would leave too
// little GC heap on the C3.
func testCrypto() {
	h := sha256.Sum256([]byte("abc"))
	want := "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	sh := sha256.New()
	sh.Write([]byte("ab"))
	sh.Write([]byte("c"))
	check("crypto/sha256", hex.EncodeToString(h[:]) == want && bytes.Equal(sh.Sum(nil), h[:]),
		hex.EncodeToString(h[:8]))

	key := bytes.Repeat([]byte{0x0b}, 20)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("Hi There"))
	got := hex.EncodeToString(mac.Sum(nil))
	check("crypto/hmac", got == "b0344c61d8db38535ca8afceaf0bf12b881dc200c9833da726e9376c2e32cff7", got[:16])

	var rb, rb2 [32]byte
	n1, e1 := crand.Read(rb[:])
	n2, e2 := crand.Read(rb2[:])
	check("crypto/rand", n1 == 32 && n2 == 32 && e1 == nil && e2 == nil && rb != rb2 && rb != [32]byte{},
		fmt.Sprintf("n=%d,%d first=%s", n1, n2, hex.EncodeToString(rb[:8])))
}
