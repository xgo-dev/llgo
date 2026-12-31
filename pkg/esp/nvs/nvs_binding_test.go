//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

// Host-build tests for the nvs binding wrapper: the stub bindings are
// function values, so each test replaces the ones it needs with a scripted
// fake and drives every Get/Set/Delete/Commit/Keys/Stats path.
package nvs

import (
	"errors"
	"testing"
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func override[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

func TestErrOfAndErrNameTable(t *testing.T) {
	initSentinels()
	if errOf(0) != nil {
		t.Fatal("errOf(0) != nil")
	}
	if !errors.Is(errOf(errTooLong), ErrTooLong) || !errors.Is(errOf(errTooManyKeys), ErrTooManyKeys) {
		t.Fatal("errOf did not return the capacity sentinels")
	}
	cases := map[int32]string{
		0: "ESP_OK", -1: "ESP_FAIL", 0x101: "ESP_ERR_NO_MEM", 0x102: "ESP_ERR_INVALID_ARG",
		0x103: "ESP_ERR_INVALID_STATE", 0x104: "ESP_ERR_INVALID_SIZE",
		0x105: "ESP_ERR_NOT_FOUND", 0x107: "ESP_ERR_TIMEOUT",
		0x1101: "ESP_ERR_NVS_NOT_INITIALIZED", 0x1102: "ESP_ERR_NVS_NOT_FOUND",
		0x1103: "ESP_ERR_NVS_TYPE_MISMATCH", 0x1104: "ESP_ERR_NVS_READ_ONLY",
		0x1105: "ESP_ERR_NVS_NOT_ENOUGH_SPACE", 0x1108: "ESP_ERR_NVS_REMOVE_FAILED",
		0x110B: "ESP_ERR_NVS_INVALID_STATE", 0x110D: "ESP_ERR_NVS_NO_FREE_PAGES",
		0x110E: "ESP_ERR_NVS_VALUE_TOO_LONG", 0x1110: "ESP_ERR_NVS_NEW_VERSION_FOUND",
		0x7501: "NVS_ERR_TOO_LONG", 0x7502: "NVS_ERR_TOO_MANY_KEYS",
		0x7F00: "NVS_ERR_UNSUPPORTED", 0x1234: "esp_err 0x001234",
	}
	for code, want := range cases {
		if got := ErrName(code); got != want {
			t.Errorf("ErrName(%#x) = %q, want %q", code, got, want)
		}
	}
}

func TestInitDeinitBindings(t *testing.T) {
	override(t, &flashInit, func() int32 { return 0x1101 })
	if err := Init(); esperr.Code(err) != 0x1101 {
		t.Fatalf("Init = %v, want 0x1101", err)
	}
	override(t, &flashInit, func() int32 { return 0 })
	if err := Init(); err != nil {
		t.Fatalf("Init = %v", err)
	}
	override(t, &flashDeinit, func() int32 { return 0x1101 })
	if err := Deinit(); esperr.Code(err) != 0x1101 {
		t.Fatalf("Deinit = %v, want 0x1101", err)
	}
	override(t, &flashDeinit, func() int32 { return 0 })
	if err := Deinit(); err != nil {
		t.Fatalf("Deinit = %v", err)
	}
}

func TestOpenCloseBindings(t *testing.T) {
	override(t, &openNs, func(ns *byte, nsLen int32, handle *uintptr) int32 {
		if string(unsafe.Slice(ns, int(nsLen))) != "wifi" {
			t.Fatalf("openNs name = %q", unsafe.Slice(ns, int(nsLen)))
		}
		*handle = 0x42
		return 0
	})
	ns, err := Open("wifi")
	if err != nil || ns == nil || ns.handle != 0x42 || ns.name != "wifi" {
		t.Fatalf("Open = %+v, %v", ns, err)
	}
	var closedHandle uintptr
	override(t, &closeNs, func(h uintptr) { closedHandle = h })
	if err := ns.Close(); err != nil || closedHandle != 0x42 || ns.handle != 0 {
		t.Fatalf("Close = %v closed=%#x handle=%d", err, closedHandle, ns.handle)
	}

	override(t, &openNs, func(ns *byte, nsLen int32, handle *uintptr) int32 { return 0x1105 })
	if ns, err := Open("wifi"); ns != nil || esperr.Code(err) != 0x1105 {
		t.Fatalf("Open = %v, %v; want 0x1105", ns, err)
	}
}

func TestGetBindings(t *testing.T) {
	ns := &Namespace{handle: 1, name: "wifi"}
	var gotHandle uintptr
	var gotKey string

	t.Run("GetU8", func(t *testing.T) {
		override(t, &getU8, func(h uintptr, key *byte, keyLen int32, out *uint8) int32 {
			gotHandle, gotKey = h, string(unsafe.Slice(key, int(keyLen)))
			*out = 0xAB
			return 0
		})
		v, err := ns.GetU8("k")
		if err != nil || v != 0xAB || gotHandle != 1 || gotKey != "k" {
			t.Fatalf("GetU8 = %#x, %v (h=%#x key=%q)", v, err, gotHandle, gotKey)
		}
		override(t, &getU8, func(h uintptr, key *byte, keyLen int32, out *uint8) int32 { return 0x1102 })
		if _, err := ns.GetU8("k"); esperr.Code(err) != 0x1102 {
			t.Fatalf("GetU8 error = %v", err)
		}
	})
	t.Run("GetI32", func(t *testing.T) {
		override(t, &getI32, func(h uintptr, key *byte, keyLen int32, out *int32) int32 {
			*out = -123
			return 0
		})
		if v, err := ns.GetI32("k"); err != nil || v != -123 {
			t.Fatalf("GetI32 = %d, %v", v, err)
		}
		override(t, &getI32, func(h uintptr, key *byte, keyLen int32, out *int32) int32 { return 0x1103 })
		if _, err := ns.GetI32("k"); esperr.Code(err) != 0x1103 {
			t.Fatalf("GetI32 error = %v", err)
		}
	})
	t.Run("GetU64", func(t *testing.T) {
		override(t, &getU64, func(h uintptr, key *byte, keyLen int32, out *uint64) int32 {
			*out = 0x1122334455667788
			return 0
		})
		if v, err := ns.GetU64("k"); err != nil || v != 0x1122334455667788 {
			t.Fatalf("GetU64 = %#x, %v", v, err)
		}
		override(t, &getU64, func(h uintptr, key *byte, keyLen int32, out *uint64) int32 { return 0x1102 })
		if _, err := ns.GetU64("k"); esperr.Code(err) != 0x1102 {
			t.Fatalf("GetU64 error = %v", err)
		}
	})
	t.Run("GetString", func(t *testing.T) {
		buf := []byte("hello\x00")
		override(t, &getStr, func(h uintptr, key *byte, keyLen int32, outLen *int32, outBuf **byte) int32 {
			*outLen = int32(len(buf))
			*outBuf = &buf[0]
			return 0
		})
		if v, err := ns.GetString("k"); err != nil || v != "hello" {
			t.Fatalf("GetString = %q, %v", v, err)
		}
		// A zero-length result is the empty string.
		override(t, &getStr, func(h uintptr, key *byte, keyLen int32, outLen *int32, outBuf **byte) int32 {
			*outLen = 0
			*outBuf = &buf[0]
			return 0
		})
		if v, err := ns.GetString("k"); err != nil || v != "" {
			t.Fatalf("GetString(empty) = %q, %v", v, err)
		}
		override(t, &getStr, func(h uintptr, key *byte, keyLen int32, outLen *int32, outBuf **byte) int32 {
			return errTooLong
		})
		if _, err := ns.GetString("k"); !errors.Is(err, ErrTooLong) {
			t.Fatalf("GetString error = %v, want ErrTooLong", err)
		}
	})
	t.Run("GetBlob", func(t *testing.T) {
		buf := []byte{1, 2, 3}
		override(t, &getBlob, func(h uintptr, key *byte, keyLen int32, outLen *int32, outBuf **byte) int32 {
			*outLen = int32(len(buf))
			*outBuf = &buf[0]
			return 0
		})
		if v, err := ns.GetBlob("k"); err != nil || len(v) != 3 || v[0] != 1 || v[2] != 3 {
			t.Fatalf("GetBlob = %v, %v", v, err)
		}
		override(t, &getBlob, func(h uintptr, key *byte, keyLen int32, outLen *int32, outBuf **byte) int32 {
			*outLen = 0
			return 0
		})
		if v, err := ns.GetBlob("k"); err != nil || len(v) != 0 {
			t.Fatalf("GetBlob(empty) = %v, %v", v, err)
		}
		override(t, &getBlob, func(h uintptr, key *byte, keyLen int32, outLen *int32, outBuf **byte) int32 {
			return errTooLong
		})
		if _, err := ns.GetBlob("k"); !errors.Is(err, ErrTooLong) {
			t.Fatalf("GetBlob error = %v, want ErrTooLong", err)
		}
	})

	// Nil / closed guards on every getter.
	var zero *Namespace
	if _, err := zero.GetI32("k"); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("nil GetI32 = %v", err)
	}
	if _, err := zero.GetU64("k"); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("nil GetU64 = %v", err)
	}
	if _, err := zero.GetBlob("k"); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("nil GetBlob = %v", err)
	}
}

func TestSetBindings(t *testing.T) {
	ns := &Namespace{handle: 1, name: "wifi"}

	t.Run("SetU8", func(t *testing.T) {
		var got uint8
		override(t, &setU8, func(h uintptr, key *byte, keyLen int32, v uint8) int32 {
			got = v
			return 0
		})
		if err := ns.SetU8("k", 0x7F); err != nil || got != 0x7F {
			t.Fatalf("SetU8 = %v, got=%#x", err, got)
		}
		override(t, &setU8, func(h uintptr, key *byte, keyLen int32, v uint8) int32 { return 0x1105 })
		if err := ns.SetU8("k", 1); esperr.Code(err) != 0x1105 {
			t.Fatalf("SetU8 error = %v", err)
		}
	})
	t.Run("SetI32", func(t *testing.T) {
		var got int32
		override(t, &setI32, func(h uintptr, key *byte, keyLen int32, v int32) int32 {
			got = v
			return 0
		})
		if err := ns.SetI32("k", -5); err != nil || got != -5 {
			t.Fatalf("SetI32 = %v, got=%d", err, got)
		}
		override(t, &setI32, func(h uintptr, key *byte, keyLen int32, v int32) int32 { return 0x1105 })
		if err := ns.SetI32("k", 1); esperr.Code(err) != 0x1105 {
			t.Fatalf("SetI32 error = %v", err)
		}
	})
	t.Run("SetU64", func(t *testing.T) {
		var got uint64
		override(t, &setU64, func(h uintptr, key *byte, keyLen int32, v uint64) int32 {
			got = v
			return 0
		})
		if err := ns.SetU64("k", 42); err != nil || got != 42 {
			t.Fatalf("SetU64 = %v, got=%d", err, got)
		}
		override(t, &setU64, func(h uintptr, key *byte, keyLen int32, v uint64) int32 { return 0x1105 })
		if err := ns.SetU64("k", 1); esperr.Code(err) != 0x1105 {
			t.Fatalf("SetU64 error = %v", err)
		}
	})
	t.Run("SetString", func(t *testing.T) {
		var got string
		override(t, &setStr, func(h uintptr, key *byte, keyLen int32, val *byte) int32 {
			n := 0
			for *(*byte)(unsafe.Add(unsafe.Pointer(val), n)) != 0 {
				n++
			}
			got = string(unsafe.Slice(val, n))
			return 0
		})
		if err := ns.SetString("k", "value"); err != nil || got != "value" {
			t.Fatalf("SetString = %v, got=%q", err, got)
		}
		override(t, &setStr, func(h uintptr, key *byte, keyLen int32, val *byte) int32 { return 0x1105 })
		if err := ns.SetString("k", "v"); esperr.Code(err) != 0x1105 {
			t.Fatalf("SetString error = %v", err)
		}
	})
	t.Run("SetBlob", func(t *testing.T) {
		var got []byte
		var gotNil bool
		override(t, &setBlob, func(h uintptr, key *byte, keyLen int32, val *byte, valLen int32) int32 {
			gotNil = val == nil
			if val != nil {
				got = append([]byte{}, unsafe.Slice(val, int(valLen))...)
			}
			return 0
		})
		if err := ns.SetBlob("k", []byte{1, 2}); err != nil || gotNil || len(got) != 2 {
			t.Fatalf("SetBlob = %v nil=%v data=%v", err, gotNil, got)
		}
		if err := ns.SetBlob("k", nil); err != nil || !gotNil {
			t.Fatalf("SetBlob(empty) = %v nil=%v", err, gotNil)
		}
		override(t, &setBlob, func(h uintptr, key *byte, keyLen int32, val *byte, valLen int32) int32 {
			return 0x1105
		})
		if err := ns.SetBlob("k", []byte{1}); esperr.Code(err) != 0x1105 {
			t.Fatalf("SetBlob error = %v", err)
		}
	})

	// Nil guards on every setter.
	var zero *Namespace
	if err := zero.SetI32("k", 1); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("nil SetI32 = %v", err)
	}
	if err := zero.SetU64("k", 1); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("nil SetU64 = %v", err)
	}
	if err := zero.SetString("k", "v"); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("nil SetString = %v", err)
	}
	if err := zero.SetBlob("k", nil); !errors.Is(err, ErrInvalidArg) {
		t.Errorf("nil SetBlob = %v", err)
	}
}

func TestDeleteCommitBindings(t *testing.T) {
	ns := &Namespace{handle: 1, name: "wifi"}
	t.Run("Delete", func(t *testing.T) {
		override(t, &eraseKey, func(h uintptr, key *byte, keyLen int32) int32 { return 0 })
		if err := ns.Delete("k"); err != nil {
			t.Fatalf("Delete = %v", err)
		}
		override(t, &eraseKey, func(h uintptr, key *byte, keyLen int32) int32 { return 0x1102 })
		if err := ns.Delete("k"); esperr.Code(err) != 0x1102 {
			t.Fatalf("Delete error = %v", err)
		}
	})
	t.Run("Commit", func(t *testing.T) {
		override(t, &commit, func(h uintptr) int32 { return 0 })
		if err := ns.Commit(); err != nil {
			t.Fatalf("Commit = %v", err)
		}
		override(t, &commit, func(h uintptr) int32 { return 0x1101 })
		if err := ns.Commit(); esperr.Code(err) != 0x1101 {
			t.Fatalf("Commit error = %v", err)
		}
	})
}

func TestKeysBindings(t *testing.T) {
	ns := &Namespace{handle: 1, name: "wifi"}
	var table [3 * (MaxKeyLen + 1)]byte
	// key 0: "abc" NUL-padded; key 1: all non-zero (no terminator) -> empty
	// string; key 2: full 15-byte key.
	copy(table[0:], "abc")
	for i := 0; i < MaxKeyLen+1; i++ {
		table[MaxKeyLen+1+i] = 'x'
	}
	copy(table[2*(MaxKeyLen+1):], "fifteen-char-ok")
	override(t, &listKeys, func(name *byte, nameLen int32, outCount *int32, outTable **byte) int32 {
		if string(unsafe.Slice(name, int(nameLen))) != "wifi" {
			t.Fatalf("listKeys name = %q", unsafe.Slice(name, int(nameLen)))
		}
		*outCount = 3
		*outTable = &table[0]
		return 0
	})
	keys, err := ns.Keys()
	if err != nil || len(keys) != 3 {
		t.Fatalf("Keys = %v, %v", keys, err)
	}
	if keys[0] != "abc" || keys[1] != "" || keys[2] != "fifteen-char-ok" {
		t.Fatalf("Keys = %q", keys)
	}

	override(t, &listKeys, func(name *byte, nameLen int32, outCount *int32, outTable **byte) int32 {
		return errTooManyKeys
	})
	if _, err := ns.Keys(); !errors.Is(err, ErrTooManyKeys) {
		t.Fatalf("Keys error = %v, want ErrTooManyKeys", err)
	}

	// A Namespace whose name is invalid (e.g. corrupted) is refused before C.
	bad := &Namespace{handle: 1, name: ""}
	if _, err := bad.Keys(); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("Keys(invalid name) = %v, want ErrInvalidArg", err)
	}
}

func TestReadStatsBinding(t *testing.T) {
	override(t, &getStats, func(used, free, available, total, nsCount *int32) int32 {
		*used, *free, *available, *total, *nsCount = 10, 20, 30, 40, 5
		return 0
	})
	s, err := ReadStats()
	if err != nil || s.Used != 10 || s.Free != 20 || s.Available != 30 || s.Total != 40 || s.Namespaces != 5 {
		t.Fatalf("ReadStats = %+v, %v", s, err)
	}
	override(t, &getStats, func(used, free, available, total, nsCount *int32) int32 {
		return 0x1101
	})
	if _, err := ReadStats(); esperr.Code(err) != 0x1101 {
		t.Fatalf("ReadStats error = %v", err)
	}
}

func TestKeyArgsValid(t *testing.T) {
	initSentinels()
	p, n, err := keyArgs("nvs: op", "abc")
	if err != nil || p == nil || n != 3 || string(unsafe.Slice(p, int(n))) != "abc" {
		t.Fatalf("keyArgs = %v, %d, %v", p, n, err)
	}
	if _, _, err := keyArgs("nvs: op", ""); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("keyArgs(empty) = %v", err)
	}
}
