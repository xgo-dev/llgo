package abi

import "unsafe"

// EncodeName encodes an immutable ABI metadata string with a leading uvarint
// byte length. An empty name encodes to the empty string; NewName and the
// compiler represent it as a nil *byte.
// Both the compiler and dynamic reflection constructors use this format so ABI
// descriptors store a single *byte instead of a two-word Go string header.
func EncodeName(s string) string {
	if s == "" {
		return ""
	}
	var hdr [10]byte
	n := putFieldLength(hdr[:], len(s))
	return string(hdr[:n]) + s
}

// NewName returns an encoded ABI name pointer for a runtime-constructed type.
func NewName(s string) *byte {
	if s == "" {
		return nil
	}
	return unsafe.StringData(EncodeName(s))
}

// DecodeName decodes an encoded ABI name pointer into a zero-copy Go string.
func DecodeName(p *byte) string {
	if p == nil {
		return ""
	}
	size, data := readFieldLength(p)
	return fieldString(data, size)
}

// NameEqual reports whether two encoded ABI names have identical contents.
// Empty names are canonically nil, and a non-nil zero-length encoding compares
// equal to nil for consistency with DecodeName.
func NameEqual(a, b *byte) bool {
	if a == b {
		return true
	}
	if a == nil {
		return DecodeName(b) == ""
	}
	if b == nil {
		return DecodeName(a) == ""
	}
	return DecodeName(a) == DecodeName(b)
}
