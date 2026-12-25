package staticdata_test

import (
	"crypto/sha256"
	"encoding/binary"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/staticdata"
)

func TestStaticdataEmbedFSLayoutSortingAndHashes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		wordSize int64
		addrSize int64
	}{
		{"LP64", 8, 8},
		{"Wasm32", 8, 4},
		{"ILP32", 4, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pkg := goir.NewPackage("example.com/emb", tc.wordSize, tc.addrSize)
			u8 := pkg.AddBasicType(goir.TypeUint8)
			strT := pkg.AddBasicType(goir.TypeString)
			sliceU8 := pkg.AddSliceType(u8)
			// embed.FS = struct { files *[]embed.file }
			filePtr := pkg.AddPointerType(sliceU8)
			fsT := pkg.AddStructType("embed.FS", []goir.FieldDesc{
				{Name: "files", PkgPath: "embed", TypeID: filePtr},
			})

			// 1. embed.FS global with nested files across subdirectories.
			fsSym := "example.com/emb.assets"
			pkg.AddGlobal(goir.Global{Sym: fsSym, TypeID: fsT})
			addBlob := func(sym, name string, payload []byte) {
				eb := goir.EmbedBlob{Sym: sym, Name: name, VarSym: fsSym}
				eb.SetData(payload)
				pkg.AddEmbed(eb)
			}
			addBlob(fsSym+"$embed$0", "sub/deep/z.txt", []byte("deep-z"))
			addBlob(fsSym+"$embed$1", "a.txt", []byte("root-a"))
			addBlob(fsSym+"$embed$2", "sub/b.txt", []byte(""))

			// 2. string and writable []byte embeds using VarSym (must not collide).
			strSym := "example.com/emb.greeting"
			strG := goir.Global{Sym: strSym, TypeID: strT}
			strG.SetData([]byte("hi"))
			pkg.AddGlobal(strG)
			strEB := goir.EmbedBlob{Sym: strSym + "$embed$0", Name: "hi.txt", VarSym: strSym}
			strEB.SetData([]byte("hi"))
			pkg.AddEmbed(strEB)

			bytesSym := "example.com/emb.rawBytes"
			bytesG := goir.Global{Sym: bytesSym, TypeID: sliceU8}
			bytesG.SetData([]byte{9, 8, 7})
			pkg.AddGlobal(bytesG)
			bytesEB := goir.EmbedBlob{Sym: bytesSym + "$embed$0", Name: "raw.bin", VarSym: bytesSym}
			bytesEB.SetData([]byte{9, 8, 7})
			pkg.AddEmbed(bytesEB)

			pkg.Freeze()

			cgu := lir.NewCGU("example.com/emb", tc.addrSize)
			if err := staticdata.Lower(pkg, cgu, staticdata.Options{}); err != nil {
				t.Fatalf("staticdata.Lower: %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify: %v", err)
			}

			readWord := func(b []byte) uint64 {
				if tc.wordSize == 8 {
					return binary.LittleEndian.Uint64(b[:8])
				}
				return uint64(binary.LittleEndian.Uint32(b[:4]))
			}

			// embed.FS global points to $eslice.
			fsG := findGlobal(cgu, fsSym)
			if fsG == nil || len(fsG.Relocs) != 1 || fsG.Relocs[0].Sym != fsSym+"$eslice" {
				t.Fatalf("unexpected embed.FS global: %+v", fsG)
			}
			sliceG := findGlobal(cgu, fsSym+"$eslice")
			if sliceG == nil || len(sliceG.Relocs) != 1 || sliceG.Relocs[0].Sym != fsSym+"$efiles" {
				t.Fatalf("unexpected $eslice global: %+v", sliceG)
			}
			// Expected sorted entries (5 total: 2 synthesized dirs + 3 files):
			// dir "." -> "a.txt", "sub/"
			// dir "sub" -> "sub/b.txt", "sub/deep/"
			// dir "sub/deep" -> "sub/deep/z.txt"
			wantNames := []string{"a.txt", "sub/", "sub/b.txt", "sub/deep/", "sub/deep/z.txt"}
			wantData := [][]byte{[]byte("root-a"), nil, []byte(""), nil, []byte("deep-z")}
			wantIsDir := []bool{false, true, false, true, false}

			if gotLen := readWord(sliceG.Data[tc.wordSize : 2*tc.wordSize]); gotLen != uint64(len(wantNames)) {
				t.Fatalf("$eslice len = %d, want %d", gotLen, len(wantNames))
			}

			filesG := findGlobal(cgu, fsSym+"$efiles")
			if filesG == nil {
				t.Fatalf("missing %s$efiles", fsSym)
			}
			entrySize := 4*tc.wordSize + 16
			if int64(len(filesG.Data)) != int64(len(wantNames))*entrySize {
				t.Fatalf("$efiles byte len = %d, want %d", len(filesG.Data), int64(len(wantNames))*entrySize)
			}
			relocByOff := make(map[int64]string, len(filesG.Relocs))
			for _, r := range filesG.Relocs {
				relocByOff[r.Offset] = r.Sym
			}
			for i, wantName := range wantNames {
				base := int64(i) * entrySize
				nameSym := relocByOff[base]
				nameG := findGlobal(cgu, nameSym)
				if nameG == nil || string(nameG.Data) != wantName {
					t.Fatalf("entry[%d] name = %q (%+v), want %q", i, string(nameG.Data), nameG, wantName)
				}
				if gotNameLen := readWord(filesG.Data[base+tc.wordSize : base+2*tc.wordSize]); gotNameLen != uint64(len(wantName)) {
					t.Fatalf("entry[%d] name len = %d, want %d", i, gotNameLen, len(wantName))
				}
				gotHash := filesG.Data[base+4*tc.wordSize : base+4*tc.wordSize+16]
				if wantIsDir[i] {
					for _, b := range gotHash {
						if b != 0 {
							t.Fatalf("dir entry[%d] %q has non-zero hash %x", i, wantName, gotHash)
						}
					}
					if _, has := relocByOff[base+2*tc.wordSize]; has {
						t.Fatalf("dir entry[%d] %q unexpectedly has data reloc", i, wantName)
					}
					continue
				}
				wantSum := sha256.Sum256(wantData[i])
				wantSum[0] ^= 0xff // Go 1.27 cmd/internal/hash.Sum32 domain separation
				for j := range 16 {
					if gotHash[j] != wantSum[j] {
						t.Fatalf("file entry[%d] %q hash mismatch: got %x, want %x", i, wantName, gotHash, wantSum[:16])
					}
				}
				if gotDataLen := readWord(filesG.Data[base+3*tc.wordSize : base+4*tc.wordSize]); gotDataLen != uint64(len(wantData[i])) {
					t.Fatalf("file entry[%d] %q data len = %d, want %d", i, wantName, gotDataLen, len(wantData[i]))
				}
				if len(wantData[i]) > 0 {
					dataG := findGlobal(cgu, relocByOff[base+2*tc.wordSize])
					if dataG == nil || string(dataG.Data) != string(wantData[i]) {
						t.Fatalf("file entry[%d] %q payload mismatch: got %+v", i, wantName, dataG)
					}
				}
			}

			// Verify writable []byte embed backing array is non-Const.
			bytesGOut := findGlobal(cgu, bytesSym)
			if bytesGOut == nil || len(bytesGOut.Relocs) != 1 {
				t.Fatalf("unexpected []byte embed global: %+v", bytesGOut)
			}
			bytesBacking := findGlobal(cgu, bytesGOut.Relocs[0].Sym)
			if bytesBacking == nil || bytesBacking.Const {
				t.Fatalf("[]byte embed backing should be writable (Const=false), got %+v", bytesBacking)
			}
		})
	}
}
