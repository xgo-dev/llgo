package firmware

import (
	"archive/zip"
	"bytes"
	"debug/elf"
	"encoding/binary"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/gohex"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

type syntheticSection struct {
	name  string
	typ   elf.SectionType
	flags elf.SectionFlag
	addr  uint32
	data  []byte
	size  uint32 // used when typ == elf.SHT_NOBITS
}

type syntheticProg struct {
	typ    elf.ProgType
	paddr  uint32
	vaddr  uint32
	filesz uint32
	memsz  uint32
	flags  elf.ProgFlag
	data   []byte // if non-empty, stored at its own offset; otherwise maps section index
	secIdx int    // 1-based section index when data is nil
	off    uint32 // optional explicit override when set
}

type syntheticELFSpec struct {
	machine  elf.Machine
	entry    uint32
	sections []syntheticSection
	progs    []syntheticProg
}

func writeSyntheticELF32(t *testing.T, path string, spec syntheticELFSpec) string {
	t.Helper()
	if spec.machine == 0 {
		spec.machine = elf.EM_ARM
	}
	// Default: emit one PT_LOAD per allocatable PROGBITS section.
	progs := spec.progs
	if progs == nil {
		for i, s := range spec.sections {
			if s.typ != elf.SHT_PROGBITS || s.flags&elf.SHF_ALLOC == 0 || len(s.data) == 0 {
				continue
			}
			progs = append(progs, syntheticProg{
				typ:    elf.PT_LOAD,
				paddr:  s.addr,
				vaddr:  s.addr,
				filesz: uint32(len(s.data)),
				memsz:  uint32(len(s.data)),
				flags:  elf.PF_R | elf.PF_X,
				secIdx: i + 1,
			})
		}
	}

	const ehdrSize = 52
	const phdrSize = 32
	const shdrSize = 40

	phoff := uint32(ehdrSize)
	dataCursor := phoff + uint32(len(progs)*phdrSize)

	// Align payload start to 16 bytes for neatness.
	if rem := dataCursor % 16; rem != 0 {
		dataCursor += 16 - rem
	}

	var payload bytes.Buffer
	padTo := func(off uint32) {
		cur := phoff + uint32(len(progs)*phdrSize) + uint32(payload.Len())
		if off > cur {
			payload.Write(make([]byte, off-cur))
		}
	}
	padTo(dataCursor)

	secOffsets := make([]uint32, len(spec.sections))
	for i, s := range spec.sections {
		if s.typ == elf.SHT_NOBITS {
			secOffsets[i] = dataCursor
			continue
		}
		secOffsets[i] = dataCursor
		payload.Write(s.data)
		dataCursor += uint32(len(s.data))
	}

	progOffsets := make([]uint32, len(progs))
	for i, p := range progs {
		switch {
		case p.off != 0:
			progOffsets[i] = p.off
		case len(p.data) > 0:
			progOffsets[i] = dataCursor
			payload.Write(p.data)
			dataCursor += uint32(len(p.data))
		case p.secIdx > 0 && p.secIdx <= len(spec.sections):
			progOffsets[i] = secOffsets[p.secIdx-1]
		}
	}

	// Build .shstrtab
	var shstr bytes.Buffer
	shstr.WriteByte(0)
	nameOffsets := make([]uint32, len(spec.sections))
	for i, s := range spec.sections {
		nameOffsets[i] = uint32(shstr.Len())
		shstr.WriteString(s.name)
		shstr.WriteByte(0)
	}
	shstrNameOff := uint32(shstr.Len())
	shstr.WriteString(".shstrtab")
	shstr.WriteByte(0)

	shstrOff := dataCursor
	payload.Write(shstr.Bytes())
	dataCursor += uint32(shstr.Len())

	if rem := dataCursor % 4; rem != 0 {
		payload.Write(make([]byte, 4-rem))
		dataCursor += 4 - rem
	}
	shoff := dataCursor

	var out bytes.Buffer
	// ELF32 Header
	var ident [16]byte
	copy(ident[:4], []byte{0x7f, 'E', 'L', 'F'})
	ident[elf.EI_CLASS] = byte(elf.ELFCLASS32)
	ident[elf.EI_DATA] = byte(elf.ELFDATA2LSB)
	ident[elf.EI_VERSION] = byte(elf.EV_CURRENT)
	hdr := elf.Header32{
		Ident:     ident,
		Type:      uint16(elf.ET_EXEC),
		Machine:   uint16(spec.machine),
		Version:   uint32(elf.EV_CURRENT),
		Entry:     spec.entry,
		Phoff:     phoff,
		Shoff:     shoff,
		Ehsize:    ehdrSize,
		Phentsize: phdrSize,
		Phnum:     uint16(len(progs)),
		Shentsize: shdrSize,
		Shnum:     uint16(len(spec.sections) + 2),
		Shstrndx:  uint16(len(spec.sections) + 1),
	}
	if err := binary.Write(&out, binary.LittleEndian, hdr); err != nil {
		t.Fatal(err)
	}
	for i, p := range progs {
		filesz := p.filesz
		if filesz == 0 && len(p.data) > 0 {
			filesz = uint32(len(p.data))
		}
		memsz := p.memsz
		if memsz == 0 {
			memsz = filesz
		}
		ph := elf.Prog32{
			Type:   uint32(p.typ),
			Off:    progOffsets[i],
			Vaddr:  p.vaddr,
			Paddr:  p.paddr,
			Filesz: filesz,
			Memsz:  memsz,
			Flags:  uint32(p.flags),
			Align:  4,
		}
		if err := binary.Write(&out, binary.LittleEndian, ph); err != nil {
			t.Fatal(err)
		}
	}
	out.Write(payload.Bytes())

	// Null section header
	if err := binary.Write(&out, binary.LittleEndian, elf.Section32{}); err != nil {
		t.Fatal(err)
	}
	for i, s := range spec.sections {
		size := uint32(len(s.data))
		if s.typ == elf.SHT_NOBITS {
			size = s.size
		}
		sh := elf.Section32{
			Name:      nameOffsets[i],
			Type:      uint32(s.typ),
			Flags:     uint32(s.flags),
			Addr:      s.addr,
			Off:       secOffsets[i],
			Size:      size,
			Addralign: 4,
		}
		if err := binary.Write(&out, binary.LittleEndian, sh); err != nil {
			t.Fatal(err)
		}
	}
	// .shstrtab header
	shstrHdr := elf.Section32{
		Name:      shstrNameOff,
		Type:      uint32(elf.SHT_STRTAB),
		Off:       shstrOff,
		Size:      uint32(shstr.Len()),
		Addralign: 1,
	}
	if err := binary.Write(&out, binary.LittleEndian, shstrHdr); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, out.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestExtractROMAndBinHex(t *testing.T) {
	dir := t.TempDir()
	// Two segments separated by an 8-byte alignment gap (should zero-pad cleanly).
	elfPath := writeSyntheticELF32(t, filepath.Join(dir, "app.elf"), syntheticELFSpec{
		entry: 0x08000000,
		sections: []syntheticSection{
			{name: ".text", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC | elf.SHF_EXECINSTR, addr: 0x08000000, data: []byte{0x01, 0x02, 0x03, 0x04}},
			{name: ".rodata", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC, addr: 0x0800000c, data: []byte{0x0a, 0x0b, 0x0c, 0x0d}},
		},
	})

	addr, rom, err := ExtractROM(elfPath)
	if err != nil {
		t.Fatalf("ExtractROM: %v", err)
	}
	wantROM := []byte{0x01, 0x02, 0x03, 0x04, 0, 0, 0, 0, 0, 0, 0, 0, 0x0a, 0x0b, 0x0c, 0x0d}
	if addr != 0x08000000 || !bytes.Equal(rom, wantROM) {
		t.Fatalf("ExtractROM = (%#x, %x), want (0x08000000, %x)", addr, rom, wantROM)
	}

	binPath := filepath.Join(dir, "app.bin")
	hexPath := filepath.Join(dir, "app.hex")
	var logBuf bytes.Buffer
	opts := Options{Stderr: &logBuf}
	if err := EmitBin(elfPath, binPath, opts); err != nil {
		t.Fatalf("EmitBin: %v", err)
	}
	if err := EmitHex(elfPath, hexPath, opts); err != nil {
		t.Fatalf("EmitHex: %v", err)
	}
	gotBin, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBin, wantROM) {
		t.Fatalf("bin = %x, want %x", gotBin, wantROM)
	}

	// Parse emitted Intel HEX back with internal/gohex and verify exact round-trip.
	hexFile, err := os.Open(hexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer hexFile.Close()
	mem := gohex.NewMemory()
	if err := mem.ParseIntelHex(hexFile); err != nil {
		t.Fatalf("ParseIntelHex: %v", err)
	}
	segs := mem.GetDataSegments()
	if len(segs) != 1 || segs[0].Address != 0x08000000 || !bytes.Equal(segs[0].Data, wantROM) {
		t.Fatalf("hex segments = %+v, want single segment at 0x08000000", segs)
	}
}

func TestExtractROMBootloaderPrefixTrimAndErrors(t *testing.T) {
	dir := t.TempDir()

	// Segment starts at 0x1000 with 16-byte bootloader prefix; lowest section starts at 0x1010.
	trimELF := writeSyntheticELF32(t, filepath.Join(dir, "trim.elf"), syntheticELFSpec{
		sections: []syntheticSection{
			{name: ".text", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC | elf.SHF_EXECINSTR, addr: 0x1010, data: []byte{0x55, 0x66, 0x77, 0x88}},
		},
		progs: []syntheticProg{
			{typ: elf.PT_LOAD, paddr: 0x1000, vaddr: 0x1000, flags: elf.PF_R | elf.PF_X,
				data: append(bytes.Repeat([]byte{0xee}, 16), 0x55, 0x66, 0x77, 0x88)},
		},
	})
	addr, rom, err := ExtractROM(trimELF)
	if err != nil {
		t.Fatalf("ExtractROM(trim): %v", err)
	}
	if addr != 0x1010 || !bytes.Equal(rom, []byte{0x55, 0x66, 0x77, 0x88}) {
		t.Fatalf("ExtractROM(trim) = (%#x, %x)", addr, rom)
	}

	// Non-contiguous segments exceeding maxPadBytes must return an error.
	gapELF := writeSyntheticELF32(t, filepath.Join(dir, "gap.elf"), syntheticELFSpec{
		sections: []syntheticSection{
			{name: ".text", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC, addr: 0x1000, data: []byte{1, 2, 3, 4}},
			{name: ".far", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC, addr: 0x9000, data: []byte{5, 6, 7, 8}},
		},
	})
	if _, _, err := ExtractROM(gapELF); err == nil || !strings.Contains(err.Error(), "non-contiguous") {
		t.Fatalf("ExtractROM(gap) error = %v, want non-contiguous", err)
	}

	// Overlapping segments must return an error instead of panicking.
	overlapELF := writeSyntheticELF32(t, filepath.Join(dir, "overlap.elf"), syntheticELFSpec{
		sections: []syntheticSection{
			{name: ".a", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC, addr: 0x1000, data: []byte{1, 2, 3, 4, 5, 6, 7, 8}},
			{name: ".b", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC, addr: 0x1004, data: []byte{9, 10, 11, 12}},
		},
	})
	if _, _, err := ExtractROM(overlapELF); err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("ExtractROM(overlap) error = %v, want overlap", err)
	}
}

func TestRP2040Boot2CRC32AndUF2(t *testing.T) {
	// Standard CRC-32/MPEG-2 check vector ("123456789" -> 0x0376E6E7) and all-zero 252-byte block.
	if got := RP2040Boot2CRC32([]byte("123456789")); got != 0x0376e6e7 {
		t.Fatalf("RP2040Boot2CRC32(123456789) = %#08x, want 0x0376e6e7", got)
	}
	if got := RP2040Boot2CRC32(make([]byte, RP2040Boot2PayloadSize)); got != 0x7065399a {
		t.Fatalf("RP2040Boot2CRC32(zeros) = %#08x, want 0x7065399a", got)
	}
	if err := PatchRP2040Boot2(make([]byte, 100)); err == nil {
		t.Fatal("PatchRP2040Boot2 should reject slices shorter than 256 bytes")
	}

	boot2 := make([]byte, RP2040Boot2Size)
	for i := range RP2040Boot2PayloadSize {
		boot2[i] = byte(i)
	}
	// Leave trailing 4 bytes zeroed as linked by targets/rp2040.ld.
	wantCRC := RP2040Boot2CRC32(boot2[:RP2040Boot2PayloadSize])
	if wantCRC != 0xb454e2a8 {
		t.Fatalf("RP2040Boot2CRC32(0..251) = %#08x, want 0xb454e2a8", wantCRC)
	}

	text := bytes.Repeat([]byte{0x42}, 300) // forces 3 UF2 blocks total (256 + 256 + 44)
	dir := t.TempDir()
	elfPath := writeSyntheticELF32(t, filepath.Join(dir, "pico.elf"), syntheticELFSpec{
		entry: 0x10000100,
		sections: []syntheticSection{
			{name: ".boot2", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC | elf.SHF_EXECINSTR, addr: 0x10000000, data: boot2},
			{name: ".text", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC | elf.SHF_EXECINSTR, addr: 0x10000100, data: text},
		},
	})

	uf2Path := filepath.Join(dir, "pico.uf2")
	opts := Options{
		BinaryFormat:    "uf2",
		UF2FamilyID:     "0xe48bff56",
		RP2040BootPatch: true,
	}
	if err := Emit(Outputs{ELF: elfPath, UF2: uf2Path}, opts); err != nil {
		t.Fatalf("Emit(UF2): %v", err)
	}
	raw, err := os.ReadFile(uf2Path)
	if err != nil {
		t.Fatal(err)
	}
	const wantBlocks = 3
	if len(raw) != wantBlocks*uf2BlockSize {
		t.Fatalf("UF2 file size = %d, want %d", len(raw), wantBlocks*uf2BlockSize)
	}
	for i := range wantBlocks {
		blk := raw[i*uf2BlockSize : (i+1)*uf2BlockSize]
		m0 := binary.LittleEndian.Uint32(blk[0:4])
		m1 := binary.LittleEndian.Uint32(blk[4:8])
		flags := binary.LittleEndian.Uint32(blk[8:12])
		addr := binary.LittleEndian.Uint32(blk[12:16])
		psz := binary.LittleEndian.Uint32(blk[16:20])
		bno := binary.LittleEndian.Uint32(blk[20:24])
		num := binary.LittleEndian.Uint32(blk[24:28])
		fam := binary.LittleEndian.Uint32(blk[28:32])
		mend := binary.LittleEndian.Uint32(blk[508:512])
		if m0 != uf2MagicStart0 || m1 != uf2MagicStart1 || mend != uf2MagicEnd {
			t.Fatalf("block %d bad magics: %#x %#x %#x", i, m0, m1, mend)
		}
		if flags != flagFamilyIDPresent || fam != 0xe48bff56 {
			t.Fatalf("block %d flags/family = (%#x, %#x), want (%#x, 0xe48bff56)", i, flags, fam, flagFamilyIDPresent)
		}
		if addr != 0x10000000+uint32(i)*256 || psz != 256 || bno != uint32(i) || num != wantBlocks {
			t.Fatalf("block %d header = (addr=%#x psz=%d bno=%d num=%d)", i, addr, psz, bno, num)
		}
	}
	// Block 0 contains the patched 256-byte boot2 block at bytes [32:288].
	gotUF2CRC := binary.LittleEndian.Uint32(raw[32+RP2040Boot2PayloadSize : 32+RP2040Boot2Size])
	if gotUF2CRC != wantCRC {
		t.Fatalf("UF2 boot2 CRC32 = %#08x, want %#08x", gotUF2CRC, wantCRC)
	}

	// Verify PatchRP2040Boot2ELF patches the .boot2 section inside the ELF itself.
	if err := PatchRP2040Boot2ELF(elfPath); err != nil {
		t.Fatalf("PatchRP2040Boot2ELF: %v", err)
	}
	ef, err := elf.Open(elfPath)
	if err != nil {
		t.Fatal(err)
	}
	patchedSec, err := ef.Section(".boot2").Data()
	_ = ef.Close()
	if err != nil {
		t.Fatal(err)
	}
	gotELFCRC := binary.LittleEndian.Uint32(patchedSec[RP2040Boot2PayloadSize:RP2040Boot2Size])
	if gotELFCRC != wantCRC {
		t.Fatalf("ELF .boot2 CRC32 = %#08x, want %#08x", gotELFCRC, wantCRC)
	}

	// Verify bad UF2 family ID fails cleanly.
	if _, _, err := ConvertBinToUF2([]byte{1, 2, 3}, 0x2000, "not-a-hex-id"); err == nil {
		t.Fatal("ConvertBinToUF2 should reject invalid family ID")
	}
}

func TestEmitDFUZipAndCRC16(t *testing.T) {
	if got := crc16CCITTFALSE([]byte("123456789")); got != 0x29b1 {
		t.Fatalf("crc16CCITTFALSE(123456789) = %#04x, want 0x29b1", got)
	}
	if got := crc16CCITTFALSE(nil); got != 0xffff {
		t.Fatalf("crc16CCITTFALSE(nil) = %#04x, want 0xffff", got)
	}

	dir := t.TempDir()
	payload := []byte("123456789")
	elfPath := writeSyntheticELF32(t, filepath.Join(dir, "nrf.elf"), syntheticELFSpec{
		entry: 0x00026000,
		sections: []syntheticSection{
			{name: ".text", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC | elf.SHF_EXECINSTR, addr: 0x00026000, data: payload},
		},
	})
	zipPath := filepath.Join(dir, "nrf.zip")
	if err := ConvertFormats("nrf-dfu", "", map[string]string{"out": elfPath, "zip": zipPath}); err != nil {
		t.Fatalf("ConvertFormats(nrf-dfu): %v", err)
	}

	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatalf("zip.OpenReader: %v", err)
	}
	defer zr.Close()

	entries := make(map[string][]byte, len(zr.File))
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		entries[f.Name] = data
	}

	if !bytes.Equal(entries["application.bin"], payload) {
		t.Fatalf("application.bin = %q, want %q", entries["application.bin"], payload)
	}

	// Verify application.dat little-endian binary init packet.
	dat := entries["application.dat"]
	if len(dat) != 14 {
		t.Fatalf("application.dat len = %d, want 14", len(dat))
	}
	if devType := binary.LittleEndian.Uint16(dat[0:2]); devType != 0x0052 {
		t.Fatalf("device_type = %#x, want 0x0052", devType)
	}
	if devRev := binary.LittleEndian.Uint16(dat[2:4]); devRev != 0xffff {
		t.Fatalf("device_rev = %#x, want 0xffff", devRev)
	}
	if appVer := binary.LittleEndian.Uint32(dat[4:8]); appVer != 0xffffffff {
		t.Fatalf("app_version = %#x, want 0xffffffff", appVer)
	}
	if sdLen := binary.LittleEndian.Uint16(dat[8:10]); sdLen != 1 {
		t.Fatalf("softdevice_len = %d, want 1", sdLen)
	}
	if sdReq := binary.LittleEndian.Uint16(dat[10:12]); sdReq != 0xfffe {
		t.Fatalf("softdevice_req = %#x, want 0xfffe", sdReq)
	}
	if crc := binary.LittleEndian.Uint16(dat[12:14]); crc != 0x29b1 {
		t.Fatalf("firmware_crc16 = %#04x, want 0x29b1", crc)
	}

	var manifest jsonManifest
	if err := json.Unmarshal(entries["manifest.json"], &manifest); err != nil {
		t.Fatalf("unmarshal manifest.json: %v", err)
	}
	if manifest.Manifest.DFUVersion != 0.5 ||
		manifest.Manifest.Application.BinaryFile != "application.bin" ||
		manifest.Manifest.Application.DataFile != "application.dat" ||
		manifest.Manifest.Application.InitPacketData.FirmwareCRC16 != 0x29b1 {
		t.Fatalf("unexpected manifest: %+v", manifest)
	}
}

func TestOptionsFromSpecAndCommandHelpers(t *testing.T) {
	targetsDir := filepath.Join("..", "..", "targets")

	pico, err := target.ResolveWithTargetsDir("", "", "pico", targetsDir)
	if err != nil {
		t.Fatalf("Resolve(pico): %v", err)
	}
	opts := OptionsFromSpec(pico)
	if opts.BinaryFormat != "uf2" || opts.UF2FamilyID != "0xe48bff56" || !opts.RP2040BootPatch {
		t.Fatalf("OptionsFromSpec(pico) = %+v", opts)
	}
	if (OptionsFromSpec(nil) != Options{}) {
		t.Fatal("OptionsFromSpec(nil) must return zero Options")
	}
	espOpts := OptionsFromSpec(&target.Spec{BinaryFormat: "esp32s3", FlashSize: 16})
	if espOpts.FormatDetail != "16" {
		t.Fatalf("OptionsFromSpec(esp32s3 flash-size=16).FormatDetail = %q, want 16", espOpts.FormatDetail)
	}

	if got := BinaryFormatToEnvName("esp32c3-flash"); got != "bin" {
		t.Fatalf("BinaryFormatToEnvName(esp32c3-flash) = %q, want bin", got)
	}
	if got := BinaryFormatToEnvName("uf2"); got != "uf2" {
		t.Fatalf("BinaryFormatToEnvName(uf2) = %q, want uf2", got)
	}
	if got := BinaryFormatToEnvName("nrf-dfu"); got != "zip" {
		t.Fatalf("BinaryFormatToEnvName(nrf-dfu) = %q, want zip", got)
	}
	if got := BinaryFormatToEnvName("elf"); got != "" {
		t.Fatalf("BinaryFormatToEnvName(elf) = %q, want empty", got)
	}

	for cmd, want := range map[string]string{
		"avrdude -U flash:w:{hex}:i":           "hex",
		"esptool.py write_flash 0x1000 {bin}":  "bin",
		"nrfutil dfu usb-serial -pkg {zip}":    "zip",
		"qemu-system-xtensa -drive file={img}": "img",
		"picotool load {uf2}":                  "uf2",
		"openocd -c program":                   "",
	} {
		if got := ExtractFileFormatFromCommand(cmd); got != want {
			t.Errorf("ExtractFileFormatFromCommand(%q) = %q, want %q", cmd, got, want)
		}
	}

	if (OutFormats{}).Any() || !(OutFormats{UF2: true}).Any() {
		t.Fatal("OutFormats.Any() mismatch")
	}
}

func TestObjcopyDiscoveryAndFallback(t *testing.T) {
	dir := t.TempDir()
	fakeTool := filepath.Join(dir, "llvm-objcopy")
	if err := os.WriteFile(fakeTool, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	fakeClang := filepath.Join(dir, "clang")
	if err := os.WriteFile(fakeClang, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := FindObjcopy(&toolchain.NativeToolchain{Clang: fakeClang}); got != fakeTool {
		t.Fatalf("FindObjcopy sibling = %q, want %q", got, fakeTool)
	}

	if err := RunObjcopy("", "in.elf", "out.bin", "bin"); err == nil {
		t.Fatal("RunObjcopy with empty tool must fail")
	}
	if err := RunObjcopy(fakeTool, "in.elf", "out.bin", "bogus"); err == nil {
		t.Fatal("RunObjcopy with unsupported format must fail")
	}

	// If a real llvm-objcopy is installed on PATH, exercise it on a synthetic ELF.
	realObjcopy, err := exec.LookPath("llvm-objcopy")
	if err != nil {
		return
	}
	elfPath := writeSyntheticELF32(t, filepath.Join(dir, "objcopy.elf"), syntheticELFSpec{
		sections: []syntheticSection{
			{name: ".text", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC | elf.SHF_EXECINSTR, addr: 0x1000, data: []byte{0x11, 0x22, 0x33, 0x44}},
		},
	})
	outBin := filepath.Join(dir, "objcopy.bin")
	if err := RunObjcopy(realObjcopy, elfPath, outBin, "bin"); err != nil {
		t.Fatalf("RunObjcopy(real llvm-objcopy): %v", err)
	}
	got, err := os.ReadFile(outBin)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, []byte{0x11, 0x22, 0x33, 0x44}) {
		t.Fatalf("llvm-objcopy bin = %x, want 11223344", got)
	}

	// Verify EmitHex falls back to llvm-objcopy for non-contiguous ROM segments.
	gapELF := writeSyntheticELF32(t, filepath.Join(dir, "gap-fallback.elf"), syntheticELFSpec{
		sections: []syntheticSection{
			{name: ".a", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC, addr: 0x1000, data: []byte{1, 2, 3, 4}},
			{name: ".b", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC, addr: 0x9000, data: []byte{5, 6, 7, 8}},
		},
	})
	gapHex := filepath.Join(dir, "gap-fallback.hex")
	if err := EmitHex(gapELF, gapHex, Options{Objcopy: realObjcopy}); err != nil {
		t.Fatalf("EmitHex fallback to llvm-objcopy: %v", err)
	}
	hf, err := os.Open(gapHex)
	if err != nil {
		t.Fatal(err)
	}
	defer hf.Close()
	mem := gohex.NewMemory()
	if err := mem.ParseIntelHex(hf); err != nil {
		t.Fatalf("ParseIntelHex(fallback): %v", err)
	}
	if len(mem.GetDataSegments()) != 2 {
		t.Fatalf("fallback hex segments = %+v, want 2 disjoint segments", mem.GetDataSegments())
	}
}
