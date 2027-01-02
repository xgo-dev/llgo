//go:build esp32s31

package usbhost

import "testing"

func TestChipInitS31(t *testing.T) {
	reg := newMapRegs()
	cnnt := s31CnntSysBase + s31UsbOtg20Ctrl
	// Pre-set the PHY reference select field chipInit must clear.
	reg.words[cnnt] = s31UsbPhyrefSelM

	if err := chipInit(reg); err != nil {
		t.Fatalf("chipInit: %v", err)
	}

	if v := reg.Read(s31HpSysClkrstBase + s31UsbOtghsCtrl0); v&(s31UsbApbClkEn|s31UsbSysClkEn) != s31UsbApbClkEn|s31UsbSysClkEn {
		t.Fatalf("otghs ctrl0 = 0x%x, want APB+SYS clocks on", v)
	}
	v := reg.Read(cnnt)
	if v&s31UsbUtmifsClkEn == 0 || v&s31UsbPhyrefClkEn == 0 {
		t.Fatalf("otg20 ctrl = 0x%x, want UTMI FS and PHY-ref clocks on", v)
	}
	if v&s31UsbPhyrefSelM != 0 {
		t.Fatalf("otg20 ctrl = 0x%x, want 12 MHz PHY-ref select", v)
	}
	if v&(s31UsbPhyRstEn|s31UsbAhbRstEn|s31UsbApbRstEn) != 0 {
		t.Fatalf("otg20 ctrl = 0x%x, want resets released", v)
	}
	aliveCtrl := reg.Read(s31HpAliveBase + s31UsbOtghsCtrl)
	if aliveCtrl&(s31UsbPllForceEn|s31UsbSuspForceEn) != 0 {
		t.Fatalf("alive otghs ctrl = 0x%x, want PLL/suspend force cleared", aliveCtrl)
	}
	if aliveCtrl&s31UsbOtgSuspM == 0 {
		t.Fatalf("alive otghs ctrl = 0x%x, want OTG suspend released", aliveCtrl)
	}
	if v := reg.Read(s31HpAliveBase + s31UsbCtrl); v&(s31UsbDmPulldown|s31UsbDpPulldown) != s31UsbDmPulldown|s31UsbDpPulldown {
		t.Fatalf("alive usb ctrl = 0x%x, want D+/D- pull-downs", v)
	}
	if v := reg.Read(s31UsbUtmiBase + s31UsbUtmiFc06); v&(s31UsbLsParEn|s31UsbLsKpalv) != s31UsbLsParEn|s31UsbLsKpalv {
		t.Fatalf("utmi fc06 = 0x%x, want LS parity + keep-alive", v)
	}
	if chipUSBBase != 0x20300000 {
		t.Fatalf("chipUSBBase = 0x%x", chipUSBBase)
	}
}
