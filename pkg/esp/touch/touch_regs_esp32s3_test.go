//go:build esp32s3

// Host checks for the S3 touch register table and channel->GPIO map.
package touch

import "testing"

func TestRegistersS3(t *testing.T) {
	if touchRtcBase != 0x60008000 || touchRtcioBase != 0x60008400 ||
		touchSensBase != 0x60008800 || touchIoMuxBase != 0x60009000 ||
		touchGpioBase != 0x60004000 {
		t.Fatal("peripheral bases drifted")
	}
	if rtcTouchCtrl1 != 0x108 || rtcTouchCtrl2 != 0x10C || rtcTouchScanCtrl != 0x110 ||
		rtcTouchSlpThres != 0x114 || rtcTouchFilterCtrl != 0x11C || rtcTouchTimeoutCtl != 0x124 ||
		rtcTouchDac != 0x14C || rtcTouchDac1 != 0x150 || rtcIntClr != 0x4C {
		t.Fatal("RTC_CNTL touch offsets drifted")
	}
	if sensTouchConf != 0x5C || sensTouchThres1 != 0x64 || sensTouchChnSt != 0x9C || sensTouchStatus1 != 0xA4 {
		t.Fatal("SENS touch offsets drifted")
	}
	if rtcioTouchPadBase != 0x84 || rtcioTouchPadStep != 4 || rtcioGpioEnableW1TC != 0x14 {
		t.Fatal("RTCIO touch pad facts drifted")
	}
	if touchIoMuxFirstOffset != 0x04 || touchGpioEnableW1TC != 0x28 {
		t.Fatal("IO_MUX/GPIO facts drifted")
	}
	if rtcTouchClkGateEn != 1<<31 || rtcTouchReset != 1<<29 || rtcTouchForceDoneVal != 3<<27 ||
		rtcTouchXpdWaitSh != 17 || rtcTouchXpdWaitMsk != 0xFF<<17 ||
		rtcTouchStartForce != 1<<16 || rtcTouchSlpTimerEn != 1<<13 || rtcTouchDbias != 1<<12 {
		t.Fatal("TOUCH_CTRL2 fields drifted")
	}
	if rtcTouchMeasNumSh != 16 || rtcTouchMeasNumMsk != 0xFFFF<<16 || rtcTouchSleepCyclesMsk != 0xFFFF {
		t.Fatal("TOUCH_CTRL1 fields drifted")
	}
	if rtcTouchScanPadMapSh != 10 || rtcTouchScanPadMapMsk != 0x7FFF<<10 || rtcTouchInactiveConn != 1<<8 {
		t.Fatal("TOUCH_SCAN_CTRL fields drifted")
	}
	if rtcTouchFilterEn != 1<<31 || rtcTouchFilterModeSh != 28 || rtcTouchDebounceSh != 25 ||
		rtcTouchHysteresisSh != 23 || rtcTouchNoiseThresSh != 21 || rtcTouchConfig2Sh != 19 ||
		rtcTouchConfig1Sh != 15 || rtcTouchJitterStepSh != 11 || rtcTouchSmoothSh != 9 ||
		rtcTouchBypassNoise != 1<<8 || rtcTouchBypassNn != 1<<7 {
		t.Fatal("TOUCH_FILTER_CTRL fields drifted")
	}
	if rtcTouchTimeoutNumMsk != 0x3FFFFF || rtcTouchTimeoutEn != 1<<22 {
		t.Fatal("TOUCH_TIMEOUT_CTRL fields drifted")
	}
	if sensTouchDataSelSh != 16 || sensTouchDataSelMsk != 3<<16 || sensTouchStatusClr != 1<<15 ||
		sensTouchOutEnMsk != 0x7FFF {
		t.Fatal("SAR_TOUCH_CONF fields drifted")
	}
	if sensTouchChannelClrSh != 15 || sensTouchChannelClrM != 0x7FFF<<15 ||
		sensTouchPadActiveMsk != 0x7FFF || sensTouchMeasDone != 1<<31 {
		t.Fatal("SAR_TOUCH_CHN_ST fields drifted")
	}
	if sensTouchThreshMsk != 0x3FFFFF || sensTouchPadDataMsk != 0x3FFFFF {
		t.Fatal("threshold/data field width drifted")
	}
	if rtcioTouchPadMuxSel != 1<<19 || rtcioTouchPadXpd != 1<<20 || rtcioTouchPadFunIE != 1<<13 ||
		rtcioTouchPadRue != 1<<27 || rtcioTouchPadRde != 1<<28 {
		t.Fatal("RTCIO touch pad fields drifted")
	}
	if touchIoMuxFunIE != 1<<9 || touchIoMuxFunPU != 1<<8 || touchIoMuxFunPD != 1<<7 ||
		touchIoMuxMcuSelGpio != 1<<12 {
		t.Fatal("IO_MUX fields drifted")
	}
	if touchRtcFastHz != 20_000_000 || touchRtcSlowHz != 136_000 {
		t.Fatal("RTC clock rates drifted")
	}
	if touchChargeSpeed != 7 || touchVoltLimH != 11 || touchVoltLimL != 0 {
		t.Fatal("sample defaults drifted")
	}
	if touchBmJitterPkg != 6 || touchBmJitterHw != 7 || touchPinBase != 1 {
		t.Fatal("filter/channel mapping drifted")
	}
	if rtcTouchIntAll != 1<<4|1<<6|1<<7|1<<8|1<<18|1<<20 {
		t.Fatal("touch interrupt mask drifted")
	}
}
