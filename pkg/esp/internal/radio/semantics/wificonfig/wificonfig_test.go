package wificonfig

import "testing"

func TestValidateMode(t *testing.T) {
	for _, m := range []int32{1, 2, 3} {
		if rc := ValidateMode(m); rc != 0 {
			t.Fatalf("ValidateMode(%d) = 0x%X, want 0", m, rc)
		}
	}
	for _, m := range []int32{-1, 0, 4} {
		if rc := ValidateMode(m); rc != ErrInvalidArg {
			t.Fatalf("ValidateMode(%d) = 0x%X, want invalid arg", m, rc)
		}
	}
}

func TestValidateSTA(t *testing.T) {
	cases := []struct {
		name             string
		ssidLen, passLen int32
		ssidNil, passNil bool
		want             int32
	}{
		{"empty", 0, 0, true, true, 0},
		{"max", 32, 64, false, false, 0},
		{"ssid too long", 33, 0, false, true, ErrInvalidArg},
		{"pass too long", 0, 65, true, false, ErrInvalidArg},
		{"negative ssid", -1, 0, false, true, ErrInvalidArg},
		{"negative pass", 0, -1, true, false, ErrInvalidArg},
		{"nil ssid", 1, 0, true, true, ErrInvalidArg},
		{"nil pass", 0, 1, true, true, ErrInvalidArg},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ValidateSTA(tc.ssidLen, tc.passLen, tc.ssidNil, tc.passNil); got != tc.want {
				t.Fatalf("ValidateSTA = 0x%X, want 0x%X", got, tc.want)
			}
		})
	}
}

func TestValidateAP(t *testing.T) {
	ok := []struct {
		name                              string
		ssidLen, passLen, channel, maxSTA int32
		auth                              int32
		nilSSID, nilPass                  bool
	}{
		{"open default", 1, 0, 0, 0, 0, false, true},
		{"wpa2 ch14 max15", 32, 8, 14, 15, 3, false, false},
		{"wpa3", 1, 63, 1, 1, 6, false, false},
		{"transition", 1, 8, 13, 4, 7, false, false},
	}
	for _, tc := range ok {
		t.Run(tc.name, func(t *testing.T) {
			if rc := ValidateAP(tc.ssidLen, tc.passLen, tc.nilSSID, tc.nilPass, tc.channel, 0, tc.maxSTA, tc.auth); rc != 0 {
				t.Fatalf("ValidateAP = 0x%X, want 0", rc)
			}
		})
	}
	bad := []struct {
		name                              string
		ssidLen, passLen, channel, maxSTA int32
		auth                              int32
		nilSSID, nilPass                  bool
		want                              int32
	}{
		{"empty ssid", 0, 0, 1, 1, 0, true, true, ErrWiFiSSID},
		{"ssid too long", 33, 0, 1, 1, 0, false, true, ErrInvalidArg},
		{"pass too long", 1, 64, 1, 1, 3, false, false, ErrInvalidArg},
		{"negative ssid", -1, 0, 1, 1, 0, false, true, ErrInvalidArg},
		{"nil ssid", 1, 0, 1, 1, 0, true, true, ErrInvalidArg},
		{"nil pass", 1, 8, 1, 1, 3, false, true, ErrInvalidArg},
		{"open with pass", 1, 8, 1, 1, 0, false, false, ErrWiFiPassword},
		{"wpa2 short pass", 1, 7, 1, 1, 3, false, false, ErrWiFiPassword},
		{"wpa2 no pass", 1, 0, 1, 1, 3, false, true, ErrWiFiPassword},
		{"bad auth", 1, 8, 1, 1, 9, false, false, ErrInvalidArg},
		{"negative channel", 1, 0, -1, 1, 0, false, true, ErrInvalidArg},
		{"channel too high", 1, 0, 15, 1, 0, false, true, ErrInvalidArg},
		{"negative maxsta", 1, 0, 1, -1, 0, false, true, ErrInvalidArg},
		{"maxsta too high", 1, 0, 1, 16, 0, false, true, ErrInvalidArg},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if got := ValidateAP(tc.ssidLen, tc.passLen, tc.nilSSID, tc.nilPass, tc.channel, 0, tc.maxSTA, tc.auth); got != tc.want {
				t.Fatalf("ValidateAP = 0x%X, want 0x%X", got, tc.want)
			}
		})
	}
	// Hidden is intentionally a truthy pass-through rather than a range check.
	if got := ValidateAP(1, 0, false, true, 1, 7, 1, 0); got != 0 {
		t.Fatalf("hidden non-zero = 0x%X", got)
	}
}

func TestPowerSaveValidation(t *testing.T) {
	for _, m := range []int32{0, 1, 2} {
		for _, mode := range []int32{1, 3} {
			if rc := ValidatePowerSave(m, mode); rc != 0 {
				t.Fatalf("ValidatePowerSave(%d,%d)=0x%X", m, mode, rc)
			}
		}
	}
	if rc := ValidatePowerSave(-1, 1); rc != ErrInvalidArg {
		t.Fatalf("negative ps = 0x%X", rc)
	}
	if rc := ValidatePowerSave(3, 1); rc != ErrInvalidArg {
		t.Fatalf("high ps = 0x%X", rc)
	}
	for _, mode := range []int32{0, 2, 4} {
		if rc := ValidatePowerSave(0, mode); rc != ErrWiFiMode {
			t.Fatalf("bad mode %d = 0x%X", mode, rc)
		}
		if rc := ValidateStationInterface(mode); rc != ErrWiFiMode {
			t.Fatalf("station interface mode %d = 0x%X", mode, rc)
		}
	}
}

func TestScanValidation(t *testing.T) {
	if rc := ValidateScan(false); rc != ErrWiFiNotStart {
		t.Fatalf("stopped scan = 0x%X", rc)
	}
	if rc := ValidateScan(true); rc != 0 {
		t.Fatalf("started scan = 0x%X", rc)
	}
	for _, tc := range []struct{ in, want int32 }{{0, 0}, {1, 1}, {-1, 1}, {2, 1}} {
		if got := NormalizeScanBlocking(tc.in); got != tc.want {
			t.Fatalf("NormalizeScanBlocking(%d)=%d, want %d", tc.in, got, tc.want)
		}
	}
	if !ScanFetchEmpty(0, false) || !ScanFetchEmpty(-1, false) || !ScanFetchEmpty(5, true) {
		t.Fatal("ScanFetchEmpty missed early-out")
	}
	if ScanFetchEmpty(5, false) {
		t.Fatal("ScanFetchEmpty rejected valid fetch")
	}
	for _, tc := range []struct{ n, max, want int32 }{
		{-1, 5, 0}, {0, 5, 0}, {3, 5, 3}, {9, 5, 5}, {3, 0, 3}, {9, 0, 9},
	} {
		if got := ClampScanCount(tc.n, tc.max); got != tc.want {
			t.Fatalf("ClampScanCount(%d,%d)=%d, want %d", tc.n, tc.max, got, tc.want)
		}
	}
	for _, ch := range []int32{1, 6, 14} {
		if rc := ValidatePromChannel(ch); rc != 0 {
			t.Fatalf("ValidatePromChannel(%d)=0x%X", ch, rc)
		}
	}
	for _, ch := range []int32{-1, 0, 15} {
		if rc := ValidatePromChannel(ch); rc != ErrInvalidArg {
			t.Fatalf("ValidatePromChannel(%d)=0x%X", ch, rc)
		}
	}
}
