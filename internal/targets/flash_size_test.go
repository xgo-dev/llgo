package targets

import "testing"

func TestConfigFormatDetail(t *testing.T) {
	for _, tc := range []struct {
		cfg  Config
		want string
	}{
		{Config{BinaryFormat: "uf2", UF2FamilyID: "adafruit"}, "adafruit"},
		{Config{BinaryFormat: "esp32s3", FlashSize: 16}, "16"},
		{Config{BinaryFormat: "esp32s3"}, ""},
	} {
		if got := tc.cfg.FormatDetail(); got != tc.want {
			t.Errorf("FormatDetail() = %q, want %q", got, tc.want)
		}
	}
}

func TestLoaderMergeFlashSize(t *testing.T) {
	l := NewLoader("")
	dst := &Config{}
	l.mergeConfig(dst, &Config{FlashSize: 16})
	if dst.FlashSize != 16 {
		t.Fatalf("FlashSize = %d, want 16", dst.FlashSize)
	}
	// A zero child value inherits the parent's size.
	l.mergeConfig(dst, &Config{})
	if dst.FlashSize != 16 {
		t.Fatalf("FlashSize = %d after zero child, want 16", dst.FlashSize)
	}
}
