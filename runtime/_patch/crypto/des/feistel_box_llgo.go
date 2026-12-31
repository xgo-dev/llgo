//go:build baremetal && !nogc && go1.27 && !go1.28

package des

//llgo:skip feistelBox feistel initFeistelBox

// Upstream keeps the DES Feistel lookup table as a static [8][64]uint32
// (2,048 bytes of .bss) that initFeistelBox fills the first time a key
// schedule runs. A bare-metal image without PSRAM (the ESP32-C3) pays that
// 2 KiB permanently even when it only links crypto/des for a cipher suite it
// never selects, and its GC heap window is the scarce resource.
//
// Keep the table on the GC heap instead: initFeistelBox allocates it once
// behind the upstream feistelBoxOnce, and feistel reads it through the
// pointer. The fill order and the table type are upstream's, so every DES
// block produces the same output.
var feistelBoxTable struct {
	box *[8][64]uint32
}

func initFeistelBox() {
	box := new([8][64]uint32)
	for s := range sBoxes {
		for i := 0; i < 4; i++ {
			for j := 0; j < 16; j++ {
				f := uint64(sBoxes[s][i][j]) << (4 * (7 - uint(s)))
				f = permuteBlock(f, permutationFunction[:])

				// Row is determined by the 1st and 6th bit.
				// Column is the middle four bits.
				row := uint8(((i & 2) << 4) | i&1)
				col := uint8(j << 1)
				t := row | col

				// The rotation was performed in the feistel rounds, being factored out and now mixed into the feistelBox.
				f = (f << 1) | (f >> 31)

				box[s][t] = uint32(f)
			}
		}
	}
	feistelBoxTable.box = box
}

// feistel is the upstream Feistel function with the table read through the
// lazily allocated box.
func feistel(l, r uint32, k0, k1 uint64) (lout, rout uint32) {
	box := feistelBoxTable.box
	if box == nil {
		feistelBoxOnce.Do(initFeistelBox)
		box = feistelBoxTable.box
	}
	var t uint32

	t = r ^ uint32(k0>>32)
	l ^= box[7][t&0x3f] ^
		box[5][(t>>8)&0x3f] ^
		box[3][(t>>16)&0x3f] ^
		box[1][(t>>24)&0x3f]

	t = ((r << 28) | (r >> 4)) ^ uint32(k0)
	l ^= box[6][(t)&0x3f] ^
		box[4][(t>>8)&0x3f] ^
		box[2][(t>>16)&0x3f] ^
		box[0][(t>>24)&0x3f]

	t = l ^ uint32(k1>>32)
	r ^= box[7][t&0x3f] ^
		box[5][(t>>8)&0x3f] ^
		box[3][(t>>16)&0x3f] ^
		box[1][(t>>24)&0x3f]

	t = ((l << 28) | (l >> 4)) ^ uint32(k1)
	r ^= box[6][(t)&0x3f] ^
		box[4][(t>>8)&0x3f] ^
		box[2][(t>>16)&0x3f] ^
		box[0][(t>>24)&0x3f]

	return l, r
}
