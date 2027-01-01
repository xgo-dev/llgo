package main

import (
	"time"
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/adc"
	"github.com/xgo-dev/llgo/pkg/esp/temp"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

//go:linkname sarBegin C.probe_sar_begin
func sarBegin() int32

//go:linkname sarEnd C.probe_sar_end
func sarEnd()

//go:linkname entropyReady C.probe_ready
func entropyReady() int32

//go:linkname tryFill C.probe_try_fill
func tryFill(buf unsafe.Pointer, n uintptr) int32

//go:linkname fillRandom C.probe_fill
func fillRandom(buf unsafe.Pointer, n uintptr)

const sampleBytes = 256
const windows = 4

func fnv1a(b []byte) uint32 {
	var h uint32 = 2166136261
	for _, c := range b {
		h ^= uint32(c)
		h *= 16777619
	}
	return h
}

func knownPRNGByte(i int) byte {
	// Old non-crypto osGetRandom xorshift64 + fixed seed, as one known
	// deterministic stream a broken port might accidentally reproduce.
	s := uint64(0x9e3779b97f4a7c15)
	for j := 0; j <= i/8; j++ {
		s ^= s >> 12
		s ^= s << 25
		s ^= s >> 27
	}
	return byte(s * 0x2545f4914f6cdd1d >> (uint(i%8) * 8))
}

func main() {
	println("entropy: start")
	var one [16]byte
	println("GATE_OFF ready", entropyReady(), "fill", tryFill(unsafe.Pointer(&one[0]), 4))

	samples := make([]byte, 0, sampleBytes*windows)
	hist := [256]uint32{}
	var bitOnes [8]uint32
	prngMatch := 0
	hashes := make([]uint32, 0, windows)

	for w := 0; w < windows; w++ {
		if rc := sarBegin(); rc != 0 {
			println("SAR_BEGIN_FAIL", w, rc)
			return
		}
		ready := entropyReady()
		rc := tryFill(unsafe.Pointer(&one[0]), 4)
		blk := make([]byte, sampleBytes)
		fillRandom(unsafe.Pointer(&blk[0]), sampleBytes)
		sarEnd()
		after := entropyReady()
		afterFill := tryFill(unsafe.Pointer(&one[0]), 4)
		if ready != 1 || rc != 0 || after != 0 || afterFill != -1 {
			println("SAR_GATE_FAIL", w, ready, rc, after, afterFill)
			return
		}
		h := fnv1a(blk)
		hashes = append(hashes, h)
		println("SAR_WINDOW", w, "fnv", h)
		for _, b := range blk {
			hist[b]++
			samples = append(samples, b)
			for bit := 0; bit < 8; bit++ {
				if b&(1<<uint(bit)) != 0 {
					bitOnes[bit]++
				}
			}
			if b == knownPRNGByte(len(samples)-1) {
				prngMatch++
			}
		}
	}

	unique := 0
	var maxCount uint32
	var chi2 int64
	total := int64(len(samples))
	expected := total / 256
	for _, c := range hist {
		if c != 0 {
			unique++
		}
		if c > maxCount {
			maxCount = c
		}
		d := int64(c) - expected
		chi2 += d * d * 100 / expected
	}
	println("ENTROPY_STAT bytes", len(samples), "unique", unique, "maxCount", maxCount, "chi2x100", int32(chi2))
	for bit := 0; bit < 8; bit++ {
		println("BIT", bit, bitOnes[bit], "/", len(samples))
	}
	println("PRNG_MATCH", prngMatch, "/", len(samples))
	// Block-to-block equality and known-PRNG equality must be absent.
	distinct := true
	for i := 1; i < len(hashes); i++ {
		if hashes[i] == hashes[0] {
			distinct = false
		}
	}
	println("HASH_DISTINCT", distinct)

	// Exclusive window must reject ADC and temperature sensor claims.
	if rc := sarBegin(); rc != 0 {
		println("SAR_EXCL_BEGIN_FAIL", rc)
		return
	}
	adcBusy := adc.Init(adc.Unit1, adc.Opts{})
	t1 := temp.DefaultOpts()
	tempBusy := temp.Install(t1)
	sarEnd()
	println("EXCLUSION adc_busy", adcBusy != nil, "temp_busy", tempBusy != nil)

	// The SAR block must remain usable after the entropy windows.
	adcErr := adc.Init(adc.Unit1, adc.Opts{})
	if adcErr == nil {
		_ = adc.Config(adc.Pin(0), adc.Atten11dB)
		raw, err := adc.Read(adc.Pin(0))
		println("ADC_AFTER raw", raw, "err", err == nil)
		_ = adc.Deinit(adc.Unit1)
	} else {
		println("ADC_AFTER init_err", adcErr.Error())
	}

	tempErr := temp.Install(temp.DefaultOpts())
	if tempErr == nil {
		if err := temp.Start(); err == nil {
			mc, rerr := temp.ReadMilliC()
			println("TEMP_AFTER milli", mc, "err", rerr == nil)
			_ = temp.Stop()
		}
		_ = temp.Uninstall()
	} else {
		println("TEMP_AFTER install_err", tempErr.Error())
	}

	// RF-active path: Setup/Start enables the PHY entropy source; Stop closes
	// it again. No credentials or network traffic are used here.
	if err := wifi.Setup(); err != nil {
		println("WIFI_SETUP_FAIL", err.Error())
		return
	}
	println("AFTER_SETUP ready", entropyReady())
	if err := wifi.SetModeSTA(); err != nil {
		println("WIFI_MODE_FAIL", err.Error())
		return
	}
	println("AFTER_MODE ready", entropyReady())
	if err := wifi.Start(); err != nil {
		println("WIFI_START_FAIL", err.Error())
		return
	}
	println("AFTER_START_IMMEDIATE ready", entropyReady())
	if err := wifi.ScanStart(false); err == nil {
		println("SCAN_STARTED")
	} else {
		println("SCAN_START_FAIL", err.Error())
	}
	for i := 0; i < 30; i++ {
		time.Sleep(10 * time.Millisecond)
		if entropyReady() != 0 {
			println("RF_READY_AFTER_MS", (i+1)*10)
			break
		}
	}
	rfReady := entropyReady()
	rfRC := tryFill(unsafe.Pointer(&one[0]), 8)
	println("RF_GATE ready", rfReady, "fill", rfRC, "fnv", fnv1a(one[:8]))
	_ = wifi.Stop()
	println("RF_GATE_AFTER ready", entropyReady(), "fill", tryFill(unsafe.Pointer(&one[0]), 4))
	println("entropy: PASS")
}
