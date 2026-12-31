// Baremetal peripheral smoke test and bench: GPIO, hardware I2C, SPI master,
// UART, ADC and I2S through pkg/esp on a plain `llgo build -target ...`
// binary, with no ESP-IDF and no FreeRTOS in the link.
//
// It is the runnable artefact behind the non-IDF backends: the ESP-IDF path
// is covered by the _demo/esp-idf-* projects, which need idf.py and a whole
// component tree, while this one runs the same API calls a baremetal program
// makes and nothing else.
//
// Two output groups:
//
//   - smoke checks, one fixed line each, compared against golden/ (the
//     gpio/i2c/spi/uart/adc verdicts and the deterministic emulator model
//     answers);
//   - bm-bench lines, cycle-counter measurements of the driver paths (the
//     numbers move with every code change and are deliberately excluded
//     from the golden comparison; the report tabulates them).
//
// What the emulator can and cannot prove is in README.md; the short
// version is that esp-emu executes the register sequences, models the I2C
// ACK bit and a register file at 0x50, models SPI master transaction
// completion (an unconnected MISO line reads 0xff), models UART ports at
// their configured baud, and models the SAR ADC oneshot path - so a
// mismatch here is the model's answer, not a driver bug, and the answer on
// hardware is a separate question.
package main

import (
	"github.com/xgo-dev/llgo/pkg/esp/adc"
	"github.com/xgo-dev/llgo/pkg/esp/bmperf"
	"github.com/xgo-dev/llgo/pkg/esp/gpio"
	"github.com/xgo-dev/llgo/pkg/esp/i2c"
	"github.com/xgo-dev/llgo/pkg/esp/i2s"
	"github.com/xgo-dev/llgo/pkg/esp/spi"
	"github.com/xgo-dev/llgo/pkg/esp/temp"
	"github.com/xgo-dev/llgo/pkg/esp/touch"
	"github.com/xgo-dev/llgo/pkg/esp/uart"
)

const (
	// loopbackPin carries the GPIO check (a plain pad on both supported
	// SoCs; see the original gpio/i2c demo notes).
	loopbackPin = 3
	// sdaPin / sclPin are the ESP32-C3 devkit defaults and the pair the
	// ESP-IDF examples use.
	sdaPin = 8
	sclPin = 9
	// The SPI quad and the UART pair: the pins the IDF examples route, so
	// a board wired for those works here too. MOSI 11 / MISO 12 / SCLK 13 /
	// CS 10; UART1 TX 17 / RX 18.
	spiMOSI = 11
	spiMISO = 12
	spiSCLK = 13
	spiCS   = 10
	uartTX  = 17
	uartRX  = 18
	// adcPin is ADC1 channel 0 (GPIO42), the first analog pad.
	adcPin = 42
	// The I2S codec quad, the same pads the esp-idf-audiocheck demo wires
	// for the ES8311: MCLK 52, BCLK 53, WS 55, DOUT 56, DIN 54.
	i2sMCLK = -1
	i2sBCLK = 53
	i2sWS   = 55
	i2sDOUT = 56
	i2sDIN  = 54
)

func main() {
	println("esp-baremetal-periph: gpio + i2c + spi + uart + adc + i2s + touch + temp, no esp-idf")
	checkGPIO()
	checkI2C()
	checkSPI()
	checkUART()
	checkADC()
	checkI2S()
	checkTouch()
	checkTemp()
	println("esp-baremetal-periph: done")
}

// ---- GPIO (unchanged from the gpio/i2c round) ----

func checkGPIO() {
	p := gpio.Pin(loopbackPin)
	if err := p.SetDirection(gpio.Output, gpio.PullNone); err != nil {
		println("gpio loopback error:", err.Error())
		return
	}
	if err := p.SetLevel(true); err != nil {
		println("gpio loopback error:", err.Error())
		return
	}
	high := p.GetLevel()
	if err := p.SetLevel(false); err != nil {
		println("gpio loopback error:", err.Error())
		return
	}
	low := p.GetLevel()
	if high && !low {
		println("gpio loopback ok")
		return
	}
	println("gpio loopback mismatch high=", high, "low=", low)
}

// ---- I2C (unchanged from the gpio/i2c round) ----

func checkI2C() {
	bus, err := i2c.NewBus(sdaPin, sclPin)
	if err != nil {
		println("i2c scan error:", err.Error())
		return
	}
	found, err := bus.Scan(0x08, 0x77)
	if err != nil {
		println("i2c scan error:", err.Error())
		return
	}
	println("i2c scan found=" + dec(len(found)))
	for _, addr := range found {
		println("i2c scan addr=0x" + hex2(addr))
	}
	if len(found) == 0 {
		_ = bus.Close()
		return
	}
	readRegister(bus, found[0])
	bulkTransfer(bus, found[0])
	_ = bus.Close()
}

func readRegister(bus *i2c.Bus, addr uint8) {
	dev, err := bus.Device(addr, i2c.SpeedStandard)
	if err != nil {
		println("i2c register error:", err.Error())
		return
	}
	defer dev.Close()
	var buf [1]byte
	if err := dev.ReadReg(0x00, buf[:]); err != nil {
		println("i2c register read failed:", err.Error())
		return
	}
	println("i2c register read reg=0x00 val=0x" + hex2(buf[0]))
}

func bulkTransfer(bus *i2c.Bus, addr uint8) {
	dev, err := bus.Device(addr, i2c.SpeedStandard)
	if err != nil {
		println("i2c bulk error:", err.Error())
		return
	}
	defer dev.Close()
	var wr [41]byte
	wr[0] = 0x00
	for i := 1; i < len(wr); i++ {
		wr[i] = uint8(0x10 + i*7)
	}
	if err := dev.Write(wr[:]); err != nil {
		println("i2c bulk write failed:", err.Error())
		return
	}
	println("i2c bulk write len=41 ok")
	var rd [40]byte
	if err := dev.ReadReg(0x00, rd[:]); err != nil {
		println("i2c bulk read failed:", err.Error())
		return
	}
	println("i2c bulk read len=40 ok")
	bad := 0
	for i := 0; i < len(rd); i++ {
		if rd[i] != wr[i+1] {
			bad++
		}
	}
	if bad == 0 {
		println("i2c bulk verify ok")
		return
	}
	println("i2c bulk verify mismatch=" + dec(bad))
}

// ---- SPI ----

func checkSPI() {
	if err := spi.Init(spiMOSI, spiMISO, spiSCLK, spiCS, spi.Freq10MHz); err != nil {
		println("spi init error:", err.Error())
		return
	}
	khz, err := spi.ActualFreqKHz()
	if err != nil || khz != 10000 {
		println("spi init freq error:", errText(err), " khz=", khz)
		return
	}
	println("spi init ok khz=" + dec(int(khz)))

	// Full-duplex transfer: the transaction completes, the RX half drains
	// from the W registers (an unconnected MISO line reads 0xff on the
	// emulator - the model's answer, recorded in golden).
	cmd := []byte{0x9F, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
	var rx [8]byte
	if n, err := spi.Transfer(cmd, rx[:]); err != nil || n != 8 {
		println("spi transfer error:", errText(err), " n=", n)
		return
	}
	println("spi transfer n=8 ok rx0=0x" + hex2(rx[0]))

	// The register-read shape: two transactions, MOSI idle in the read half.
	var id [4]byte
	if err := spi.WriteRead(cmd[:4], id[:]); err != nil {
		println("spi write-read error:", errText(err))
		return
	}
	println("spi write-read ok")

	// A transfer wider than one FIFO: 128 bytes split into two 64-byte
	// chunks under one CS select.
	big := make([]byte, 128)
	var bigrx [128]byte
	for i := range big {
		big[i] = uint8(i)
	}
	if n, err := spi.Transfer(big, bigrx[:]); err != nil || n != 128 {
		println("spi bulk error:", errText(err), " n=", n)
		return
	}
	println("spi bulk n=128 ok")

	if err := spi.Deinit(); err != nil {
		println("spi deinit error:", errText(err))
		return
	}
	println("spi deinit ok")

	benchSPI()
}

// benchSPI measures the full-duplex driver path: 64-byte transactions (one
// FIFO chunk, the hot shape) and one 2048-byte transfer (32 chunks under
// one CS select). cycles/byte is a retired-instruction metric on the
// emulator; on hardware it is wall time at the configured clock.
func benchSPI() {
	if err := spi.Init(spiMOSI, spiMISO, spiSCLK, spiCS, spi.Freq10MHz); err != nil {
		println("bm-bench spi init error:", errText(err))
		return
	}
	defer spi.Deinit()

	// 64-byte full duplex x 64 reps.
	var tx [64]byte
	var rx [64]byte
	for i := range tx {
		tx[i] = uint8(i * 3)
	}
	start := bmperf.Cycles()
	reps := 64
	for i := 0; i < reps; i++ {
		if _, err := spi.Transfer(tx[:], rx[:]); err != nil {
			println("bm-bench spi fd64 error:", errText(err))
			return
		}
	}
	perByte := (bmperf.Elapsed(start)) / (uint32(reps) * 64)
	println("bm-bench spi fd64 cyc/byte=" + dec(int(perByte)))

	// One 2048-byte transfer: 32 CS-held chunks.
	big := make([]byte, 2048)
	rxbig := make([]byte, 2048)
	start = bmperf.Cycles()
	if _, err := spi.Transfer(big, rxbig); err != nil {
		println("bm-bench spi fd2048 error:", errText(err))
		return
	}
	perByte = bmperf.Elapsed(start) / 2048
	println("bm-bench spi fd2048 cyc/byte=" + dec(int(perByte)))
}

// ---- UART ----

func checkUART() {
	if err := uart.Init(uart.UART1, uartTX, uartRX, 115200); err != nil {
		println("uart init error:", errText(err))
		return
	}
	println("uart init ok")

	// The write-and-drain path: 128 bytes through the FIFO, bounded flush.
	var msg [128]byte
	for i := range msg {
		msg[i] = uint8(i)
	}
	n, err := uart.Write(uart.UART1, msg[:])
	if err != nil || n != len(msg) {
		println("uart write error:", errText(err), " n=", n)
		return
	}
	if err := uart.FlushOutput(uart.UART1, 200); err != nil {
		println("uart flush error:", errText(err))
		return
	}
	println("uart write-drain n=128 ok")

	// RX: nothing drives UART1 on a bare smoke board, so the honest answer
	// is the read timeout - which is itself a check of the bounded wait.
	var rb [16]byte
	rn, _ := uart.Read(uart.UART1, rb[:], 20)
	if rn == 0 {
		println("uart rx timeout ok")
	} else {
		println("uart rx n=" + dec(int(rn)) + " b0=0x" + hex2(rb[0]))
	}

	benchUART()
	if err := uart.Deinit(uart.UART1); err != nil {
		println("uart deinit error:", errText(err))
		return
	}
	println("uart deinit ok")
}

// benchUART times the 128-byte write-and-drain. On the emulator the FIFO
// drain happens in virtual time, so the cycle count measures the driver's
// own store loop; at a real 115200 baud line the drain dominates (128 bytes
// = ~11 ms of wire = ~1.8M cycles at 160 MHz).
func benchUART() {
	var msg [128]byte
	start := bmperf.Cycles()
	n, err := uart.Write(uart.UART1, msg[:])
	if err != nil || n != 128 {
		println("bm-bench uart write error:", errText(err))
		return
	}
	if err := uart.FlushOutput(uart.UART1, 500); err != nil {
		println("bm-bench uart flush error:", errText(err))
		return
	}
	perByte := bmperf.Elapsed(start) / uint32(128)
	println("bm-bench uart tx128 cyc/byte=" + dec(int(perByte)))

	// The RX poll cost: one empty-fifo poll round trip.
	start = bmperf.Cycles()
	reps := 1000
	for i := 0; i < reps; i++ {
		if _, err := uart.Available(uart.UART1); err != nil {
			println("bm-bench uart avail error:", errText(err))
			return
		}
	}
	perPoll := bmperf.Elapsed(start) / uint32(reps)
	println("bm-bench uart poll cyc=" + dec(int(perPoll)))
}

// ---- ADC ----

func checkADC() {
	ver, err := adc.CaliEfuseVersion()
	if err != nil {
		println("adc efuse version error:", errText(err))
		return
	}
	println("adc efuse version=" + dec(int(ver)))
	if err := adc.Init(adc.Unit1, adc.DefaultOpts()); err != nil {
		println("adc init error:", errText(err))
		return
	}
	if err := adc.Config(adcPin, adc.Atten0dB); err != nil {
		println("adc config error:", errText(err))
		return
	}
	println("adc init config ok")
	raw, err := adc.Read(adcPin)
	if err != nil {
		println("adc read error:", errText(err))
		return
	}
	mv, err := adc.ReadMillivolts(adcPin)
	if err != nil {
		println("adc mv error:", errText(err))
		return
	}
	println("adc read raw=" + dec(int(raw)) + " mv=" + dec(int(mv)))
	benchADC()
	if err := adc.Deinit(adc.Unit1); err != nil {
		println("adc deinit error:", errText(err))
		return
	}
	println("adc deinit ok")
}

// benchADC times single conversions: the whole software path per sample -
// pattern program, trigger, bounded done poll, result fetch - on an
// emulator whose conversion completes immediately in virtual time, so the
// number is the driver's instruction cost per conversion.
func benchADC() {
	reps := 100
	start := bmperf.Cycles()
	for i := 0; i < reps; i++ {
		if _, err := adc.Read(adcPin); err != nil {
			println("bm-bench adc read error:", errText(err))
			return
		}
	}
	perConv := bmperf.Elapsed(start) / uint32(reps)
	println("bm-bench adc conv cyc=" + dec(int(perConv)))
}

// ---- formatting helpers (println cannot print hex; fmt would pull the
// whole formatting machinery into the image) ----

func hex2(v uint8) string {
	const digits = "0123456789abcdef"
	return string([]byte{digits[v>>4], digits[v&0x0F]})
}

func dec(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	var buf [12]byte
	i := len(buf)
	u := uint64(v)
	if neg {
		u = uint64(-int64(v))
	}
	for u > 0 {
		i--
		buf[i] = byte('0' + u%10)
		u /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// errText renders an error for the log: "nil" for success, the Error() text
// otherwise.
func errText(err error) string {
	if err == nil {
		return "nil"
	}
	return err.Error()
}

// ---- I2S (the audio round) ----

// checkI2S runs the standard-Philips playback/capture smoke: the ES8311
// target shape (16 kHz, 16-bit, stereo), one TX write and one RX read, and
// the bench line. The emu models the AHB-GDMA + I2S data path, so the
// write/read verdicts here reflect the descriptor-ring handshake; the
// golden pins the counts, the report tabulates the bench.
func checkI2S() {
	ch, err := i2s.NewChannel(true)
	if err != nil {
		println("i2s tx new error:", errText(err))
		return
	}
	if err := ch.ConfigureStd(i2s.StdConfig{
		MCLK: i2sMCLK, BCLK: i2sBCLK, WS: i2sWS, DOUT: i2sDOUT, DIN: -1,
		Bits: i2s.Bits16, Stereo: true, SampleRate: 16000,
	}); err != nil {
		println("i2s tx init error:", errText(err))
		return
	}
	println("i2s tx init ok")
	if err := ch.Enable(); err != nil {
		println("i2s tx enable error:", errText(err))
		return
	}
	buf := make([]byte, 1024)
	for i := range buf {
		buf[i] = byte(i)
	}
	// The emu's GDMA model stops at the first suc_eof without handing the
	// descriptor back, so this poll handshake times out there; on silicon
	// the ring streams and the same call reports n=1024. Either way the
	// section carries on to the RX probe.
	n, err := ch.Write(buf)
	if err != nil {
		println("i2s tx write n=" + dec(n) + " err=" + errText(err))
	} else {
		println("i2s tx write n=" + dec(n))
		benchI2S(ch)
	}
	if err := ch.Disable(); err != nil {
		println("i2s tx disable error:", errText(err))
		return
	}
	if err := ch.Close(); err != nil {
		println("i2s tx close error:", errText(err))
		return
	}
	println("i2s tx close ok")

	rx, err := i2s.NewChannel(false)
	if err != nil {
		println("i2s rx new error:", errText(err))
		return
	}
	if err := rx.ConfigureStd(i2s.StdConfig{
		MCLK: -1, BCLK: i2sBCLK, WS: i2sWS, DOUT: -1, DIN: i2sDIN,
		Bits: i2s.Bits16, Stereo: true, SampleRate: 16000,
	}); err != nil {
		println("i2s rx init error:", errText(err))
		return
	}
	if err := rx.Enable(); err != nil {
		println("i2s rx enable error:", errText(err))
		return
	}
	// Same handshake story as the TX probe: silicon hands the freshly
	// written descriptors back; the emu model reports what it models.
	rbuf := make([]byte, 1024)
	m, err := rx.Read(rbuf)
	if err != nil {
		println("i2s rx read n=" + dec(m) + " err=" + errText(err))
	} else {
		println("i2s rx read n=" + dec(m))
		// Frame 2 of the fed ramp (L=2, R=14): bytes 8..11 prove the DMA
		// wrote the source samples into the ring buffers.
		println("i2s rx head=" + dec(int(rbuf[8])) + "," + dec(int(rbuf[9])) + "," +
			dec(int(rbuf[10])) + "," + dec(int(rbuf[11])))
		benchI2SRx(rx)
	}
	if err := rx.Disable(); err != nil {
		println("i2s rx disable error:", errText(err))
		return
	}
	if err := rx.Close(); err != nil {
		println("i2s rx close error:", errText(err))
		return
	}
	println("i2s rx close ok")
}

// benchI2S times the write path: 64 rounds of 1024 bytes against the
// running ring, reported as cycles per byte (the ring-handshake cost; the
// DMA moves the payload itself).
func benchI2S(ch *i2s.Channel) {
	buf := make([]byte, 1024)
	var total uint32
	for r := 0; r < 64; r++ {
		start := bmperf.Cycles()
		if _, err := ch.Write(buf); err != nil {
			println("i2s bench write error:", errText(err))
			return
		}
		total += bmperf.Elapsed(start) / 1024
	}
	println("bm-bench i2s write cyc/byte=" + dec(int(total/64)))
}

// benchI2SRx times the read path: rounds of 1024 bytes drained from the
// running RX ring, reported per byte over the rounds that completed. The
// emu feeds its source once and stops the engine, so silicon reaches the
// full 64 rounds while the emu answers with the first round only.
func benchI2SRx(rx *i2s.Channel) {
	buf := make([]byte, 1024)
	var total uint32
	rounds := 0
	for r := 0; r < 64; r++ {
		start := bmperf.Cycles()
		if _, err := rx.Read(buf); err != nil {
			break
		}
		total += bmperf.Elapsed(start) / 1024
		rounds++
	}
	if rounds == 0 {
		println("bm-bench i2s read stalled")
		return
	}
	println("bm-bench i2s read cyc/byte=" + dec(int(total/uint32(rounds))) + " rounds=" + dec(rounds))
}

// ---- touch (the S31's v3 touch sensor) ----

// checkTouch runs the sensor's smoke: the default sample config, the
// default filter, one configured channel with a starter threshold, a
// start/scan/read round and the teardown. The emu executes the register
// sequence but does not model the charge-discharge measurement, so the
// data words answer the model's constant (see README); the poll line is
// the diffing poll's honest no-change answer.
func checkTouch() {
	if err := touch.Init(touch.DefaultOpts()); err != nil {
		println("touch init error:", errText(err))
		return
	}
	println("touch init ok")
	if err := touch.ConfigFilter(touch.DefaultFilter()); err != nil {
		println("touch filter error:", errText(err))
		return
	}
	println("touch filter ok")
	if err := touch.Config(touch.Chan2, touch.ChanOpts{ActiveThreshold: 100}); err != nil {
		println("touch config error:", errText(err))
		return
	}
	println("touch config ch2 ok")
	if err := touch.Start(); err != nil {
		println("touch start error:", errText(err))
		return
	}
	println("touch start ok")
	smooth, err := touch.Read(touch.Chan2)
	if err != nil {
		println("touch read error:", errText(err))
		return
	}
	base, err := touch.Baseline(touch.Chan2)
	if err != nil {
		println("touch baseline error:", errText(err))
		return
	}
	println("touch read ch2 smooth=" + dec(int(smooth)) + " bench=" + dec(int(base)))
	benchTouch(touch.Chan2)
	if _, ok := touch.PollEvent(); ok {
		println("touch poll event=yes")
	} else {
		println("touch poll none")
	}
	if err := touch.Stop(); err != nil {
		println("touch stop error:", errText(err))
		return
	}
	println("touch stop ok")
	if err := touch.Deinit(); err != nil {
		println("touch deinit error:", errText(err))
		return
	}
	println("touch deinit ok")
}

// benchTouch times the read path (mux write + STATUS fetch) and the poll
// path (CHN_STATUS fetch + diff) - the call-path cycles the performance
// gate tracks when the emulator cannot model the measurement itself.
func benchTouch(ch touch.ChannelID) {
	reps := 1000
	start := bmperf.Cycles()
	for i := 0; i < reps; i++ {
		if _, err := touch.Read(ch); err != nil {
			println("touch bench read error:", errText(err))
			return
		}
	}
	println("bm-bench touch read cyc=" + dec(int(bmperf.Elapsed(start)/uint32(reps))))
	start = bmperf.Cycles()
	for i := 0; i < reps; i++ {
		touch.PollEvent()
	}
	println("bm-bench touch poll cyc=" + dec(int(bmperf.Elapsed(start)/uint32(reps))))
}

// ---- temp (the S31's tsens block) ----

// checkTemp runs the sensor's smoke: the default -10..80 window (the
// middle range row by accuracy - the rows are narrow, the driver rejects
// a span no row covers), start, one milli-degree read, the read-path
// bench, and the teardown. The emu executes the register sequence and the
// analog-I2C bridge writes but models no die, so the reading answers the
// model's constant (see README).
func checkTemp() {
	if err := temp.Install(temp.DefaultOpts()); err != nil {
		println("temp install error:", errText(err))
		return
	}
	println("temp install ok")
	if err := temp.Start(); err != nil {
		println("temp start error:", errText(err))
		return
	}
	println("temp start ok")
	milli, err := temp.ReadMilliC()
	if err != nil {
		println("temp read error:", errText(err))
		return
	}
	println("temp read milli=" + dec(int(milli)))
	benchTemp()
	if err := temp.Stop(); err != nil {
		println("temp stop error:", errText(err))
		return
	}
	println("temp stop ok")
	if err := temp.Uninstall(); err != nil {
		println("temp uninstall error:", errText(err))
		return
	}
	println("temp uninstall ok")
}

// benchTemp times the read path: the hal conversion, the range check and
// the milli rounding per call.
func benchTemp() {
	reps := 1000
	var total uint32
	for i := 0; i < reps; i++ {
		start := bmperf.Cycles()
		if _, err := temp.ReadMilliC(); err != nil {
			println("temp bench read error:", errText(err))
			return
		}
		total += bmperf.Elapsed(start)
	}
	println("bm-bench temp read cyc=" + dec(int(total/uint32(reps))))
}
