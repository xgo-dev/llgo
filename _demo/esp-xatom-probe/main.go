// xatom ESP32-S3 board probe: board power hold and pin setup through
// pkg/esp/xatom, followed by read-only AXP2101 and QMI8658 I2C probes, an
// ML307Y AT handshake and a CEM5861G-M11 radar frame wait. Output is one
// line per step so a serial capture shows which device answered.
package main

import (
	"errors"
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/axp2101"
	"github.com/xgo-dev/llgo/pkg/esp/i2c"
	"github.com/xgo-dev/llgo/pkg/esp/ml307"
	"github.com/xgo-dev/llgo/pkg/esp/qmi8658"
	"github.com/xgo-dev/llgo/pkg/esp/radar"
	"github.com/xgo-dev/llgo/pkg/esp/rmt"
	"github.com/xgo-dev/llgo/pkg/esp/uart"
	"github.com/xgo-dev/llgo/pkg/esp/xatom"
)

const i2cSpeedHz = 400_000

func main() {
	println("xatom-probe: begin")
	if err := xatom.HoldPower(); err != nil {
		println("xatom-probe: power hold err:", err.Error())
	} else {
		println("xatom-probe: power hold ok (GPIO", xatom.PowerHold, ")")
	}
	if err := xatom.InitAmp(); err != nil {
		println("xatom-probe: amp init err:", err.Error())
	} else {
		println("xatom-probe: amp init ok (GPIO", xatom.PAAmp, "off)")
	}
	if err := xatom.InitButton(); err != nil {
		println("xatom-probe: button init err:", err.Error())
	} else {
		println("xatom-probe: button init ok (GPIO", xatom.ButtonPin, ")")
	}
	probeLED()

	bus, err := xatom.OpenI2C()
	if err != nil {
		println("xatom-probe: i2c open err:", err.Error())
	} else {
		println("xatom-probe: i2c open ok SDA", xatom.I2CSDA, "SCL", xatom.I2CSCL)
		probeAXP(bus)
		probeQMI(bus)
		_ = bus.Close()
	}

	probeML307()
	probeRadar()
	probeButton()
	println("xatom-probe: done")
}

func hex2(v uint8) string {
	const digits = "0123456789abcdef"
	return string([]byte{digits[v>>4], digits[v&0x0f]})
}

func flowName(f axp2101.ChargeFlow) string {
	switch f {
	case axp2101.FlowStandby:
		return "standby"
	case axp2101.FlowCharging:
		return "charging"
	case axp2101.FlowDischarging:
		return "discharging"
	default:
		return "reserved"
	}
}

func phaseName(p axp2101.ChargePhase) string {
	switch p {
	case axp2101.PhaseTrickle:
		return "trickle"
	case axp2101.PhasePrecharge:
		return "precharge"
	case axp2101.PhaseCC:
		return "CC"
	case axp2101.PhaseCV:
		return "CV"
	case axp2101.PhaseDone:
		return "done"
	case axp2101.PhaseStop:
		return "stop"
	default:
		return "reserved"
	}
}

func readReg(dev *i2c.Device, reg uint8) (uint8, error) {
	var b [1]byte
	if err := dev.WriteRead([]byte{reg}, b[:]); err != nil {
		return 0, err
	}
	return b[0], nil
}

func probeAXP(bus *i2c.Bus) {
	dev, err := bus.Device(axp2101.Addr, i2cSpeedHz)
	if err != nil {
		println("xatom-probe: axp2101 device err:", err.Error())
		return
	}
	defer dev.Close()
	pmic, err := axp2101.New(dev)
	if err != nil {
		println("xatom-probe: axp2101 new err:", err.Error())
		return
	}
	id, err := pmic.Probe()
	if err != nil {
		println("xatom-probe: axp2101 probe err:", err.Error(), "chip id=0x"+hex2(id))
		if id == 0 {
			return
		}
	} else {
		println("xatom-probe: axp2101 chip id=0x"+hex2(id), "OK")
	}
	st, err := pmic.Status()
	if err != nil {
		println("xatom-probe: axp2101 status err:", err.Error())
		return
	}
	println("xatom-probe: axp2101 status raw00=0x"+hex2(st.Raw[0]),
		"raw01=0x"+hex2(st.Raw[1]), "battery=", st.BatteryPresent,
		"vbus=", st.VBUSPresent, "charging=", st.Charging,
		"flow=", flowName(st.Flow), "phase=", phaseName(st.Phase))

	adcEn, err := readReg(dev, axp2101.RegAdcEnable)
	if err == nil {
		vh, errH := readReg(dev, axp2101.RegBatteryADC)
		vl, errL := readReg(dev, 0x35)
		soc, errS := readReg(dev, axp2101.RegSOC)
		if errH != nil || errL != nil || errS != nil {
			println("xatom-probe: axp2101 raw regs partial err")
		} else {
			rawMV := (int(vh&0x1f) << 8) | int(vl)
			println("xatom-probe: axp2101 regs adc_en=0x"+hex2(adcEn),
				"vbat_hi=0x"+hex2(vh), "vbat_lo=0x"+hex2(vl),
				"vbat_raw=", rawMV, "soc=0x"+hex2(soc))
		}
	} else {
		println("xatom-probe: axp2101 adc_en read err:", err.Error())
	}

	b, err := pmic.Battery()
	if err != nil {
		println("xatom-probe: axp2101 battery err:", err.Error())
		return
	}
	println("xatom-probe: axp2101 battery present=", b.Present,
		"charging=", b.Charging, "mv=", b.Millivolts, "mv_valid=", b.VoltageValid,
		"percent=", b.Percent, "percent_valid=", b.PercentValid)
}

func probeQMI(bus *i2c.Bus) {
	dev, err := bus.Device(qmi8658.Addr, i2cSpeedHz)
	if err != nil {
		println("xatom-probe: qmi8658 device err:", err.Error())
		return
	}
	defer dev.Close()
	imu, err := qmi8658.New(dev)
	if err != nil {
		println("xatom-probe: qmi8658 new err:", err.Error())
		return
	}
	id, err := imu.Probe()
	if err != nil {
		println("xatom-probe: qmi8658 probe err:", err.Error(), "who_am_i=0x"+hex2(id))
		return
	}
	println("xatom-probe: qmi8658 who_am_i=0x"+hex2(id), "OK")
	if err := imu.Init(); err != nil {
		println("xatom-probe: qmi8658 init err:", err.Error())
		return
	}
	println("xatom-probe: qmi8658 init ok")
	time.Sleep(150 * time.Millisecond)
	for i := 0; i < 2; i++ {
		s, err := imu.Read()
		if err != nil {
			println("xatom-probe: qmi8658 read err:", err.Error())
			return
		}
		println("xatom-probe: qmi8658 sample", i, "status=0x"+hex2(s.Status),
			"accel=", s.Accel[0], s.Accel[1], s.Accel[2],
			"gyro=", s.Gyro[0], s.Gyro[1], s.Gyro[2])
		time.Sleep(50 * time.Millisecond)
	}
}

func probeML307() {
	cfg := ml307.DefaultConfig()
	println("xatom-probe: ml307 open power=GPIO", cfg.Power, "dtr=GPIO", cfg.DTR,
		"uart", cfg.Port, "tx=", cfg.TX, "rx=", cfg.RX, "baud=", cfg.Baud)
	modem, err := ml307.Open(cfg)
	if err != nil {
		println("xatom-probe: ml307 open err:", err.Error())
		return
	}
	defer modem.Close()
	if err := modem.Init(2000); err != nil {
		println("xatom-probe: ml307 init err:", err.Error())
		return
	}
	println("xatom-probe: ml307 init ok")
	for _, cmd := range []string{"AT", "ATI", "AT+GMR", "AT+CPIN?", "AT+CSQ"} {
		resp, err := modem.AT(cmd, 3000)
		if err != nil {
			println("xatom-probe: ml307", cmd, "err:", err.Error())
			continue
		}
		println("xatom-probe: ml307", cmd, "->", resp)
	}
	reg, err := modem.CEReg(3000)
	if err != nil {
		println("xatom-probe: ml307 AT+CEREG? err:", err.Error())
	} else {
		println("xatom-probe: ml307 CEREG stat=", reg.Stat, "registered=", reg.Registered)
	}
}

func probeRadar() {
	cfg := radar.DefaultConfig()
	println("xatom-probe: radar open uart", cfg.Port, "tx=", cfg.TX, "rx=", cfg.RX,
		"baud=", cfg.Baud, "wait 3s")
	r, err := radar.Open(cfg)
	if err != nil {
		println("xatom-probe: radar open err:", err.Error())
		return
	}
	defer r.Close()
	targets, err := r.Read(3000)
	if err != nil {
		if errors.Is(err, radar.ErrTimeout) || errors.Is(err, uart.ErrTimeout) {
			println("xatom-probe: radar timeout (no target frame)")
		} else {
			println("xatom-probe: radar read err:", err.Error())
		}
		return
	}
	for i, t := range targets {
		println("xatom-probe: radar target", i, "id=", t.ID, "state=", t.State,
			"dist_cm=", t.DistanceCm, "speed_cm_s=", t.SpeedCmS,
			"az=", t.Azimuth, "el=", t.Elevation, "signal=", t.Signal)
	}
}

// WS2812 timing at the RMT 10 MHz tick (100 ns): bit 0 is 0.3 us high /
// 0.9 us low; bit 1 is 0.9 us high / 0.3 us low. One pixel (24 symbols) fits
// the single RMT channel send limit; the strip is four pixels on GPIO40.
var (
	ledBit0 = rmt.Symbol{Dur0: 3, Level0: true, Dur1: 9, Level1: false}
	ledBit1 = rmt.Symbol{Dur0: 9, Level0: true, Dur1: 3, Level1: false}
)

func ledSymbols(r, g, b uint8) [24]rmt.Symbol {
	var syms [24]rmt.Symbol
	n := 0
	for _, v := range [3]uint8{g, r, b} {
		for bit := 7; bit >= 0; bit-- {
			if v&(1<<uint(bit)) != 0 {
				syms[n] = ledBit1
			} else {
				syms[n] = ledBit0
			}
			n++
		}
	}
	return syms
}

func probeLED() {
	if err := rmt.ConfigureTX(rmt.TX0, xatom.LEDPin); err != nil {
		println("xatom-probe: led config err:", err.Error())
		return
	}
	syms := ledSymbols(0, 0, 8) // first pixel blue, GRB order, dim
	if err := rmt.Send(rmt.TX0, syms[:]); err != nil {
		println("xatom-probe: led send err:", err.Error())
		return
	}
	println("xatom-probe: led ok (GPIO", xatom.LEDPin, "pixels", xatom.LEDCount, ")")
}

func probeButton() {
	println("xatom-probe: button initial pressed=", xatom.ButtonPressed(),
		"(watch 2s for GPIO", xatom.ButtonPin, " events)")
	last := xatom.ButtonPressed()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cur := xatom.ButtonPressed()
		if cur != last {
			println("xatom-probe: button event pressed=", cur)
			last = cur
		}
		time.Sleep(20 * time.Millisecond)
	}
	println("xatom-probe: button final pressed=", last)
}
