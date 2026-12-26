//go:build llgo && (amd64 || 386 || arm64 || arm || ppc64 || ppc64le || riscv64) && !baremetal && go1.27 && !go1.28

package aes_test

import (
	"crypto/aes"
	"crypto/cipher"
	"testing"
)

func TestLLVMKernelDoesNotAllocate(t *testing.T) {
	block, err := aes.NewCipher(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16<<10)
	stream := cipher.NewCTR(block, make([]byte, 16))
	if got := testing.AllocsPerRun(100, func() {
		block.Encrypt(buf[:16], buf[:16])
		block.Decrypt(buf[:16], buf[:16])
		stream.XORKeyStream(buf, buf)
	}); got != 0 {
		t.Fatalf("AES kernels allocated %.0f objects per operation", got)
	}
}
