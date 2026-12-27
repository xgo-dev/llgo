// Radio-path probe for the ESP32-S31 BTDM controller.
//
// Diagnostic split for "classic BR/EDR is silent over the air": the same
// BTDM controller also runs BLE, so the demo brings up classic (name +
// discoverable + SPP server) and a BLE advertisement side by side.
//
// Verdicts read off the peer scanner:
//   BLE advertisement visible, classic inquiry still silent
//     -> radio + PHY are alive; the fault is BREDR-specific (controller
//        config / scan-mode timing / BREDR RF calibration).
//   BLE advertisement also invisible
//     -> common path: the radio itself never started (clock, PHY bring-up,
//        controller task) - everything else is moot until that is fixed.
//
// Build: llgo build -target esp32s31-flash -goroutine-stack-size 8192 -obin -o app.bin .
package main

import (
	"time"
	_ "unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/ble"
	"github.com/xgo-dev/llgo/pkg/esp/bt"
)

//go:linkname btClockDump C.llgo_bt_clock_dump
func btClockDump()

//go:linkname trapCountGet C.llgo_osal_trap_count_get
func trapCountGet() uint32

//go:linkname isrYieldGet C.llgo_osal_isr_yield_get
func isrYieldGet() uint32

//go:linkname isrPcLastGet C.llgo_osal_isr_pc_last_get
func isrPcLastGet() uint32

//go:linkname btIntrDiag C.llgo_bt_intr_diag
func btIntrDiag()

//go:linkname btEmsDump C.llgo_bt_ems_dump
func btEmsDump()

//go:linkname btIntrLineDump C.llgo_bt_intr_line_dump
func btIntrLineDump()

//go:linkname btIsrSlotsDump C.llgo_osal_isr_slots_dump
func btIsrSlotsDump()

//go:linkname btPmuDump C.llgo_bt_pmu_dump
func btPmuDump()

func main() {
	println("=== bt-radio-probe: classic + BLE side by side ===")
	btPmuDump()

	if err := bt.Init(); err != nil {
		println("FAIL bt.Init:", err.Error())
		return
	}
	println("B1 PASS bt.Init ready=", bt.Ready())
	btClockDump()

	// BLE advertising asserts inside the controller firmware (id 711) and is
	// disabled for the classic-radio verdict; re-enable for the BLE verdict
	// once the scheduler issue is closed.
	const bleAdv = false
	if bleAdv {
		if err := ble.Init(); err != nil {
			println("WARN ble.Init:", err.Error())
		} else {
			btEmsDump()
			op, err := ble.StartAdvertising(ble.AdvParams{Name: "s31-radioprobe"})
			if err != nil {
				println("FAIL StartAdvertising:", err.Error())
			} else {
				println("adv submitted op=", int(op))
			}
		}
	}

	if err := bt.SetName("llgo-classic"); err != nil {
		println("FAIL SetName:", err.Error())
	}
	if err := bt.SetDiscoverable(true); err != nil {
		println("FAIL SetDiscoverable:", err.Error())
	}
	if err := bt.SPPListen(bt.SPPOptions{SCN: 1, Name: "llgo-classic-spp"}); err != nil {
		println("FAIL SPPListen:", err.Error())
		return
	}
	println("SPP listening SCN=1; resident accept loop - board is discoverable now")

	// Interrupt-delivery verdict: does the BT radio interrupt actually reach
	// the OSAL dispatcher while the server idles? Rising trap count = the
	// line fires and something consumes it; flat count with a growing
	// yield count = unregistered lines; both flat = the interrupt never
	// arrives.
	for i := 0; i < 5; i++ {
		if i == 1 {
			btIntrDiag()
		}
		c0, y0 := trapCountGet(), isrYieldGet()
		time.Sleep(2 * time.Second)
		println("irq probe", i, "trap", int(trapCountGet()-c0), "yield", int(isrYieldGet()-y0), "pc=0x", pcHex(isrPcLastGet()))
		if i == 2 {
			btIntrLineDump()
			btIsrSlotsDump()
		}
	}

	// Resident accept loop: the board stays discoverable and accept-waiting
	// indefinitely, so the peer can run inquiry/l2ping/rfcomm at leisure.
	round := 0
	for {
		round++
		conn, err := bt.SPPAccept(60000)
		if err != nil {
			if err == bt.ErrBusy {
				time.Sleep(1 * time.Second)
				continue
			}
			println("accept round", round, "err:", err.Error())
			continue
		}
		println("round", round, "CONNECTED handle=", int(conn.Handle()), "addr=", conn.AddrString())

		// B4 data exchange: 25 x 512 B frames (0x30+seq), then a 1 KiB marker back.
		const wantFrames = 25
		const frameLen = 512
		buf := make([]byte, frameLen)
		rxTotal, bad := 0, 0
		for frame := 0; frame < wantFrames; frame++ {
			got := 0
			for got < frameLen {
				n, rerr := conn.Read(buf[got:], 5000)
				if rerr != nil || n <= 0 {
					break
				}
				got += n
			}
			if got != frameLen {
				println("short frame", frame, "got", got)
				bad++
				break
			}
			ok := true
			for i := 0; i < frameLen; i++ {
				if buf[i] != byte(0x30+frame+i) {
					ok = false
					break
				}
			}
			if !ok {
				bad++
				println("bad frame", frame)
			}
			rxTotal += got
		}
		println("rx=", rxTotal, "bad=", bad)

		marker := make([]byte, 1024)
		for i := 0; i < len(marker); i++ {
			marker[i] = byte(0x40 + i)
		}
		sent, werr := conn.Write(marker, 5000)
		println("markerSent=", sent == len(marker), "sent=", sent, "err=", werr == nil)

		conn.Close()
		println("round", round, "done; back to accept")
	}
}

func pcHex(v uint32) string {
	const digits = "0123456789abcdef"
	buf := make([]byte, 8)
	for i := 0; i < 8; i++ {
		buf[7-i] = digits[(v>>(uint(i)*4))&0xf]
	}
	return string(buf)
}
