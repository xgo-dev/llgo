// Host-build tests for the station listen_interval API: the wrapper passes the
// uint16 through unchanged, maps the glue error, and reads the stored value
// back. A host build has no driver, so the glue bindings are replaced by test
// doubles, the same way the rest of the package's wrapper tests work.
package wifi

import "testing"

func TestSetListenInterval(t *testing.T) {
	var got int32 = -1
	override(t, &setListenInterval, func(n int32) int32 {
		got = n
		return 0
	})
	for _, n := range []uint16{0, 3, 10, 0xFFFF} {
		got = -1
		if err := SetListenInterval(n); err != nil {
			t.Fatalf("SetListenInterval(%d) = %v", n, err)
		}
		if got != int32(n) {
			t.Fatalf("SetListenInterval(%d) passed %d to the glue", n, got)
		}
	}

	// A glue refusal surfaces as the driver's esp_err code.
	override(t, &setListenInterval, func(n int32) int32 {
		_ = n
		return 0x102
	})
	if err := SetListenInterval(7); codeOf(err) != 0x102 {
		t.Fatalf("SetListenInterval(error) = %v, want 0x102", err)
	}
}

func TestGetListenInterval(t *testing.T) {
	override(t, &getListenInterval, func() int32 { return 0 })
	if got := GetListenInterval(); got != 0 {
		t.Fatalf("GetListenInterval default = %d, want 0", got)
	}
	override(t, &getListenInterval, func() int32 { return 10 })
	if got := GetListenInterval(); got != 10 {
		t.Fatalf("GetListenInterval = %d, want 10", got)
	}
	override(t, &getListenInterval, func() int32 { return 0xFFFF })
	if got := GetListenInterval(); got != 0xFFFF {
		t.Fatalf("GetListenInterval max = %d, want 65535", got)
	}
}
