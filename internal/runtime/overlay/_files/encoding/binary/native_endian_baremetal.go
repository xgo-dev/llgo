//go:build llgo && baremetal

// GOROOT selects native_endian_little.go / native_endian_big.go through an
// enumerated GOARCH list that has no riscv32 or xtensa entry. Both bare-metal
// targets are little-endian.

package binary

type nativeEndian struct {
	littleEndian
}

// NativeEndian is the native-endian implementation of [ByteOrder] and [AppendByteOrder].
var NativeEndian nativeEndian
