// Package neterr holds the errno naming and deadline helpers shared by the
// bare-metal net and tls packages.
package neterr

// Decimal renders v in base 10 without strconv, keeping the shared error
// path free of the strconv package.
func Decimal(v uint32) string {
	if v == 0 {
		return "0"
	}
	var buf [10]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

// Past reports whether the monotonic millisecond clock has reached deadline,
// using wrap-safe signed difference.
func Past(deadline, now uint32) bool {
	return uint32(now-deadline) < 1<<31
}

// ErrnoName names the lwIP errno codes shared by net and tls. It returns
// ok=false for codes outside that common set so callers can keep their
// package-specific names (net's resolver codes, tls's mbedtls codes).
func ErrnoName(code int32) (string, bool) {
	switch code {
	case 0:
		return "OK", true
	case 4:
		return "EINTR", true
	case 5:
		return "EIO", true
	case 9:
		return "EBADF", true
	case 11:
		return "EAGAIN", true
	case 12:
		return "ENOMEM", true
	case 13:
		return "EACCES", true
	case 22:
		return "EINVAL", true
	case 32:
		return "EPIPE", true
	case 91:
		return "ENAMETOOLONG", true
	case 95:
		return "EOPNOTSUPP", true
	case 104:
		return "ECONNRESET", true
	case 105:
		return "ENOBUFS", true
	case 106:
		return "EAFNOSUPPORT", true
	case 107:
		return "EPROTOTYPE", true
	case 108:
		return "ENOTSOCK", true
	case 109:
		return "ENOPROTOOPT", true
	case 110:
		return "ESHUTDOWN", true
	case 111:
		return "ECONNREFUSED", true
	case 112:
		return "EADDRINUSE", true
	case 113:
		return "ECONNABORTED", true
	case 114:
		return "ENETUNREACH", true
	case 115:
		return "ENETDOWN", true
	case 116:
		return "ETIMEDOUT", true
	case 117:
		return "EHOSTDOWN", true
	case 118:
		return "EHOSTUNREACH", true
	case 119:
		return "EINPROGRESS", true
	case 120:
		return "EALREADY", true
	case 121:
		return "EDESTADDRREQ", true
	case 122:
		return "EMSGSIZE", true
	case 123:
		return "EPROTONOSUPPORT", true
	case 125:
		return "EADDRNOTAVAIL", true
	case 126:
		return "ENETRESET", true
	case 127:
		return "EISCONN", true
	case 128:
		return "ENOTCONN", true
	case 134:
		return "ENOTSUP", true
	}
	return "", false
}
