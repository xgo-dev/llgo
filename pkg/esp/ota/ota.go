// Package ota implements ESP32 over-the-air firmware updates for llgo
// bare-metal targets that boot through the ESP-IDF second-stage bootloader
// (esp32c3-flash, esp32s3-psram-flash and esp32s31-flash).
//
// An update downloads an application image (the llgo -obin output) from an
// HTTP or HTTPS URL into the inactive OTA partition, validating the image
// header, segments, app descriptor, XOR checksum and appended SHA-256 as the
// bytes arrive. C3 and S31 stream directly to flash; the ESP32-S3 OTA target
// stages the image in 16 KiB chunks in its PSRAM-backed heap first because
// its polled WiFi ISR cannot survive a flash cache suspend during sector
// erase. Only after the partition is written and read back successfully does
// it write a new entry to the otadata
// partition selecting the new slot; Restart reboots into it. A failed
// download or a corrupted image leaves both the inactive partition and the
// boot selection untouched.
//
// esp32s3-psram-flash uses the second-stage bootloader and OTA slots; the
// plain esp32s3 target still boots directly from ROM at 0x0 and has no
// partition table.
package ota

import (
	"sync"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
	"github.com/xgo-dev/llgo/pkg/esp/internal/flash"
)

// updateMu serialises Update: the update target and otadata selection are
// single shared resources.
var updateMu sync.Mutex

// memSink collects a download in fixed-size chunks when the target cannot
// keep its radio alive across a flash erase (see bufferUpdate). Chunking
// avoids the 1.5-2x transient allocation of a growing []byte, which matters
// on the ESP32-S3's ~3 MiB PSRAM GC heap: a 1.5 MiB OTA slot image must fit
// without a second full copy while append grows.
const memSinkChunkSize = 16 * 1024

type memSink struct {
	chunks [][]byte
	length uint64
	limit  uint64
}

func (m *memSink) Write(p []byte) error {
	if len(p) == 0 {
		return nil
	}
	if m.limit != 0 && (m.length > m.limit || uint64(len(p)) > m.limit-m.length) {
		return esperr.Wrap("esp/ota: stage", ErrImageTooLarge)
	}
	for len(p) > 0 {
		if n := len(m.chunks); n == 0 || len(m.chunks[n-1]) >= memSinkChunkSize {
			m.chunks = append(m.chunks, make([]byte, 0, memSinkChunkSize))
		}
		i := len(m.chunks) - 1
		c := m.chunks[i]
		space := memSinkChunkSize - len(c)
		n := len(p)
		if n > space {
			n = space
		}
		c = append(c, p[:n]...)
		m.chunks[i] = c
		m.length += uint64(n)
		p = p[n:]
	}
	return nil
}

// writeTo replays the staged chunks through the flash sink in order.
func (m *memSink) writeTo(sink imageSink) error {
	for _, c := range m.chunks {
		if len(c) == 0 {
			continue
		}
		if err := sink.Write(c); err != nil {
			return err
		}
	}
	return nil
}

// Device is the flash device an update reads from and programs. It is the
// same device interface pkg/esp/fs and pkg/esp/internal/flash use, so
// DefaultDevice returns the chip's real SPI flash and host tests supply a
// fake.
type Device = flash.Device

// DefaultDevice returns the flash device of the running chip.
func DefaultDevice() (Device, error) {
	dev := flash.Default()
	if dev == nil {
		return nil, esperr.Wrap("esp/ota: flash device", ErrUnsupported)
	}
	return dev, nil
}

// Error sentinels. Every error returned by this package wraps one of these
// or an error from the flash/network layer, so errors.Is classifies them.
var (
	ErrInvalidArg        = esperr.New("esp/ota: invalid argument")
	ErrUnsupported       = esperr.New("esp/ota: unsupported on this target")
	ErrInvalidPartition  = esperr.New("esp/ota: invalid partition")
	ErrNoOTAData         = esperr.New("esp/ota: no otadata partition")
	ErrNoOTAApp          = esperr.New("esp/ota: no OTA app partition")
	ErrNoInactiveSlot    = esperr.New("esp/ota: no inactive OTA slot")
	ErrNoOTASelection    = esperr.New("esp/ota: no active OTA selection")
	ErrBadImage          = esperr.New("esp/ota: invalid application image")
	ErrImageTooLarge     = esperr.New("esp/ota: image exceeds partition")
	ErrChipMismatch      = esperr.New("esp/ota: image chip mismatch")
	ErrFlashModeMismatch = esperr.New("esp/ota: image flash mode mismatch")
	ErrShortRead         = esperr.New("esp/ota: short read")
	ErrTrailingData      = esperr.New("esp/ota: trailing data after image")
	ErrVerifyFailed      = esperr.New("esp/ota: read-back verification failed")
	ErrInvalidURL        = esperr.New("esp/ota: invalid URL")
	ErrHTTPStatus        = esperr.New("esp/ota: unexpected HTTP status")
	ErrHTTPProtocol      = esperr.New("esp/ota: malformed HTTP response")
	ErrTooManyRedirects  = esperr.New("esp/ota: too many redirects")
)

// isErr reports whether err is target or unwraps to it, without importing
// the stdlib errors package.
func isErr(err, target error) bool {
	for err != nil {
		if err == target {
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// Config configures one Update. The zero value uses 10 second dial and I/O
// timeouts; HTTPS requires either TLS.RootCAs or TLS.InsecureSkipVerify.
type Config struct {
	// TimeoutMs bounds name resolution and TCP/TLS connect for each request.
	TimeoutMs int32
	// IOTimeoutMs bounds each flash write and connection read/write.
	IOTimeoutMs int32
	// TLS configures HTTPS: server name, root CAs, verification mode and
	// minimum protocol version. It is unused for http:// URLs.
	TLS *TLSConfig
}

// Result reports what Update wrote and selected.
type Result struct {
	// Running is the partition the bootloader booted this firmware from.
	Running Partition
	// Target is the inactive OTA partition the new image was written to.
	Target Partition
	// Image is the validated new image.
	Image ImageInfo
	// BootSeq is the otadata sequence number written to select Target.
	BootSeq uint32
}

// Status describes the current OTA state for diagnostics.
type Status struct {
	// Running is the partition the bootloader booted this firmware from.
	Running Partition
	// RunningDesc is the app descriptor in Running, when HasRunningDesc.
	RunningDesc    AppDesc
	HasRunningDesc bool
	// Layout holds the OTA partitions found in the partition table.
	Layout *Layout
	// ActiveOTAData is the otadata sector index (0 or 1) of the valid
	// selection entry, or -1 when no entry is valid.
	ActiveOTAData int
	// OTASeq and OTAState are from the active entry when ActiveOTAData >= 0.
	OTASeq   uint32
	OTAState uint32
	// Target is the inactive slot the next Update would write, when
	// HasTarget.
	Target    Partition
	HasTarget bool
}

// GetStatus returns the current running partition, its app descriptor, the
// active otadata selection and the inactive update target.
func GetStatus(dev Device) (*Status, error) {
	if dev == nil {
		return nil, ErrInvalidArg
	}
	lay, err := FindLayout(dev)
	if err != nil {
		return nil, err
	}
	running, err := lay.running(dev)
	if err != nil {
		return nil, err
	}
	st := &Status{Running: running, Layout: lay, ActiveOTAData: -1}
	desc, ok, err := readAppDesc(dev, running)
	if err != nil {
		return nil, err
	}
	if ok {
		st.RunningDesc = desc
		st.HasRunningDesc = true
	}
	if lay.HasOTAData {
		od, err := readOTAData(dev, lay.OTAData)
		if err != nil {
			return nil, err
		}
		if idx := selectOtaEntry(&od.entries); idx >= 0 {
			st.ActiveOTAData = idx
			st.OTASeq = od.entries[idx].otaSeq
			st.OTAState = od.entries[idx].otaState
		}
	}
	if target, err := lay.nextUpdate(running); err == nil {
		st.Target = target
		st.HasTarget = true
	}
	return st, nil
}

// Update downloads the application image at url into the inactive OTA
// partition, validates it, reads it back and switches the boot selection to
// it. It does not reboot; call Restart (or UpdateAndRestart) afterwards.
//
// The image must match the running image's chip id and SPI flash mode (when
// those are known) and must carry an appended SHA-256 digest. Any failure
// before the boot selection is written leaves otadata untouched, so the
// board keeps booting its previous firmware.
func Update(dev Device, url string, cfg *Config) (*Result, error) {
	if dev == nil {
		return nil, ErrInvalidArg
	}
	// OTA writes the one inactive partition and the one otadata pair: two
	// concurrent updates would interleave flash writes, so they are
	// serialised package-wide.
	updateMu.Lock()
	defer updateMu.Unlock()
	lay, err := FindLayout(dev)
	if err != nil {
		return nil, err
	}
	running, err := lay.running(dev)
	if err != nil {
		return nil, err
	}
	target, err := lay.nextUpdate(running)
	if err != nil {
		return nil, err
	}
	sink, err := newFlashSink(dev, target)
	if err != nil {
		return nil, err
	}

	opts := imageOpts{
		partitionOffset: target.Offset,
		partitionSize:   target.Size,
		sink:            sink,
	}
	var staged *memSink
	if bufferUpdate {
		staged = &memSink{limit: uint64(target.Size)}
		opts.sink = staged
	}
	chipID, hdrSPIMode, ok, err := readImageHeader(dev, running)
	if err != nil {
		return nil, err
	}
	if ok {
		opts.checkChip, opts.chipID = true, chipID
		opts.checkHeaderSPIMode, opts.headerSPIMode = true, hdrSPIMode
	} else if defaultChipID != 0 {
		opts.checkChip, opts.chipID = true, defaultChipID
	}
	if desc, ok, err := readAppDesc(dev, running); err != nil {
		return nil, err
	} else if ok && desc.SPIFlashMode != 0 {
		opts.checkSPIMode, opts.spiMode = true, desc.SPIFlashMode
	}

	info, err := fetchAndParse(url, cfg, &opts)
	if err != nil {
		return nil, err
	}
	if staged != nil {
		if staged.length != uint64(info.Length) {
			return nil, ErrVerifyFailed
		}
		if err := staged.writeTo(sink); err != nil {
			return nil, err
		}
	}

	// Read the written partition back and validate it end to end before
	// touching otadata: a flash write failure must never switch the boot
	// slot.
	back := &flashReader{dev: dev, base: target.Offset, size: info.Length}
	binfo, err := parseImage(back, &imageOpts{
		partitionOffset: target.Offset,
		partitionSize:   target.Size,
	})
	if err != nil {
		return nil, esperr.Wrap("esp/ota: read-back verification", err)
	}
	if binfo.Length != info.Length || binfo.SHA256 != info.SHA256 || binfo.ChipID != info.ChipID {
		return nil, ErrVerifyFailed
	}

	seq, err := setBootSlot(dev, lay, target.Slot)
	if err != nil {
		return nil, err
	}
	return &Result{
		Running: running,
		Target:  target,
		Image:   *info,
		BootSeq: seq,
	}, nil
}

// UpdateAndRestart performs Update and, on success, reboots the chip into
// the new firmware.
func UpdateAndRestart(dev Device, url string, cfg *Config) error {
	if _, err := Update(dev, url, cfg); err != nil {
		return err
	}
	return Restart()
}
