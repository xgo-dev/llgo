// Bare-metal ESP32-C3 NVS persistence probe (no FreeRTOS, no ESP-IDF).
//
// Build:
//   llgo build -target esp32c3-flash -obin -o app.bin .
//
// Exercises real internal SPI flash NVS partition:
//   N1: nvs.Init() + ReadStats()
//   N2: Read persistent boot counter, increment, commit, verify across resets
//   N3: U8 / I32 / U64 / String / Blob round-trip + uncommitted discard on Close
//   N4: Keys() + Delete() + Deinit() / re-Init() remount from flash
package main

import (
	"github.com/xgo-dev/llgo/pkg/esp/esperr"
	"github.com/xgo-dev/llgo/pkg/esp/nvs"
)

func main() {
	println("=== esp32c3 baremetal pkg/esp/nvs probe ===")

	// Gate N1: Init + ReadStats
	if err := nvs.Init(); err != nil {
		println("N1 FAIL Init:", err.Error())
		return
	}
	st, err := nvs.ReadStats()
	if err != nil {
		println("N1 FAIL ReadStats:", err.Error())
		return
	}
	println("N1 PASS Init stats used=", int(st.Used), "free=", int(st.Free), "avail=", int(st.Available), "total=", int(st.Total), "ns=", int(st.Namespaces))

	// Gate N2: Persistent boot counter across hard resets
	ns, err := nvs.Open("llgo_demo")
	if err != nil {
		println("N2 FAIL Open:", err.Error())
		return
	}
	var boot int32
	if v, gerr := ns.GetI32("boot_cnt"); gerr == nil {
		boot = v
	} else if esperr.Code(gerr) != 0x1102 {
		println("N2 FAIL GetI32 boot_cnt:", gerr.Error())
		return
	}
	boot++
	if err := ns.SetI32("boot_cnt", boot); err != nil {
		println("N2 FAIL SetI32:", err.Error())
		return
	}

	// Gate N3: Uncommitted value discarded on Close; committed values survive remount
	if err := ns.SetU8("tmp_drop", 77); err != nil {
		println("N3 FAIL SetU8 tmp_drop:", err.Error())
		return
	}
	if err := ns.Close(); err != nil {
		println("N3 FAIL Close:", err.Error())
		return
	}

	ns, err = nvs.Open("llgo_demo")
	if err != nil {
		println("N3 FAIL Reopen:", err.Error())
		return
	}
	if _, gerr := ns.GetU8("tmp_drop"); esperr.Code(gerr) != 0x1102 {
		println("N3 FAIL uncommitted key survived Close")
		return
	}

	if err := ns.SetI32("boot_cnt", boot); err != nil {
		println("N3 FAIL SetI32 boot_cnt:", err.Error())
		return
	}
	if err := ns.SetU8("ver", 2); err != nil {
		println("N3 FAIL SetU8:", err.Error())
		return
	}
	if err := ns.SetU64("magic", 0x1122334455667788); err != nil {
		println("N3 FAIL SetU64:", err.Error())
		return
	}
	if err := ns.SetString("note", "llgo-baremetal-nvs"); err != nil {
		println("N3 FAIL SetString:", err.Error())
		return
	}
	blob := []byte{0xDE, 0xAD, 0xBE, 0xEF, 0x00, 0x42, 0x99}
	if err := ns.SetBlob("bin", blob); err != nil {
		println("N3 FAIL SetBlob:", err.Error())
		return
	}
	if err := ns.Commit(); err != nil {
		println("N3 FAIL Commit:", err.Error())
		return
	}
	_ = ns.Close()
	println("N2 PASS boot_cnt committed =", int(boot))

	// Gate N4: Deinit -> Init full flash remount + verify all types + Keys + Delete
	if err := nvs.Deinit(); err != nil {
		println("N4 FAIL Deinit:", err.Error())
		return
	}
	if err := nvs.Init(); err != nil {
		println("N4 FAIL Re-Init:", err.Error())
		return
	}
	ns2, err := nvs.Open("llgo_demo")
	if err != nil {
		println("N4 FAIL Open after remount:", err.Error())
		return
	}
	gotBoot, err := ns2.GetI32("boot_cnt")
	if err != nil || gotBoot != boot {
		println("N4 FAIL boot_cnt mismatch got=", int(gotBoot), "want=", int(boot))
		return
	}
	gotVer, err := ns2.GetU8("ver")
	if err != nil || gotVer != 2 {
		println("N4 FAIL ver mismatch")
		return
	}
	gotMagic, err := ns2.GetU64("magic")
	if err != nil || gotMagic != 0x1122334455667788 {
		println("N4 FAIL magic mismatch")
		return
	}
	gotNote, err := ns2.GetString("note")
	if err != nil || gotNote != "llgo-baremetal-nvs" {
		println("N4 FAIL note mismatch:", gotNote)
		return
	}
	gotBlob, err := ns2.GetBlob("bin")
	if err != nil || len(gotBlob) != len(blob) {
		println("N4 FAIL blob len mismatch")
		return
	}
	for i := range blob {
		if gotBlob[i] != blob[i] {
			println("N4 FAIL blob byte mismatch at", i)
			return
		}
	}
	keys, err := ns2.Keys()
	if err != nil || len(keys) != 5 {
		println("N4 FAIL Keys count=", len(keys))
		return
	}
	// Verify Delete works cleanly (create & delete a scratch key).
	if err := ns2.SetU8("del_me", 1); err != nil {
		println("N4 FAIL SetU8 del_me:", err.Error())
		return
	}
	if err := ns2.Commit(); err != nil {
		println("N4 FAIL Commit del_me:", err.Error())
		return
	}
	if err := ns2.Delete("del_me"); err != nil {
		println("N4 FAIL Delete del_me:", err.Error())
		return
	}
	if err := ns2.Commit(); err != nil {
		println("N4 FAIL Commit delete:", err.Error())
		return
	}
	if _, gerr := ns2.GetU8("del_me"); esperr.Code(gerr) != 0x1102 {
		println("N4 FAIL deleted key still readable")
		return
	}
	_ = ns2.Close()

	st2, err := nvs.ReadStats()
	if err != nil {
		println("N4 FAIL ReadStats2:", err.Error())
		return
	}
	println("N3 PASS all types + uncommitted discard verified")
	println("N4 PASS flash remount + Keys=", len(keys), "stats used=", int(st2.Used), "ns=", int(st2.Namespaces))
	println("=== ALL DONE (NVS N1-N4 PASS boot_cnt=", int(gotBoot), ") ===")
}
