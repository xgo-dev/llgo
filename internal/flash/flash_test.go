package flash

import (
	"archive/zip"
	"bytes"
	"context"
	"debug/elf"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/target"
)

// buildSyntheticELF32 writes a valid minimal 32-bit little-endian ELF binary
// with one PT_LOAD segment and one SHT_PROGBITS .text section so Flash tests
// exercise internal/firmware emitters end-to-end without an external linker.
func buildSyntheticELF32(t *testing.T, loadAddr uint32, text []byte) string {
	t.Helper()
	const (
		ehdrSize = 52
		phdrSize = 32
		shdrSize = 40
		textOff  = 0x100
	)
	shstrtab := []byte("\x00.text\x00.shstrtab\x00")
	shstrOff := uint32(textOff + len(text))
	shoff := (shstrOff + uint32(len(shstrtab)) + 3) &^ 3

	buf := make([]byte, shoff+3*shdrSize)
	le := binary.LittleEndian

	// ELF32 header
	copy(buf[0:4], "\x7fELF")
	buf[4] = byte(elf.ELFCLASS32)
	buf[5] = byte(elf.ELFDATA2LSB)
	buf[6] = byte(elf.EV_CURRENT)
	le.PutUint16(buf[16:18], uint16(elf.ET_EXEC))
	le.PutUint16(buf[18:20], uint16(elf.EM_ARM))
	le.PutUint32(buf[20:24], uint32(elf.EV_CURRENT))
	le.PutUint32(buf[24:28], loadAddr) // e_entry
	le.PutUint32(buf[28:32], ehdrSize) // e_phoff
	le.PutUint32(buf[32:36], shoff)    // e_shoff
	le.PutUint16(buf[40:42], ehdrSize) // e_ehsize
	le.PutUint16(buf[42:44], phdrSize) // e_phentsize
	le.PutUint16(buf[44:46], 1)        // e_phnum
	le.PutUint16(buf[46:48], shdrSize) // e_shentsize
	le.PutUint16(buf[48:50], 3)        // e_shnum
	le.PutUint16(buf[50:52], 2)        // e_shstrndx

	// Program header 0 (PT_LOAD)
	ph := buf[ehdrSize : ehdrSize+phdrSize]
	le.PutUint32(ph[0:4], uint32(elf.PT_LOAD))
	le.PutUint32(ph[4:8], textOff)
	le.PutUint32(ph[8:12], loadAddr) // vaddr
	le.PutUint32(ph[12:16], loadAddr)
	le.PutUint32(ph[16:20], uint32(len(text)))
	le.PutUint32(ph[20:24], uint32(len(text)))
	le.PutUint32(ph[24:28], uint32(elf.PF_R|elf.PF_X))
	le.PutUint32(ph[28:32], 4)

	copy(buf[textOff:], text)
	copy(buf[shstrOff:], shstrtab)

	// Section header 1: .text
	sh1 := buf[shoff+shdrSize : shoff+2*shdrSize]
	le.PutUint32(sh1[0:4], 1)
	le.PutUint32(sh1[4:8], uint32(elf.SHT_PROGBITS))
	le.PutUint32(sh1[8:12], uint32(elf.SHF_ALLOC|elf.SHF_EXECINSTR))
	le.PutUint32(sh1[12:16], loadAddr)
	le.PutUint32(sh1[16:20], textOff)
	le.PutUint32(sh1[20:24], uint32(len(text)))
	le.PutUint32(sh1[32:36], 4)

	// Section header 2: .shstrtab
	sh2 := buf[shoff+2*shdrSize : shoff+3*shdrSize]
	le.PutUint32(sh2[0:4], 7)
	le.PutUint32(sh2[4:8], uint32(elf.SHT_STRTAB))
	le.PutUint32(sh2[16:20], shstrOff)
	le.PutUint32(sh2[20:24], uint32(len(shstrtab)))
	le.PutUint32(sh2[32:36], 1)

	path := filepath.Join(t.TempDir(), "app.elf")
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatalf("write synthetic ELF: %v", err)
	}
	return path
}

func TestParseShellCommandAndExpandTemplate(t *testing.T) {
	args, err := ParseShellCommand(`tool --flag="hello \"world\"" 'a b\c' "" plain`)
	if err != nil {
		t.Fatalf("ParseShellCommand failed: %v", err)
	}
	want := []string{"tool", `--flag=hello "world"`, `a b\c`, "", "plain"}
	if !slices.Equal(args, want) {
		t.Fatalf("got %q, want %q", args, want)
	}

	if _, err := ParseShellCommand(`tool "unterminated`); err == nil {
		t.Fatal("expected unterminated quote error")
	}

	// Single-pass expansion must not re-expand placeholders inside replacement values.
	expanded := ExpandTemplate("a={bin} b={port} c={} d={unknown}", map[string]string{
		"bin":  "/tmp/{port}.bin",
		"port": "/dev/ttyACM0",
	}, "DEFAULT")
	wantExp := "a=/tmp/{port}.bin b=/dev/ttyACM0 c=DEFAULT d={unknown}"
	if expanded != wantExp {
		t.Fatalf("got %q, want %q", expanded, wantExp)
	}
}

func TestResolveFlashCommand(t *testing.T) {
	t.Run("all_placeholders_and_spaces_in_paths", func(t *testing.T) {
		spec := &target.Spec{
			BinaryFormat: "esp32c3",
			FlashCommand: `flasher --elf {elf} --bin {bin} --hex {hex} --uf2 {uf2} --img {img} --zip {zip} --port={port} -b {baudrate} --root {root} --tmp {tmpDir} --def {}`,
		}
		argv, err := ResolveFlashCommand(spec, TemplateVars{
			ELF:      `C:\Users\Alice Smith\app.elf`,
			Bin:      `C:\Users\Alice Smith\app.bin`,
			Hex:      `/tmp/a b/app.hex`,
			UF2:      `/tmp/app.uf2`,
			Img:      `/tmp/app.img`,
			Zip:      `/tmp/app.zip`,
			Port:     `COM12`,
			BaudRate: 921600,
			Root:     `/opt/llgo`,
			TmpDir:   `/var/tmp`,
		})
		if err != nil {
			t.Fatalf("ResolveFlashCommand failed: %v", err)
		}
		want := []string{
			"flasher",
			"--elf", `C:\Users\Alice Smith\app.elf`,
			"--bin", `C:\Users\Alice Smith\app.bin`,
			"--hex", `/tmp/a b/app.hex`,
			"--uf2", `/tmp/app.uf2`,
			"--img", `/tmp/app.img`,
			"--zip", `/tmp/app.zip`,
			"--port=COM12",
			"-b", "921600",
			"--root", "/opt/llgo",
			"--tmp", "/var/tmp",
			"--def", `C:\Users\Alice Smith\app.bin`,
		}
		if !slices.Equal(argv, want) {
			t.Fatalf("got %q\nwant %q", argv, want)
		}
	})

	t.Run("missing_required_placeholder_errors", func(t *testing.T) {
		spec := &target.Spec{FlashCommand: "avrdude -P {port} -U flash:w:{hex}:i"}
		if _, err := ResolveFlashCommand(spec, TemplateVars{Hex: "app.hex"}); err == nil {
			t.Fatal("expected error when {port} missing")
		}
		if _, err := ResolveFlashCommand(spec, TemplateVars{Port: "/dev/ttyACM0"}); err == nil {
			t.Fatal("expected error when {hex} missing")
		}
	})

	t.Run("real_target_specs_from_repo", func(t *testing.T) {
		targetsDir := filepath.Join("..", "..", "targets")
		for _, tc := range []struct {
			name       string
			wantMethod string
			wantBin    bool
			wantHex    bool
			wantUF2    bool
			wantZip    bool
		}{
			{"esp32c3-basic", "command", true, false, false, false},
			{"arduino", "command", false, true, false, false},
			{"pca10059", "command", false, false, false, true},
			{"rp2040", "msd", false, false, true, false},
			{"microbit", "msd", false, true, false, false},
			{"bluepill-clone", "openocd", false, false, false, false},
		} {
			spec, err := target.ResolveWithTargetsDir("", "", tc.name, targetsDir)
			if err != nil {
				t.Fatalf("resolve target %s: %v", tc.name, err)
			}
			if got := EffectiveMethod(spec, ""); got != tc.wantMethod {
				t.Errorf("%s: EffectiveMethod = %q, want %q", tc.name, got, tc.wantMethod)
			}
			req := RequiredFormats(spec, "")
			if req.Bin != tc.wantBin || req.Hex != tc.wantHex || req.UF2 != tc.wantUF2 || req.Zip != tc.wantZip {
				t.Errorf("%s: RequiredFormats = %+v, want bin=%v hex=%v uf2=%v zip=%v",
					tc.name, req, tc.wantBin, tc.wantHex, tc.wantUF2, tc.wantZip)
			}
		}
	})
}

func TestFlashCommandMethodAutoEmitsFirmware(t *testing.T) {
	payload := []byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88}
	elfPath := buildSyntheticELF32(t, 0x08000000, payload)

	t.Run("bin_command_with_port_discovery", func(t *testing.T) {
		spec := &target.Spec{
			FlashMethod:  "command",
			FlashCommand: "bossac --port={port} -b {baudrate} {bin}",
			SerialPort:   []string{"2341:004d"},
		}
		var ranName string
		var ranArgs []string
		var emittedBytes []byte
		be := &mockSerialBackend{
			listFn: func() ([]PortInfo, error) {
				return []PortInfo{
					{Name: "/dev/ttyACM0", IsUSB: true, VID: "2341", PID: "004d"},
				}, nil
			},
		}
		err := Flash(context.Background(), Options{
			Spec:     spec,
			ELF:      elfPath,
			BaudRate: 460800,
			Serial:   be,
			Runner: CommandRunnerFunc(func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				ranName = name
				ranArgs = slices.Clone(args)
				data, rerr := os.ReadFile(args[len(args)-1])
				if rerr != nil {
					return rerr
				}
				emittedBytes = data
				return nil
			}),
		})
		if err != nil {
			t.Fatalf("Flash failed: %v", err)
		}
		if ranName != "bossac" || len(ranArgs) != 4 || ranArgs[0] != "--port=/dev/ttyACM0" || ranArgs[1] != "-b" || ranArgs[2] != "460800" {
			t.Fatalf("unexpected invocation: %s %q", ranName, ranArgs)
		}
		if !bytes.Equal(emittedBytes, payload) {
			t.Fatalf("emitted bin %x != payload %x", emittedBytes, payload)
		}
	})

	t.Run("hex_command_emits_intel_hex", func(t *testing.T) {
		spec := &target.Spec{
			FlashMethod:  "command",
			FlashCommand: "avrdude -P {port} -U flash:w:{hex}:i",
		}
		var hexContent string
		err := Flash(context.Background(), Options{
			Spec: spec,
			ELF:  elfPath,
			Port: "/dev/ttyUSB0",
			Runner: CommandRunnerFunc(func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				arg := args[len(args)-1]
				hexPath := strings.TrimSuffix(strings.TrimPrefix(arg, "flash:w:"), ":i")
				raw, rerr := os.ReadFile(hexPath)
				if rerr != nil {
					return rerr
				}
				hexContent = string(raw)
				return nil
			}),
		})
		if err != nil {
			t.Fatalf("Flash hex failed: %v", err)
		}
		if !strings.Contains(hexContent, ":00000001FF") || !strings.Contains(hexContent, "1122334455667788") {
			t.Fatalf("unexpected Intel HEX content:\n%s", hexContent)
		}
	})

	t.Run("zip_command_emits_nrf_dfu_archive", func(t *testing.T) {
		spec := &target.Spec{
			BinaryFormat: "nrf-dfu",
			FlashMethod:  "command",
			FlashCommand: "nrfutil dfu usb-serial -pkg {zip} -p {port}",
		}
		var hasManifest, hasBin bool
		err := Flash(context.Background(), Options{
			Spec: spec,
			ELF:  elfPath,
			Port: "COM9",
			Runner: CommandRunnerFunc(func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				zr, zerr := zip.OpenReader(args[3])
				if zerr != nil {
					return zerr
				}
				defer zr.Close()
				for _, f := range zr.File {
					if f.Name == "manifest.json" {
						hasManifest = true
					}
					if strings.HasSuffix(f.Name, ".bin") {
						hasBin = true
					}
				}
				return nil
			}),
		})
		if err != nil {
			t.Fatalf("Flash zip failed: %v", err)
		}
		if !hasManifest || !hasBin {
			t.Fatalf("expected DFU zip with manifest.json and .bin, got manifest=%v bin=%v", hasManifest, hasBin)
		}
	})

	t.Run("command_without_port_placeholder_skips_port_discovery", func(t *testing.T) {
		spec := &target.Spec{
			FlashMethod:  "command",
			FlashCommand: "dfu-util --alt 0 --download {bin}",
		}
		var ran string
		be := &mockSerialBackend{
			listFn: func() ([]PortInfo, error) {
				return nil, errors.New("serial enumeration must not be called")
			},
		}
		err := Flash(context.Background(), Options{
			Spec:   spec,
			ELF:    elfPath,
			Serial: be,
			Runner: CommandRunnerFunc(func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				ran = name
				return nil
			}),
		})
		if err != nil {
			t.Fatalf("Flash without {port} failed: %v", err)
		}
		if ran != "dfu-util" {
			t.Fatalf("got runner %q, want dfu-util", ran)
		}
	})
}

func TestFlashOpenOCDMethod(t *testing.T) {
	spec := &target.Spec{
		FlashMethod:      "openocd",
		OpenOCDInterface: "stlink-v2",
		OpenOCDTransport: "swd",
		OpenOCDTarget:    "stm32f1x",
		OpenOCDCommands: []string{
			"set CPUTAPID 0x2ba01477",
			"stm32f1x.cpu configure -event reset-init { adapter speed 1800 }",
		},
		OpenOCDVerify: true,
	}

	var gotName string
	var gotArgs []string
	err := Flash(context.Background(), Options{
		Spec: spec,
		ELF:  "/tmp/my board/app.elf",
		Runner: CommandRunnerFunc(func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
			gotName = name
			gotArgs = slices.Clone(args)
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("Flash openocd failed: %v", err)
	}
	wantArgs := []string{
		"-f", "interface/stlink-v2.cfg",
		"-c", "transport select swd",
		"-c", "set CPUTAPID 0x2ba01477",
		"-f", "target/stm32f1x.cfg",
		"-c", "stm32f1x.cpu configure -event reset-init { adapter speed 1800 }",
		"-c", "init",
		"-c", "reset init",
		"-c", "flash write_image erase {/tmp/my board/app.elf}",
		"-c", "verify_image {/tmp/my board/app.elf}",
		"-c", "reset",
		"-c", "shutdown",
	}
	if gotName != "openocd" || !slices.Equal(gotArgs, wantArgs) {
		t.Fatalf("got %s %q\nwant openocd %q", gotName, gotArgs, wantArgs)
	}
}

func TestFlashMSDMethod(t *testing.T) {
	payload := []byte{0xde, 0xad, 0xbe, 0xef, 0x01, 0x02, 0x03, 0x04}
	elfPath := buildSyntheticELF32(t, 0x10000000, payload)

	t.Run("already_mounted_uf2_skips_1200bps_reset", func(t *testing.T) {
		mountRoot := t.TempDir()
		volDir := filepath.Join(mountRoot, "RPI-RP2")
		if err := os.MkdirAll(volDir, 0o755); err != nil {
			t.Fatal(err)
		}

		spec := &target.Spec{
			FlashMethod:       "msd",
			Flash1200BpsReset: true,
			BinaryFormat:      "uf2",
			UF2FamilyID:       "0xe48bff56",
			MSDVolumeName:     []string{"RPI-RP2"},
			MSDFirmwareName:   "firmware.uf2",
		}
		be := &mockSerialBackend{
			openFn: func(name string, mode SerialMode) (SerialPort, error) {
				return nil, errors.New("should not touch serial when volume already mounted")
			},
		}
		err := Flash(context.Background(), Options{
			Spec:   spec,
			ELF:    elfPath,
			Serial: be,
			MSDFinder: VolumeFinderFunc(func(names []string) (string, error) {
				return findMSDVolumeInRoots(names, []string{mountRoot})
			}),
		})
		if err != nil {
			t.Fatalf("Flash MSD UF2 failed: %v", err)
		}
		uf2Data, err := os.ReadFile(filepath.Join(volDir, "firmware.uf2"))
		if err != nil {
			t.Fatalf("expected firmware.uf2 on volume: %v", err)
		}
		if len(uf2Data) == 0 || len(uf2Data)%512 != 0 || string(uf2Data[:4]) != "UF2\n" {
			t.Fatalf("invalid UF2 file written (len=%d)", len(uf2Data))
		}
	})

	t.Run("microbit_hex_msd", func(t *testing.T) {
		mountRoot := t.TempDir()
		volDir := filepath.Join(mountRoot, "MICROBIT")
		if err := os.MkdirAll(volDir, 0o755); err != nil {
			t.Fatal(err)
		}
		spec := &target.Spec{
			FlashMethod:     "msd",
			MSDVolumeName:   []string{"MICROBIT"},
			MSDFirmwareName: "firmware.hex",
		}
		err := Flash(context.Background(), Options{
			Spec: spec,
			ELF:  elfPath,
			MSDFinder: VolumeFinderFunc(func(names []string) (string, error) {
				return findMSDVolumeInRoots(names, []string{mountRoot})
			}),
		})
		if err != nil {
			t.Fatalf("Flash MSD HEX failed: %v", err)
		}
		hexData, err := os.ReadFile(filepath.Join(volDir, "firmware.hex"))
		if err != nil {
			t.Fatalf("expected firmware.hex on volume: %v", err)
		}
		if !strings.Contains(string(hexData), "DEADBEEF01020304") {
			t.Fatalf("unexpected hex payload on volume:\n%s", string(hexData))
		}
	})

	t.Run("1200bps_reset_triggers_delayed_msd_mount", func(t *testing.T) {
		volDir := filepath.Join(t.TempDir(), "FEATHERBOOT")
		if err := os.MkdirAll(volDir, 0o755); err != nil {
			t.Fatal(err)
		}
		spec := &target.Spec{
			FlashMethod:       "msd",
			Flash1200BpsReset: true,
			BinaryFormat:      "uf2",
			UF2FamilyID:       "0x68ed2b88",
			SerialPort:        []string{"239a:802b"},
			MSDVolumeName:     []string{"FEATHERBOOT"},
			MSDFirmwareName:   "firmware.uf2",
		}
		var touched bool
		be := &mockSerialBackend{
			listFn: func() ([]PortInfo, error) {
				return []PortInfo{{Name: "/dev/cu.usbmodem101", IsUSB: true, VID: "239a", PID: "802b"}}, nil
			},
			openFn: func(name string, mode SerialMode) (SerialPort, error) {
				if mode.BaudRate == 1200 && name == "/dev/cu.usbmodem101" {
					touched = true
				}
				return &mockSerialPort{name: name, mode: mode}, nil
			},
		}
		var checks int
		err := Flash(context.Background(), Options{
			Spec:         spec,
			ELF:          elfPath,
			Serial:       be,
			ResetWait:    500 * time.Millisecond,
			PollInterval: 5 * time.Millisecond,
			MSDFinder: VolumeFinderFunc(func(names []string) (string, error) {
				checks++
				if checks < 3 {
					return "", ErrMSDVolumeNotFound
				}
				return volDir, nil
			}),
		})
		if err != nil {
			t.Fatalf("Flash delayed MSD failed: %v", err)
		}
		if !touched {
			t.Fatal("expected 1200-bps reset before MSD mount")
		}
		if _, err := os.Stat(filepath.Join(volDir, "firmware.uf2")); err != nil {
			t.Fatalf("expected firmware.uf2 to be copied after mount: %v", err)
		}
	})
}

func TestFlashBMPMethod(t *testing.T) {
	spec := &target.Spec{
		FlashMethod: "bmp",
		GDB:         []string{"gdb-multiarch", "arm-none-eabi-gdb"},
	}
	var gotName string
	var gotArgs []string
	err := Flash(context.Background(), Options{
		Spec: spec,
		ELF:  "/tmp/app.elf",
		Port: "COM12",
		LookPath: func(file string) (string, error) {
			if file == "gdb-multiarch" {
				return "/usr/bin/gdb-multiarch", nil
			}
			return "", errors.New("not found")
		},
		Runner: CommandRunnerFunc(func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
			gotName = name
			gotArgs = slices.Clone(args)
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("Flash BMP failed: %v", err)
	}
	wantArgs := []string{
		"-batch",
		"-ex", `target extended-remote \\.\COM12`,
		"-ex", "monitor swdp_scan",
		"-ex", "attach 1",
		"-ex", "load",
		"-ex", "compare-sections",
		"-ex", "kill",
		"-ex", "quit",
		"/tmp/app.elf",
	}
	if gotName != "/usr/bin/gdb-multiarch" || !slices.Equal(gotArgs, wantArgs) {
		t.Fatalf("got %s %q\nwant /usr/bin/gdb-multiarch %q", gotName, gotArgs, wantArgs)
	}
}

func TestFlash1200BpsResetAndPortReenumeration(t *testing.T) {
	elfPath := buildSyntheticELF32(t, 0x00002000, []byte{1, 2, 3, 4})

	t.Run("bootloader_enumerates_on_new_port_name", func(t *testing.T) {
		spec := &target.Spec{
			FlashMethod:       "command",
			FlashCommand:      "bossac --port={port} {bin}",
			Flash1200BpsReset: true,
			SerialPort:        []string{"2341:8054"},
		}
		var mu sync.Mutex
		phase := 0
		var resetPort string
		be := &mockSerialBackend{
			listFn: func() ([]PortInfo, error) {
				mu.Lock()
				defer mu.Unlock()
				switch phase {
				case 0:
					return []PortInfo{{Name: "/dev/cu.usbmodem101", IsUSB: true, VID: "2341", PID: "8054"}}, nil
				case 1:
					phase++
					return nil, nil
				default:
					// Bootloader comes up with a new device path and bootloader PID.
					return []PortInfo{{Name: "/dev/cu.usbmodem102", IsUSB: true, VID: "2341", PID: "0054"}}, nil
				}
			},
			openFn: func(name string, mode SerialMode) (SerialPort, error) {
				mu.Lock()
				resetPort = name
				phase = 1
				mu.Unlock()
				return &mockSerialPort{name: name, mode: mode}, nil
			},
		}
		var flashedPort string
		err := Flash(context.Background(), Options{
			Spec:         spec,
			ELF:          elfPath,
			Serial:       be,
			ResetWait:    500 * time.Millisecond,
			PollInterval: 5 * time.Millisecond,
			Runner: CommandRunnerFunc(func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				flashedPort = strings.TrimPrefix(args[0], "--port=")
				return nil
			}),
		})
		if err != nil {
			t.Fatalf("Flash with 1200-bps re-enumeration failed: %v", err)
		}
		if resetPort != "/dev/cu.usbmodem101" {
			t.Fatalf("expected 1200-bps reset on /dev/cu.usbmodem101, got %q", resetPort)
		}
		if flashedPort != "/dev/cu.usbmodem102" {
			t.Fatalf("expected re-enumerated port /dev/cu.usbmodem102, got %q", flashedPort)
		}
	})

	t.Run("windows_same_port_disappears_and_reappears", func(t *testing.T) {
		spec := &target.Spec{
			FlashMethod:       "command",
			FlashCommand:      "avrdude -P {port} -U flash:w:{hex}:i",
			Flash1200BpsReset: true,
			SerialPort:        []string{"2341:8036"},
		}
		var mu sync.Mutex
		pollStep := 0
		be := &mockSerialBackend{
			listFn: func() ([]PortInfo, error) {
				mu.Lock()
				defer mu.Unlock()
				if pollStep == 0 {
					return []PortInfo{{Name: "COM4", IsUSB: true, VID: "2341", PID: "8036"}}, nil
				}
				pollStep++
				if pollStep == 2 {
					return nil, nil
				}
				return []PortInfo{{Name: "COM4", IsUSB: true, VID: "2341", PID: "0036"}}, nil
			},
			openFn: func(name string, mode SerialMode) (SerialPort, error) {
				mu.Lock()
				pollStep = 1
				mu.Unlock()
				return nil, &PortError{Code: PortErrorInvalidSerialPort, Err: errors.New("gone")}
			},
		}
		var flashedPort string
		err := Flash(context.Background(), Options{
			Spec:         spec,
			ELF:          elfPath,
			Serial:       be,
			HostOS:       "windows",
			ResetWait:    500 * time.Millisecond,
			PollInterval: 5 * time.Millisecond,
			Runner: CommandRunnerFunc(func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				flashedPort = args[1]
				return nil
			}),
		})
		if err != nil {
			t.Fatalf("Windows 1200-bps reset failed: %v", err)
		}
		if flashedPort != "COM4" {
			t.Fatalf("got flashedPort %q, want COM4", flashedPort)
		}
	})
}
