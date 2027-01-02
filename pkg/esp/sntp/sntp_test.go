package sntp

import (
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/wallclock"
)

func TestBuildRequest(t *testing.T) {
	req := buildRequest(0x11223344)
	if req[0] != 0x23 {
		t.Fatalf("request[0] = %#x, want 0x23 (LI=0 VN=4 mode=3)", req[0])
	}
	if got := getBE32(req[40:44]); got != 0x11223344 {
		t.Fatalf("transmit seconds = %#x, want 0x11223344", got)
	}
	for i := 1; i < 40; i++ {
		if req[i] != 0 {
			t.Fatalf("request[%d] = %#x, want 0", i, req[i])
		}
	}
	for i := 44; i < packetSize; i++ {
		if req[i] != 0 {
			t.Fatalf("request[%d] = %#x, want 0", i, req[i])
		}
	}
}

func TestNtpToUnix(t *testing.T) {
	cases := []struct {
		ts   uint32
		want int64
	}{
		{2208988800, 0}, // 1970-01-01
		{2208988800 + 1700000000, 1700000000},
		{61505151, 2147483647},   // 2038-01-19 (NTP era 1 wrap)
		{0xffffffff, 2085978495}, // 2036 era-0 end
		{0, 2085978496},          // era-1 start (2036-02-07)
		{100, 2085978596},        // era 1
		{2208988790, 4294967286}, // 10 s before epoch -> era 1
	}
	for _, c := range cases {
		if got := ntpToUnix(c.ts); got != c.want {
			t.Errorf("ntpToUnix(%d) = %d, want %d", c.ts, got, c.want)
		}
	}
	// Continuity across the era boundary: 0xffffffff -> 2036-02-07-06:28:15Z
	// and 0 -> a second later.
	if ntpToUnix(0)-ntpToUnix(0xffffffff) != 1 {
		t.Errorf("era fold is not continuous: %d -> %d",
			ntpToUnix(0xffffffff), ntpToUnix(0))
	}
}

// reply builds a valid SNTP server response for the given request nonce and
// server transmit seconds, then lets each test mutate a byte.
func reply(transmit, serverSec uint32) []byte {
	p := make([]byte, packetSize)
	p[0] = 0x24 // LI=0, VN=4, mode=4 (server)
	p[1] = 2    // stratum 2
	putBE32(p[24:28], transmit)
	putBE32(p[40:44], serverSec)
	return p
}

func TestParseResponseValid(t *testing.T) {
	const nonce = 0xa1b2c3d4
	const serverSec = 2208988800 + 1700000123
	for _, vn := range []byte{3, 4} {
		pkt := reply(nonce, serverSec)
		pkt[0] = vn<<3 | 4
		sec, err := parseResponse(pkt, nonce)
		if err != nil {
			t.Fatalf("vn=%d: parseResponse error: %v", vn, err)
		}
		if sec != 1700000123 {
			t.Fatalf("vn=%d: sec = %d, want 1700000123", vn, sec)
		}
	}
	// Longer replies (extension fields) are accepted; only the header is read.
	if sec, err := parseResponse(append(reply(nonce, serverSec), make([]byte, 8)...), nonce); err != nil || sec != 1700000123 {
		t.Fatalf("extended reply = %d, %v; want 1700000123, nil", sec, err)
	}
}

func TestParseResponseErrors(t *testing.T) {
	const nonce = 0x01020304
	const serverSec = 2208988800 + 1700000000
	cases := []struct {
		name   string
		mutate func([]byte) []byte
		want   error
	}{
		{"short packet", func(p []byte) []byte { return p[:packetSize-1] }, ErrBadResponse},
		{"empty packet", func(p []byte) []byte { return nil }, ErrBadResponse},
		{"wrong mode", func(p []byte) []byte { p[0] = 0x23; return p }, ErrBadResponse},
		{"unsupported version", func(p []byte) []byte { p[0] = 0x14; return p }, ErrBadResponse},
		{"version 0", func(p []byte) []byte { p[0] = 0x04; return p }, ErrBadResponse},
		{"leap indicator unsync", func(p []byte) []byte { p[0] = 0xE4; return p }, ErrServerUnsynced},
		{"stratum 0", func(p []byte) []byte { p[1] = 0; return p }, ErrServerUnsynced},
		{"stratum 16", func(p []byte) []byte { p[1] = 16; return p }, ErrServerUnsynced},
		{"originate mismatch", func(p []byte) []byte { putBE32(p[24:28], nonce+1); return p }, ErrBadResponse},
		{"zero transmit timestamp", func(p []byte) []byte { putBE32(p[40:44], 0); return p }, ErrBadResponse},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := parseResponse(c.mutate(reply(nonce, serverSec)), nonce)
			if !errors.Is(err, c.want) {
				t.Fatalf("parseResponse = %v, want %v", err, c.want)
			}
		})
	}
}

func TestSyncRejectsBadArguments(t *testing.T) {
	orig := exchange
	t.Cleanup(func() { exchange = orig })
	called := 0
	exchange = func(string, int32, []byte) ([]byte, error) {
		called++
		return nil, ErrBadResponse
	}
	if _, err := Sync("", 100, 1); !errors.Is(err, ErrInvalidServer) {
		t.Errorf("empty server = %v, want ErrInvalidServer", err)
	}
	if _, err := Sync("1.2.3.4", 0, 1); !errors.Is(err, ErrInvalidTimeout) {
		t.Errorf("zero timeout = %v, want ErrInvalidTimeout", err)
	}
	if _, err := Sync("1.2.3.4", -5, 1); !errors.Is(err, ErrInvalidTimeout) {
		t.Errorf("negative timeout = %v, want ErrInvalidTimeout", err)
	}
	if _, err := Sync("1.2.3.4", 100, 0); !errors.Is(err, ErrInvalidAttempts) {
		t.Errorf("zero attempts = %v, want ErrInvalidAttempts", err)
	}
	if _, err := Sync("1.2.3.4", 100, -1); !errors.Is(err, ErrInvalidAttempts) {
		t.Errorf("negative attempts = %v, want ErrInvalidAttempts", err)
	}
	if called != 0 {
		t.Fatalf("invalid-argument Sync made %d exchanges, want 0", called)
	}
}

func TestSyncHostStubFails(t *testing.T) {
	// With the default host exchange hook, every attempt fails with the
	// unsupported-platform error and the last error is returned.
	sec, err := Sync("1.2.3.4", 100, 2)
	if !errors.Is(err, errUnsupported) {
		t.Fatalf("Sync with host stub = %d, %v; want errUnsupported", sec, err)
	}
}

func TestSyncSuccessAnchorsClock(t *testing.T) {
	orig := exchange
	t.Cleanup(func() { exchange = orig })
	const want = int64(1700000456)
	var gotServer string
	var gotTimeout int32
	var gotNonce uint32
	calls := 0
	exchange = func(server string, timeoutMs int32, req []byte) ([]byte, error) {
		calls++
		gotServer = server
		gotTimeout = timeoutMs
		if len(req) != packetSize || req[0] != 0x23 {
			t.Errorf("exchange request malformed: len=%d first=%#x", len(req), req[0])
		}
		gotNonce = getBE32(req[40:44])
		return reply(gotNonce, uint32(want+ntpEpochOffset)), nil
	}
	sec, err := Sync("192.168.4.1", 1500, 3)
	if err != nil {
		t.Fatalf("Sync = %v", err)
	}
	if sec != want {
		t.Fatalf("Sync sec = %d, want %d", sec, want)
	}
	if calls != 1 || gotServer != "192.168.4.1" || gotTimeout != 1500 {
		t.Fatalf("exchange calls=%d server=%q timeout=%d", calls, gotServer, gotTimeout)
	}
	if gotNonce == 0 {
		t.Error("request transmit nonce is zero")
	}
	if !wallclock.Valid() {
		t.Fatal("wallclock.Valid() = false after a successful Sync")
	}
	now, ok := wallclock.Now()
	if !ok || now < want || now > want+1 {
		t.Fatalf("wallclock.Now() = %d, %v; want ~%d, true", now, ok, want)
	}
}

func TestSyncRetries(t *testing.T) {
	orig := exchange
	t.Cleanup(func() { exchange = orig })

	t.Run("transport error then success", func(t *testing.T) {
		const want = int64(1700000999)
		calls := 0
		exchange = func(_ string, _ int32, req []byte) ([]byte, error) {
			calls++
			if calls == 1 {
				return nil, errTransport
			}
			return reply(getBE32(req[40:44]), uint32(want+ntpEpochOffset)), nil
		}
		sec, err := Sync("10.0.0.1", 100, 3)
		if err != nil || sec != want {
			t.Fatalf("Sync = %d, %v; want %d, nil", sec, err, want)
		}
		if calls != 2 {
			t.Fatalf("attempts = %d, want 2", calls)
		}
	})

	t.Run("bad reply then success with fresh nonce", func(t *testing.T) {
		const want = int64(1700001000)
		calls := 0
		nonces := make([]uint32, 0, 3)
		exchange = func(_ string, _ int32, req []byte) ([]byte, error) {
			calls++
			nonces = append(nonces, getBE32(req[40:44]))
			if calls == 1 {
				pkt := reply(getBE32(req[40:44]), uint32(want+ntpEpochOffset))
				pkt[0] = 0xE4 // unsynchronized
				return pkt, nil
			}
			return reply(getBE32(req[40:44]), uint32(want+ntpEpochOffset)), nil
		}
		sec, err := Sync("10.0.0.1", 100, 3)
		if err != nil || sec != want {
			t.Fatalf("Sync = %d, %v; want %d, nil", sec, err, want)
		}
		if calls != 2 {
			t.Fatalf("attempts = %d, want 2", calls)
		}
		if len(nonces) != 2 || nonces[0] == nonces[1] {
			t.Fatalf("nonces = %v, want two distinct values", nonces)
		}
	})

	t.Run("all attempts fail returns last error", func(t *testing.T) {
		calls := 0
		exchange = func(_ string, _ int32, req []byte) ([]byte, error) {
			calls++
			if calls == 1 {
				return nil, errTransport
			}
			pkt := reply(getBE32(req[40:44]), uint32(1700000000+ntpEpochOffset))
			pkt[1] = 16
			return pkt, nil
		}
		if sec, err := Sync("10.0.0.1", 100, 2); sec != 0 || !errors.Is(err, ErrServerUnsynced) {
			t.Fatalf("Sync = %d, %v; want 0, ErrServerUnsynced", sec, err)
		}
		if calls != 2 {
			t.Fatalf("attempts = %d, want 2", calls)
		}
	})
}

var errTransport = errors.New("sntp-test: transport error")
