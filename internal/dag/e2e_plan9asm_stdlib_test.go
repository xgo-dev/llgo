package dag_test

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_Plan9Asm_StdlibCryptoAndBytealg compiles and runs Go stdlib packages
// backed by Plan 9 assembly (internal/bytealg, crypto/sha256, crypto/aes+gcm,
// crypto/ecdsa/nistec P256, hash/crc32) WITHOUT -tags purego, verifying exact
// runtime parity with stock Go.
func TestE2E_Plan9Asm_StdlibCryptoAndBytealg(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/p9stde2e\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/elliptic"
	"crypto/sha256"
	"fmt"
	"hash/crc32"
	"strings"
)

func main() {
	// 1. internal/bytealg Compare/Equal/IndexByte/Count (cmpbody<>, memeqbody<>).
	c1 := bytes.Compare([]byte("abc"), []byte("abd"))
	c2 := bytes.Compare([]byte("abc"), []byte("abc"))
	c3 := bytes.Compare([]byte("abd"), []byte("abc"))
	longA := bytes.Repeat([]byte("0123456789abcdef"), 16)
	longB := append([]byte(nil), longA...)
	longB[len(longB)-1] = 'z'
	c4 := bytes.Compare(longA, longB)
	eq := bytes.Equal(longA, longA) && !bytes.Equal(longA, longB)
	idx := bytes.IndexByte(longB, 'z')
	cnt := strings.Count(string(longA), "a")

	// 2. crypto/sha256 + hash/crc32 (IEEE + Castagnoli).
	h := sha256.Sum256(longA)
	ieee := crc32.ChecksumIEEE(longA)
	cast := crc32.Checksum(longA, crc32.MakeTable(crc32.Castagnoli))

	// 3. crypto/aes + GCM.
	key := make([]byte, 16)
	for i := range key {
		key[i] = byte(i + 1)
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		panic(err)
	}
	nonce := make([]byte, gcm.NonceSize())
	ct := gcm.Seal(nil, nonce, []byte("hello-gcm-plan9asm"), nil)
	pt, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		panic(err)
	}

	// 4. crypto/internal/fips140/nistec P256 (p256*Internal helpers).
	px, py := elliptic.P256().ScalarBaseMult([]byte{42})

	fmt.Printf("cmp=%d,%d,%d,%d eq=%t idx=%d cnt=%d sha=%x crc=%08x/%08x gcm=%s p256=%x/%x\n",
		c1, c2, c3, c4, eq, idx, cnt, h[:8], ieee, cast, string(pt), px.Bytes()[:8], py.Bytes()[:8])
}
`)

	want := runStockGoRunRaw(t, modDir)
	binPath := filepath.Join(t.TempDir(), "p9stde2e")
	res, err := drv.Build(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, ".")
	if err != nil {
		t.Fatalf("Build without -tags purego failed: %v", err)
	}
	got := runNativeBinaryRaw(t, res.OutputPath)
	if !bytes.Equal(got, want) {
		t.Fatalf("output mismatch vs stock Go:\ngot:  %q\nwant: %q", string(got), string(want))
	}
}
