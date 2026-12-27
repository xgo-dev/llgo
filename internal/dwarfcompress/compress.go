// Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
// Licensed under the Apache License, Version 2.0.

// Package dwarfcompress compresses DWARF debug sections in linked native
// binaries and debug artifacts using Go standard library codecs.
//
// Supported formats:
//   - ELF32 and ELF64 executables and shared objects (SHF_COMPRESSED / zlib)
//   - Thin 64-bit Mach-O dSYMs (GNU ZLIB __zdebug_* sections)
//   - PE32 and PE32+ images (GNU ZLIB .zdebug_* sections)
package dwarfcompress

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"
)

// Algorithm identifies a DWARF section compression algorithm.
type Algorithm string

const (
	// AlgorithmZlib encodes DWARF sections with standard zlib compression:
	// ELF SHF_COMPRESSED (ELFCOMPRESS_ZLIB) and GNU ZLIB headers for Mach-O
	// dSYMs and PE images.
	AlgorithmZlib Algorithm = "zlib"

	// AlgorithmZstd is reserved for future ELFCOMPRESS_ZSTD support.
	AlgorithmZstd Algorithm = "zstd"
)

// ErrUnsupportedAlgorithm is returned when Options.Algorithm is not supported.
var ErrUnsupportedAlgorithm = errors.New("unsupported DWARF compression algorithm")

// Options configures DWARF section compression.
type Options struct {
	// Algorithm selects the compression codec. An empty value defaults to AlgorithmZlib.
	Algorithm Algorithm

	// Level selects the zlib compression level (1..9, or 0 / zlib.DefaultCompression
	// for default compression, or zlib.HuffmanOnly).
	Level int
}

// Compress returns a new artifact with compressible DWARF sections compressed
// using default zlib settings. Already compressed sections and sections which
// would grow are left alone. The input is never modified, including on error.
func Compress(raw []byte) ([]byte, error) {
	return CompressWithOptions(raw, Options{Algorithm: AlgorithmZlib})
}

// CompressWithOptions returns a new artifact with compressible DWARF sections
// compressed according to opts. Already compressed sections and sections which
// would grow are left alone. The input is never modified, including on error.
func CompressWithOptions(raw []byte, opts Options) ([]byte, error) {
	alg := opts.Algorithm
	if alg == "" {
		alg = AlgorithmZlib
	}
	if alg != AlgorithmZlib {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedAlgorithm, alg)
	}
	level := opts.Level
	if level == 0 {
		level = zlib.DefaultCompression
	}
	if level < zlib.HuffmanOnly || level > zlib.BestCompression {
		return nil, fmt.Errorf("invalid zlib compression level %d", opts.Level)
	}
	if len(raw) >= 4 && string(raw[:4]) == "\x7fELF" {
		return compressELF(raw, level)
	}
	if len(raw) >= 2 && string(raw[:2]) == "MZ" {
		return compressPE(raw, level)
	}
	if len(raw) >= 4 && binary.LittleEndian.Uint32(raw) == 0xfeedfacf {
		return compressMachO(raw, level)
	}
	return nil, fmt.Errorf("DWARF compression requires an ELF binary, a PE image, or a thin 64-bit Mach-O dSYM")
}

// zlibPayload returns raw zlib-compressed bytes for data at the validated level.
func zlibPayload(data []byte, level int) ([]byte, error) {
	var out bytes.Buffer
	w, err := zlib.NewWriterLevel(&out, level)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(data); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// compressed returns GNU-wrapped zlib data, or nil when it would not be smaller
// than the input.
func compressed(data []byte, level int) []byte {
	var out bytes.Buffer
	out.WriteString("ZLIB")
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(data)))
	out.Write(size[:])
	w, err := zlib.NewWriterLevel(&out, level)
	if err != nil {
		return nil
	}
	// bytes.Buffer cannot fail writes, including zlib's final flush.
	_, _ = w.Write(data)
	_ = w.Close()
	if out.Len() >= len(data) {
		return nil
	}
	return out.Bytes()
}

func inFile(raw []byte, off, size uint64) bool {
	return off <= uint64(len(raw)) && size <= uint64(len(raw))-off
}

func align(n, alignment uint64) uint64 {
	return (n + alignment - 1) &^ (alignment - 1)
}

type edit struct {
	start, end int
	data       []byte
}

type layout struct {
	edits        []edit
	size         int
	originalSize int
}

func newLayout(raw []byte, edits []edit) (*layout, error) {
	sort.Slice(edits, func(i, j int) bool { return edits[i].start < edits[j].start })
	size, end := int64(len(raw)), 0
	for _, e := range edits {
		if e.start < end || e.end < e.start || e.end > len(raw) {
			return nil, fmt.Errorf("overlapping or invalid native artifact ranges")
		}
		size += int64(len(e.data)) - int64(e.end-e.start)
		if size < 0 || size > math.MaxUint32 {
			return nil, fmt.Errorf("compressed native artifact exceeds 32-bit file offsets")
		}
		end = e.end
	}
	return &layout{edits: edits, size: int(size), originalSize: len(raw)}, nil
}

func (l *layout) offset(off uint64) (uint64, error) {
	if off > uint64(l.originalSize) {
		return 0, fmt.Errorf("native artifact file offset %#x is outside the input", off)
	}
	shift := int64(0)
	for _, e := range l.edits {
		if off <= uint64(e.start) {
			break
		}
		if off < uint64(e.end) {
			return 0, fmt.Errorf("file offset %#x points inside a rewritten DWARF range", off)
		}
		shift += int64(e.end-e.start) - int64(len(e.data))
	}
	value := int64(off) - shift
	if value < 0 || value > math.MaxUint32 {
		return 0, fmt.Errorf("native artifact file offset overflows")
	}
	return uint64(value), nil
}

func (l *layout) apply(raw []byte) []byte {
	out := make([]byte, 0, l.size)
	pos := 0
	for _, e := range l.edits {
		out = append(out, raw[pos:e.start]...)
		out = append(out, e.data...)
		pos = e.end
	}
	return append(out, raw[pos:]...)
}

func (l *layout) pointer32(raw []byte, pos int) error {
	off := binary.LittleEndian.Uint32(raw[pos:])
	if off == 0 {
		return nil
	}
	next, err := l.offset(uint64(off))
	if err != nil {
		return err
	}
	binary.LittleEndian.PutUint32(raw[pos:], uint32(next))
	return nil
}

func (l *layout) pointer64(raw []byte, pos int) error {
	off := binary.LittleEndian.Uint64(raw[pos:])
	if off == 0 {
		return nil
	}
	next, err := l.offset(off)
	if err != nil {
		return err
	}
	binary.LittleEndian.PutUint64(raw[pos:], next)
	return nil
}
