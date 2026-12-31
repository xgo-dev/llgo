//go:build baremetal && !nogc && go1.27 && !go1.28

package flate

//llgo:skip fixedHuffmanDecoder fixedHuffmanDecoderInit nextBlock

// Upstream keeps the fixed-Huffman decoding table as a static huffmanDecoder
// (2,068 bytes of .bss) filled by fixedHuffmanDecoderInit on the first
// NewReader. A bare-metal image without PSRAM pays that 2 KiB permanently
// even if it never decompresses a fixed-Huffman block, and on the ESP32-C3
// every KiB of .bss is a KiB the GC heap window does not get.
//
// Allocate the table on the GC heap at the same first-use point instead:
// fixedHuffmanDecoderInit builds it into a new huffmanDecoder behind the
// upstream fixedOnce, and nextBlock (the only reader) takes the pointer from
// fixedHuffmanDecoderTable. The bits table and the fill call are upstream's.
var fixedHuffmanDecoderTable struct {
	dec *huffmanDecoder
}

func fixedHuffmanDecoderInit() {
	fixedOnce.Do(func() {
		// These come from the RFC section 3.2.6.
		var bits [288]int
		for i := 0; i < 144; i++ {
			bits[i] = 8
		}
		for i := 144; i < 256; i++ {
			bits[i] = 9
		}
		for i := 256; i < 280; i++ {
			bits[i] = 7
		}
		for i := 280; i < 288; i++ {
			bits[i] = 8
		}
		dec := new(huffmanDecoder)
		dec.init(bits[:])
		fixedHuffmanDecoderTable.dec = dec
	})
}

// nextBlock is the upstream nextBlock with the fixed-Huffman table taken
// from fixedHuffmanDecoderTable.
func (f *decompressor) nextBlock() {
	for f.nb < 1+2 {
		if f.err = f.moreBits(); f.err != nil {
			return
		}
	}
	f.final = f.b&1 == 1
	f.b >>= 1
	typ := f.b & 3
	f.b >>= 2
	f.nb -= 1 + 2
	switch typ {
	case 0:
		f.dataBlock()
	case 1:
		// compressed, fixed Huffman tables
		dec := fixedHuffmanDecoderTable.dec
		if dec == nil {
			fixedHuffmanDecoderInit()
			dec = fixedHuffmanDecoderTable.dec
		}
		f.hl = dec
		f.hd = nil
		f.huffmanBlock()
	case 2:
		// compressed, dynamic Huffman tables
		if f.err = f.readHuffman(); f.err != nil {
			break
		}
		f.hl = &f.h1
		f.hd = &f.h2
		f.huffmanBlock()
	default:
		// 3 is reserved.
		f.err = CorruptInputError(f.roffset)
	}
}
