package flash

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/target"
)

func TestFlashESPImageAndErrorPaths(t *testing.T) {
	payload := []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08}
	elfPath := buildSyntheticELF32(t, 0x42000020, payload)

	t.Run("esp32c3_bin_and_img_emission", func(t *testing.T) {
		spec := &target.Spec{
			BinaryFormat: "esp32c3",
			FlashMethod:  "command",
			FlashCommand: "esptool.py --chip=esp32c3 --port {port} write_flash 0x0 {bin} --img {img}",
		}
		var binMagic byte
		var imgSize int
		err := Flash(context.Background(), Options{
			Spec: spec,
			ELF:  elfPath,
			Port: "/dev/ttyACM0",
			Runner: CommandRunnerFunc(func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				binData, rerr := os.ReadFile(args[5])
				if rerr != nil {
					return rerr
				}
				if len(binData) > 0 {
					binMagic = binData[0]
				}
				imgData, rerr := os.ReadFile(args[7])
				if rerr != nil {
					return rerr
				}
				imgSize = len(imgData)
				return nil
			}),
		})
		if err != nil {
			t.Fatalf("Flash ESP32-C3 failed: %v", err)
		}
		if binMagic != 0xe9 {
			t.Fatalf("expected ESP image magic 0xe9, got 0x%x", binMagic)
		}
		if imgSize != 4*1024*1024 {
			t.Fatalf("expected 4MiB ESP32-C3 flash image, got %d bytes", imgSize)
		}
	})

	t.Run("validation_errors", func(t *testing.T) {
		if err := Flash(context.Background(), Options{}); err == nil {
			t.Fatal("expected error for nil spec")
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := Flash(ctx, Options{Spec: &target.Spec{}}); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if err := Flash(context.Background(), Options{Spec: &target.Spec{FlashMethod: "unknown"}}); err == nil {
			t.Fatal("expected unsupported method error")
		}
		if _, err := ResolveOpenOCDArgs(&target.Spec{}, "app.elf"); err == nil {
			t.Fatal("expected error for missing OpenOCD interface")
		}
		if _, err := ResolveOpenOCDArgs(&target.Spec{OpenOCDInterface: "stlink"}, ""); err == nil {
			t.Fatal("expected error for missing OpenOCD ELF")
		}
		if _, _, err := ResolveBMPCommand(&target.Spec{}, "", "/dev/ttyACM0", nil); err == nil {
			t.Fatal("expected error for missing BMP ELF")
		}
		if _, _, err := ResolveBMPCommand(&target.Spec{}, "app.elf", "", nil); err == nil {
			t.Fatal("expected error for missing BMP port")
		}
		gdb, _, err := ResolveBMPCommand(&target.Spec{}, "app.elf", "/dev/ttyACM0", func(string) (string, error) {
			return "", errors.New("not in PATH")
		})
		if err != nil || gdb != "arm-none-eabi-gdb" {
			t.Fatalf("expected default arm-none-eabi-gdb fallback, got (%q, %v)", gdb, err)
		}
	})

	t.Run("msd_timeout_and_missing_config", func(t *testing.T) {
		if err := Flash(context.Background(), Options{
			Spec: &target.Spec{FlashMethod: "msd", MSDFirmwareName: "firmware.uf2"},
			UF2:  "dummy.uf2",
		}); err == nil {
			t.Fatal("expected error for empty MSDVolumeName")
		}
		if err := Flash(context.Background(), Options{
			Spec: &target.Spec{FlashMethod: "msd", MSDVolumeName: []string{"RPI-RP2"}},
			UF2:  "dummy.uf2",
		}); err == nil {
			t.Fatal("expected error for empty MSDFirmwareName")
		}
		err := Flash(context.Background(), Options{
			Spec: &target.Spec{
				FlashMethod:     "msd",
				MSDVolumeName:   []string{"NONEXISTENT"},
				MSDFirmwareName: "firmware.uf2",
			},
			UF2: "dummy.uf2",
			MSDFinder: VolumeFinderFunc(func(names []string) (string, error) {
				return "", ErrMSDVolumeNotFound
			}),
		})
		if !errors.Is(err, ErrMSDVolumeNotFound) {
			t.Fatalf("expected ErrMSDVolumeNotFound, got %v", err)
		}
	})

	t.Run("linux_1200bps_prefers_matching_vid_pid_over_other_usb", func(t *testing.T) {
		spec := &target.Spec{
			FlashMethod:       "command",
			FlashCommand:      "bossac --port={port} {bin}",
			Flash1200BpsReset: true,
			SerialPort:        []string{"239a:0022", "239a:8022"},
		}
		var mu sync.Mutex
		resetDone := false
		be := &mockSerialBackend{
			listFn: func() ([]PortInfo, error) {
				mu.Lock()
				defer mu.Unlock()
				if !resetDone {
					return []PortInfo{
						{Name: "/dev/ttyACM0", IsUSB: true, VID: "239a", PID: "8022"},
					}, nil
				}
				return []PortInfo{
					{Name: "/dev/ttyUSB0", IsUSB: true, VID: "10c4", PID: "ea60"},
					{Name: "/dev/ttyACM1", IsUSB: true, VID: "239a", PID: "0022"},
				}, nil
			},
			openFn: func(name string, mode SerialMode) (SerialPort, error) {
				mu.Lock()
				resetDone = true
				mu.Unlock()
				return &mockSerialPort{name: name, mode: mode}, nil
			},
		}
		var stderr bytes.Buffer
		var flashedPort string
		err := Flash(context.Background(), Options{
			Spec:         spec,
			ELF:          elfPath,
			Serial:       be,
			HostOS:       "linux",
			Verbose:      true,
			Stderr:       &stderr,
			ResetWait:    200 * time.Millisecond,
			PollInterval: 5 * time.Millisecond,
			Runner: CommandRunnerFunc(func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				flashedPort = strings.TrimPrefix(args[0], "--port=")
				return nil
			}),
		})
		if err != nil {
			t.Fatalf("Flash failed: %v", err)
		}
		if flashedPort != "/dev/ttyACM1" {
			t.Fatalf("got flashedPort %q, want /dev/ttyACM1", flashedPort)
		}
		if !strings.Contains(stderr.String(), "Re-enumerated bootloader port: /dev/ttyACM1") {
			t.Fatalf("expected verbose re-enumeration log, got:\n%s", stderr.String())
		}
	})
}
