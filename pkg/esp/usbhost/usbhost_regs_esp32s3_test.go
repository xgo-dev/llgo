//go:build esp32s3

package usbhost

import "testing"

func TestChipInitS3(t *testing.T) {
	reg := newMapRegs()
	// Non-drive-strength bits in the IO_MUX registers must survive the
	// read-modify-write.
	reg.words[s3IomuxBase+s3IomuxGpio19] = 1<<10 | 0x5
	reg.words[s3IomuxBase+s3IomuxGpio20] = 1 << 10
	// Pre-set the OTG pad controls that chipInit must clear.
	reg.words[s3UsbWrapBase+s3UsbWrapOtgConf] = s3OtgPhySel | s3OtgAhbClkForce | s3OtgPhyClkForce | s3OtgDpPullup | s3OtgDmPullup

	if err := chipInit(reg); err != nil {
		t.Fatalf("chipInit: %v", err)
	}

	if v := reg.Read(s3SysBase + s3SysPeripClkEn); v&s3SysUsbClkEn == 0 {
		t.Fatalf("perip_clk_en = 0x%x, want USB clock on", v)
	}
	if v := reg.Read(s3SysBase + s3SysPeripRstEn); v&s3SysUsbRst != 0 {
		t.Fatalf("perip_rst_en = 0x%x, want USB reset released", v)
	}
	if v := reg.Read(s3RtcBase + s3RtcUsbConf); v&(s3RtcSwHwUsbPhyEn|s3RtcSwUsbPhySel) != s3RtcSwHwUsbPhyEn|s3RtcSwUsbPhySel {
		t.Fatalf("usb_conf = 0x%x, want internal PHY selected", v)
	}
	otg := reg.Read(s3UsbWrapBase + s3UsbWrapOtgConf)
	if otg&s3OtgPhySel != 0 || otg&s3OtgAhbClkForce != 0 || otg&s3OtgPhyClkForce != 0 {
		t.Fatalf("otg_conf = 0x%x, want internal PHY + forced clocks cleared", otg)
	}
	if otg&s3OtgDpPullup != 0 || otg&s3OtgDmPullup != 0 {
		t.Fatalf("otg_conf = 0x%x, want pull-ups off in host mode", otg)
	}
	if otg&(s3OtgPadEnable|s3OtgPadPullOvr|s3OtgDpPulldown|s3OtgDmPulldown) != s3OtgPadEnable|s3OtgPadPullOvr|s3OtgDpPulldown|s3OtgDmPulldown {
		t.Fatalf("otg_conf = 0x%x, want pads enabled with pull-downs", otg)
	}
	inSel := func(sig int) uint32 {
		return reg.Read(s3GpioBase + s3GpioInSelOff + uintptr(sig)*4)
	}
	if inSel(s3SigOtgIddig) != s3GpioInZero || inSel(s3SigOtgAvalid) != s3GpioInOne ||
		inSel(s3SigOtgBvalid) != s3GpioInZero || inSel(s3SigOtgVbusvald) != s3GpioInOne {
		t.Fatalf("OTG sense inputs: id=%d avalid=%d bvalid=%d vbus=%d",
			inSel(s3SigOtgIddig), inSel(s3SigOtgAvalid), inSel(s3SigOtgBvalid), inSel(s3SigOtgVbusvald))
	}
	for _, off := range []uintptr{s3IomuxGpio19, s3IomuxGpio20} {
		v := reg.Read(s3IomuxBase + off)
		if v&s3IomuxFunDrvM != s3IomuxFunDrv3 {
			t.Fatalf("io_mux[0x%x] = 0x%x, want 40 mA drive", off, v)
		}
	}
	if v := reg.Read(s3IomuxBase + s3IomuxGpio19); v&0x5 != 0x5 {
		t.Fatalf("io_mux GPIO19 = 0x%x, unrelated bits lost", v)
	}
	if chipUSBBase != 0x60080000 {
		t.Fatalf("chipUSBBase = 0x%x", chipUSBBase)
	}
}
