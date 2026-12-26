//go:build esp32s31

// Host checks for the S31 touch register table (the file carries only the
// chip tag, so a hosted `go test -tags esp32s31` compiles it). Every
// expected value is cross-checked against the IDF headers cited in the
// source files.
package touch

import "testing"

// TestTouchRegisterBase pins the windows and offsets the backend touches.
func TestTouchRegisterBase(t *testing.T) {
	if touchAonBase != 0x20705000 || touchSensBase != 0x20816000 {
		t.Fatalf("aon/sens base = %#x/%#x (reg_base.h:88,109)", touchAonBase, touchSensBase)
	}
	if touchPmuBase != 0x20704000 || touchLpClkrst != 0x20710000 {
		t.Fatalf("pmu/lpclkrst base = %#x/%#x (reg_base.h:87,92)", touchPmuBase, touchLpClkrst)
	}
	for _, tc := range []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"CLK_CTRL", touchClkCtrlOff, 0x2C},
		{"PWR_CTRL", touchPwrCtrlOff, 0x204},
		{"SCAN_CTRL1", aonScanCtrl1, 0x04},
		{"SCAN_CTRL2", aonScanCtrl2, 0x08},
		{"WORK", aonWork, 0x0C},
		{"WORK_MEAS_NUM", aonWorkMeasN, 0x10},
		{"FILTER1", aonFilter1, 0x14},
		{"FILTER2", aonFilter2, 0x18},
		{"FILTER3", aonFilter3, 0x1C},
		{"CLR", aonClr, 0x28},
		{"FREQ0_SCAN_PARA", aonFreq0Para, 0x30},
		{"MUX0", aonMux0, 0x40},
		{"MUX1", aonMux1, 0x44},
		{"PAD0_TH0", aonPadTh0, 0x48},
		{"INT_RAW", sensIntRaw, 0x00},
		{"CHN_STATUS", sensChnStatus, 0x10},
		{"STATUS_0", sensStatus0, 0x14},
	} {
		if tc.got != tc.want {
			t.Fatalf("%s offset = %#x, want %#x", tc.name, tc.got, tc.want)
		}
	}
	if aonThStride != 0x0C {
		t.Fatalf("PADx stride = %#x, want 0xc (PAD1_TH0 0x54 - PAD0_TH0 0x48)", aonThStride)
	}
}

// TestTouchFieldBits pins the field masks the backend drives.
func TestTouchFieldBits(t *testing.T) {
	// SCAN_CTRL1: scan_pad_map [16:2], xpd_wait [31:17]
	// (touch_aon_struct.h).
	if aonScanPadMapMsk != 0x7FFF<<2 || aonXpdWaitMsk != 0x7FFF<<17 {
		t.Fatal("scan map / xpd_wait masks drifted")
	}
	// WORK: div_num0 [24:22], out_sel b25, out_gate b27.
	if aonDivNum0Msk != 0x7<<22 || aonOutSel != 1<<25 || aonOutGate != 1<<27 {
		t.Fatal("work div/out_sel/out_gate drifted")
	}
	// WORK_MEAS_NUM: meas_num0 [29:20] - the charge count field
	// (touch_ll_set_charge_times).
	if aonMeasNum0Msk != 0x3FF<<20 {
		t.Fatal("charge count field drifted")
	}
	// PMU: sleep_cycles [15:0], timer b30, force_done b31
	// (pmu_reg.h:4188-4212).
	if touchSleepCycMsk != 0xFFFF || touchTimerEn != 1<<30 || touchForceDone != 1<<31 {
		t.Fatal("PMU touch power bits drifted")
	}
	// FILTER1 layout (touch_aon_reg.h:195-276): the reset defaults the
	// driver leaves alone are nn_limit 5 and approach_limit 80.
	if aonFilterEn != 1<<16 || aonDebounceMsk != 0x7<<29 {
		t.Fatal("filter_en/debounce drifted")
	}
	if aonOutenMsk != 0x7FFF<<15 || aonBypassNoise != 1<<30 || aonBypassNn != 1<<31 {
		t.Fatal("filter2 outen/bypass drifted")
	}
	// MUX0: data_sel [9:8] (LL types 2/3), freq_sel [11:10], fsm_en b29.
	if aonDataSelMsk != 0x3<<8 || aonFreqSelMsk != 0x3<<10 || aonFsmEn != 1<<29 {
		t.Fatal("mux0 fields drifted")
	}
	// Threshold field [31:16] (touch_ll_set_chan_active_threshold).
	if aonThMsk != 0xFFFF<<16 || aonThSh != 16 {
		t.Fatal("threshold field drifted")
	}
	// SENS: pad_active [14:0] in CHN_STATUS, pad_data [15:0] in STATUS_n.
	if sensPadActiveMsk != 0x7FFF || sensPadDataMsk != 0xFFFF {
		t.Fatal("sens data masks drifted")
	}
	// Tick sources: RTC_FAST defaults to the 40 MHz XTAL, RTC_SLOW to the
	// ~136 kHz RC (clk_tree_defs.h:123-127,55-56).
	if touchRtcFastHz != 40_000_000 || touchRtcSlowHz != 136_000 {
		t.Fatal("nominal tick sources drifted")
	}
}

// TestTouchChannelMap pins the channel-to-GPIO table the analog-pad step
// uses (touch_sensor_channel.h TOUCH_PAD_NUMx_GPIO_NUM).
func TestTouchChannelMap(t *testing.T) {
	for ch, want := range map[ChannelID]int32{
		0: 6, 1: 7, 2: 8, 3: 9, 4: 10, 5: 11, 6: 12,
		7: 13, 8: 14, 9: 15, 10: 16, 11: 17, 12: 18, 13: 19,
	} {
		if got := GPIO(ch); got != want {
			t.Fatalf("GPIO(%d) = %d, want %d", ch, got, want)
		}
	}
	if GPIO(-1) != -1 || GPIO(14) != -1 {
		t.Fatal("out-of-range channels must report -1")
	}
}
