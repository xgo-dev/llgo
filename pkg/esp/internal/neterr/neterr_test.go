package neterr

import "testing"

func TestDecimal(t *testing.T) {
	for v, want := range map[uint32]string{0: "0", 7: "7", 42: "42", 1234567890: "1234567890"} {
		if got := Decimal(v); got != want {
			t.Errorf("Decimal(%d) = %q, want %q", v, got, want)
		}
	}
}

func TestPast(t *testing.T) {
	if Past(6, 5) || !Past(5, 5) {
		t.Fatal("deadline equality/wrap boundary")
	}
	if !Past(0xFFFFFFF0, 2) || Past(2, 0xFFFFFFF0) {
		t.Fatal("wrapped deadline")
	}
}

func TestErrnoName(t *testing.T) {
	cases := map[int32]string{
		0: "OK", 4: "EINTR", 5: "EIO", 9: "EBADF", 11: "EAGAIN",
		12: "ENOMEM", 13: "EACCES", 22: "EINVAL", 32: "EPIPE",
		91: "ENAMETOOLONG", 95: "EOPNOTSUPP", 104: "ECONNRESET",
		105: "ENOBUFS", 106: "EAFNOSUPPORT", 107: "EPROTOTYPE",
		108: "ENOTSOCK", 109: "ENOPROTOOPT", 110: "ESHUTDOWN",
		111: "ECONNREFUSED", 112: "EADDRINUSE", 113: "ECONNABORTED",
		114: "ENETUNREACH", 115: "ENETDOWN", 116: "ETIMEDOUT",
		117: "EHOSTDOWN", 118: "EHOSTUNREACH", 119: "EINPROGRESS",
		120: "EALREADY", 121: "EDESTADDRREQ", 122: "EMSGSIZE",
		123: "EPROTONOSUPPORT", 125: "EADDRNOTAVAIL", 126: "ENETRESET",
		127: "EISCONN", 128: "ENOTCONN", 134: "ENOTSUP",
	}
	for code, want := range cases {
		got, ok := ErrnoName(code)
		if !ok || got != want {
			t.Errorf("ErrnoName(%d) = %q,%v want %q,true", code, got, ok, want)
		}
	}
	for _, code := range []int32{-11, 129, 200, 999} {
		if _, ok := ErrnoName(code); ok {
			t.Errorf("ErrnoName(%d) unexpectedly matched", code)
		}
	}
}
