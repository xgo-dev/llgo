package objpcln

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"slices"
)

// HashELFBuildID computes the domain-separated 32-byte fingerprint for an ELF
// NT_GNU_BUILD_ID payload (matching the runtime loader in pclntab_external_linux.go).
func HashELFBuildID(id []byte) [32]byte {
	h := sha256.New()
	h.Write([]byte("GNU_BUILD_ID\x00"))
	h.Write(id)
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

// ExtractMachOUUID reads the 16-byte LC_UUID from a 64-bit little-endian Mach-O
// image. Returns (zero, false) when raw is not a 64-bit Mach-O or has no LC_UUID.
func ExtractMachOUUID(raw []byte) ([16]byte, bool) {
	var zero [16]byte
	if len(raw) < 32 {
		return zero, false
	}
	le := binary.LittleEndian
	if le.Uint32(raw[0:4]) != 0xfeedfacf { // MH_MAGIC_64
		return zero, false
	}
	ncmds := le.Uint32(raw[16:20])
	sizeofcmds := le.Uint32(raw[20:24])
	if ncmds == 0 || ncmds > 4096 || uint64(32)+uint64(sizeofcmds) > uint64(len(raw)) {
		return zero, false
	}
	off := uint64(32)
	end := uint64(32) + uint64(sizeofcmds)
	for range ncmds {
		if off+8 > end {
			return zero, false
		}
		cmd := le.Uint32(raw[off : off+4])
		cmdsize := uint64(le.Uint32(raw[off+4 : off+8]))
		if cmdsize < 8 || off+cmdsize > end {
			return zero, false
		}
		if cmd == 0x1b && cmdsize == 24 { // LC_UUID
			var uuid [16]byte
			copy(uuid[:], raw[off+8:off+24])
			return uuid, true
		}
		off += cmdsize
	}
	return zero, false
}

// ExtractELFBuildID reads the NT_GNU_BUILD_ID note payload from a 64-bit
// little-endian ELF image's PT_NOTE program headers.
func ExtractELFBuildID(raw []byte) ([]byte, bool) {
	if len(raw) < 64 || raw[0] != 0x7f || raw[1] != 'E' || raw[2] != 'L' || raw[3] != 'F' || raw[4] != 2 || raw[5] != 1 {
		return nil, false
	}
	le := binary.LittleEndian
	phoff := le.Uint64(raw[32:40])
	phentsize := uint64(le.Uint16(raw[54:56]))
	phnum := uint64(le.Uint16(raw[56:58]))
	if phentsize != 56 || phnum == 0 || phnum > 256 || phoff < 64 || phoff+phnum*56 > uint64(len(raw)) {
		return nil, false
	}
	for i := range phnum {
		p := phoff + i*56
		if le.Uint32(raw[p:p+4]) != 4 { // PT_NOTE
			continue
		}
		noteOff := le.Uint64(raw[p+8 : p+16])
		noteSize := le.Uint64(raw[p+32 : p+40])
		noteAlign := le.Uint64(raw[p+48 : p+56])
		if noteSize < 16 || noteSize > 65536 || noteOff+noteSize > uint64(len(raw)) {
			continue
		}
		if id, ok := scanELFGNUBuildIDNote(raw[noteOff:noteOff+noteSize], noteOff, noteAlign); ok {
			return id, true
		}
	}
	return nil, false
}

func scanELFGNUBuildIDNote(note []byte, baseOff, pAlign uint64) ([]byte, bool) {
	le := binary.LittleEndian
	align := uint64(4)
	if pAlign == 8 {
		align = 8
	}
	off := baseOff
	for uint64(len(note)) >= 16 {
		nameSize := uint64(le.Uint32(note[0:4]))
		descSize := uint64(le.Uint32(note[4:8]))
		noteType := le.Uint32(note[8:12])
		if nameSize == 4 && noteType == 3 && descSize > 0 && descSize <= 128 &&
			16+descSize <= uint64(len(note)) && bytes.Equal(note[12:16], []byte("GNU\x00")) {
			return slices.Clone(note[16 : 16+descSize]), true
		}
		nameAligned := (nameSize + 3) &^ 3
		descAligned := (descSize + 3) &^ 3
		notesz := 12 + nameAligned + descAligned
		if uint64(len(note)) <= notesz {
			break
		}
		off += notesz
		if aligned := (off + align - 1) &^ (align - 1); aligned > off {
			notesz += aligned - off
			off = aligned
		}
		if uint64(len(note)) <= notesz {
			break
		}
		note = note[notesz:]
	}
	return nil, false
}

func computeBinaryFingerprintBytes(binData []byte, fpKind uint32) ([32]byte, bool) {
	switch fpKind {
	case ExternalFPMachOUUID:
		uuid, ok := ExtractMachOUUID(binData)
		if !ok {
			return [32]byte{}, false
		}
		var fp [32]byte
		copy(fp[:16], uuid[:])
		return fp, true
	case ExternalFPELFBuildID:
		id, ok := ExtractELFBuildID(binData)
		if !ok {
			return [32]byte{}, false
		}
		return HashELFBuildID(id), true
	case ExternalFPFileSHA256:
		return sha256.Sum256(binData), true
	default:
		return [32]byte{}, false
	}
}

// ReadBinaryFingerprint returns the preferred O(1) pairing identifier for
// binPath (Mach-O LC_UUID or ELF NT_GNU_BUILD_ID), falling back to a full-file
// SHA-256 only when the binary carries neither identifier.
func ReadBinaryFingerprint(binPath string) ([32]byte, uint32, error) {
	f, err := os.Open(binPath)
	if err != nil {
		return [32]byte{}, 0, err
	}
	defer f.Close()

	var hdr [64]byte
	n, err := io.ReadFull(f, hdr[:])
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return [32]byte{}, 0, err
	}
	le := binary.LittleEndian

	// Mach-O 64-bit: read only header + load commands for LC_UUID.
	if n >= 32 && le.Uint32(hdr[0:4]) == 0xfeedfacf {
		sizeofcmds := le.Uint32(hdr[20:24])
		if sizeofcmds >= 24 && sizeofcmds <= 1<<20 {
			buf := make([]byte, 32+sizeofcmds)
			copy(buf[:32], hdr[:32])
			if _, rerr := f.ReadAt(buf[32:], 32); rerr == nil {
				if uuid, ok := ExtractMachOUUID(buf); ok {
					var fp [32]byte
					copy(fp[:16], uuid[:])
					return fp, ExternalFPMachOUUID, nil
				}
			}
		}
	}

	// ELF 64-bit little-endian: read only program headers + PT_NOTE for NT_GNU_BUILD_ID.
	if n >= 64 && hdr[0] == 0x7f && hdr[1] == 'E' && hdr[2] == 'L' && hdr[3] == 'F' && hdr[4] == 2 && hdr[5] == 1 {
		phoff := le.Uint64(hdr[32:40])
		phentsize := uint64(le.Uint16(hdr[54:56]))
		phnum := uint64(le.Uint16(hdr[56:58]))
		if phentsize == 56 && phnum > 0 && phnum <= 256 && phoff >= 64 {
			phBytes := make([]byte, phnum*56)
			if _, rerr := f.ReadAt(phBytes, int64(phoff)); rerr == nil {
				for i := range phnum {
					p := i * 56
					if le.Uint32(phBytes[p:p+4]) != 4 { // PT_NOTE
						continue
					}
					noteOff := le.Uint64(phBytes[p+8 : p+16])
					noteSize := le.Uint64(phBytes[p+32 : p+40])
					noteAlign := le.Uint64(phBytes[p+48 : p+56])
					if noteSize < 16 || noteSize > 65536 {
						continue
					}
					note := make([]byte, noteSize)
					if _, nerr := f.ReadAt(note, int64(noteOff)); nerr == nil {
						if id, ok := scanELFGNUBuildIDNote(note, noteOff, noteAlign); ok {
							return HashELFBuildID(id), ExternalFPELFBuildID, nil
						}
					}
				}
			}
		}
	}

	if _, serr := f.Seek(0, io.SeekStart); serr != nil {
		return [32]byte{}, 0, serr
	}
	h := sha256.New()
	if _, cerr := io.Copy(h, f); cerr != nil {
		return [32]byte{}, 0, cerr
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum, ExternalFPFileSHA256, nil
}
