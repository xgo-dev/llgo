//go:build llgo

package runtime

import "unsafe"

// Pure-Go freestanding shortest IEEE-754 float32/float64 and complex64/complex128
// formatting for builtin print/println matching Go 1.26+ strconv ('g', -1).
// Zero external imports (only unsafe), zero heap allocations, and zero tables.

// rtDec represents a non-negative multiprecision decimal value:
// 0.d[0]d[1]...d[nd-1] * 10^dp.
// Exact decimal expansion of any IEEE-754 float64 needs at most 751 digits
// (for 2^-1074) and 752 digits for half-ULP bounds, so 800 digits never truncates.
type rtDec struct {
	d     [800]byte
	nd    int
	dp    int
	trunc bool
}

//go:nosplit
func rtDecTrim(a *rtDec) {
	for a.nd > 0 && a.d[a.nd-1] == '0' {
		a.nd--
	}
	if a.nd == 0 {
		a.dp = 0
	}
}

//go:nosplit
func rtDecAssign(a *rtDec, v uint64) {
	var buf [24]byte
	n := 0
	for v > 0 {
		q, r := rtDivMod10U64(v)
		buf[n] = byte(r + '0')
		v = q
		n++
	}
	for i := 0; i < n; i++ {
		a.d[i] = buf[n-1-i]
	}
	a.nd = n
	a.dp = n
	a.trunc = false
	rtDecTrim(a)
}

// rtDecRightShift divides a by 2^k (1 <= k <= 58) in place.
//
//go:nosplit
func rtDecRightShift(a *rtDec, k uint) {
	var r, w int
	var n uint64
	for n>>k == 0 {
		if r >= a.nd {
			if n == 0 {
				a.nd = 0
				a.dp = 0
				return
			}
			for n>>k == 0 {
				n *= 10
				r++
			}
			break
		}
		n = n*10 + uint64(a.d[r]-'0')
		r++
	}
	a.dp -= r - 1
	mask := (uint64(1) << k) - 1
	for r < a.nd {
		dig := n >> k
		n &= mask
		a.d[w] = byte(dig + '0')
		w++
		n = n*10 + uint64(a.d[r]-'0')
		r++
	}
	for n > 0 {
		dig := n >> k
		n &= mask
		if w < len(a.d) {
			a.d[w] = byte(dig + '0')
			w++
		} else if dig > 0 {
			a.trunc = true
		}
		n *= 10
	}
	a.nd = w
	rtDecTrim(a)
}

// rtDecLeftShift multiplies a by 2^k (1 <= k <= 53) in place.
//
//go:nosplit
func rtDecLeftShift(a *rtDec, k uint) {
	if a.nd == 0 {
		return
	}
	// Upper bound on newly added leading digits: floor(k * log10(2)) + 1.
	pad := int((k*30103)/100000) + 1
	w := a.nd + pad
	if w > len(a.d) {
		w = len(a.d)
	}
	r := a.nd - 1
	end := w
	var carry uint64
	for r >= 0 {
		prod := carry + (uint64(a.d[r]-'0') << k)
		carry = prod / 10
		w--
		a.d[w] = byte(prod%10 + '0')
		r--
	}
	for carry > 0 {
		w--
		a.d[w] = byte(carry%10 + '0')
		carry /= 10
	}
	n := end - w
	if w > 0 {
		for i := 0; i < n; i++ {
			a.d[i] = a.d[w+i]
		}
	}
	a.dp += n - a.nd
	a.nd = n
	rtDecTrim(a)
}

//go:nosplit
func rtDecShift(a *rtDec, k int) {
	for k > 0 {
		step := uint(53)
		if k < 53 {
			step = uint(k)
		}
		rtDecLeftShift(a, step)
		k -= int(step)
	}
	for k < 0 {
		step := uint(58)
		if -k < 58 {
			step = uint(-k)
		}
		rtDecRightShift(a, step)
		k += int(step)
	}
}

// rtDecCmpSlice compares a trimmed non-zero decimal (digs[:nd], dp) against b.
//
//go:nosplit
func rtDecCmpSlice(digs *[24]byte, nd, dp int, b *rtDec) int {
	if dp != b.dp {
		if dp < b.dp {
			return -1
		}
		return 1
	}
	n := nd
	if b.nd < n {
		n = b.nd
	}
	for i := 0; i < n; i++ {
		if digs[i] != b.d[i] {
			if digs[i] < b.d[i] {
				return -1
			}
			return 1
		}
	}
	if nd != b.nd {
		if nd < b.nd {
			return -1
		}
		return 1
	}
	if b.trunc {
		return -1
	}
	return 0
}

// rtShortestDigits computes the shortest decimal digit sequence matching Go's
// strconv.FormatFloat(..., 'g', -1, bitSize) for a positive finite IEEE-754 float.
//
//go:nosplit
func rtShortestDigits(out *[24]byte, mant uint64, exp int, lowerCloser bool) (nd, dp int) {
	even := (mant & 1) == 0

	var d, lower, upper rtDec
	rtDecAssign(&d, mant)
	rtDecShift(&d, exp)

	rtDecAssign(&upper, 2*mant+1)
	rtDecShift(&upper, exp-1)

	if lowerCloser {
		rtDecAssign(&lower, 4*mant-1)
		rtDecShift(&lower, exp-2)
	} else {
		rtDecAssign(&lower, 2*mant-1)
		rtDecShift(&lower, exp-1)
	}

	var downBuf, upBuf [24]byte
	maxI := d.nd
	if maxI > len(downBuf)-1 {
		maxI = len(downBuf) - 1
	}
	for i := 1; i <= maxI; i++ {
		// Candidate 1: floor to i digits.
		downND := i
		for k := 0; k < i; k++ {
			downBuf[k] = d.d[k]
		}
		for downND > 0 && downBuf[downND-1] == '0' {
			downND--
		}
		downDP := d.dp
		cDown := rtDecCmpSlice(&downBuf, downND, downDP, &lower)
		okDown := cDown > 0 || (even && cDown == 0)

		// Candidate 2: ceil to i digits (floor + 1 at index i-1).
		upND := i
		upDP := d.dp
		carry := true
		for k := i - 1; k >= 0; k-- {
			ch := d.d[k]
			if carry {
				if ch == '9' {
					upBuf[k] = '0'
				} else {
					upBuf[k] = ch + 1
					carry = false
				}
			} else {
				upBuf[k] = ch
			}
		}
		if carry {
			upBuf[0] = '1'
			upND = 1
			upDP++
		} else {
			for upND > 0 && upBuf[upND-1] == '0' {
				upND--
			}
		}
		cUp := rtDecCmpSlice(&upBuf, upND, upDP, &upper)
		okUp := cUp < 0 || (even && cUp == 0)

		if !okDown && !okUp {
			continue
		}
		pickUp := false
		if okDown && okUp {
			if i < d.nd {
				if d.d[i] > '5' {
					pickUp = true
				} else if d.d[i] == '5' {
					gtHalf := d.trunc
					for k := i + 1; k < d.nd && !gtHalf; k++ {
						if d.d[k] != '0' {
							gtHalf = true
						}
					}
					if gtHalf || ((d.d[i-1]-'0')&1) != 0 {
						pickUp = true
					}
				}
			}
		} else if okUp {
			pickUp = true
		}

		if pickUp {
			for k := 0; k < upND; k++ {
				out[k] = upBuf[k]
			}
			return upND, upDP
		}
		for k := 0; k < downND; k++ {
			out[k] = downBuf[k]
		}
		return downND, downDP
	}

	// Fallback (unreachable for float32/float64 since <= 17 digits always suffices).
	n := d.nd
	if n > len(out) {
		n = len(out)
	}
	for k := 0; k < n; k++ {
		out[k] = d.d[k]
	}
	return n, d.dp
}

// rtAppendFloatG appends shortest 'g' format into dst[pos:] and returns new pos.
//
//go:nosplit
func rtAppendFloatG(dst *[64]byte, pos int, neg bool, rawExp, maxExp, mantBits, bias int, mant uint64) int {
	if rawExp == maxExp {
		if mant != 0 {
			dst[pos] = 'N'
			dst[pos+1] = 'a'
			dst[pos+2] = 'N'
			return pos + 3
		}
		if neg {
			dst[pos] = '-'
		} else {
			dst[pos] = '+'
		}
		dst[pos+1] = 'I'
		dst[pos+2] = 'n'
		dst[pos+3] = 'f'
		return pos + 4
	}
	if rawExp == 0 && mant == 0 {
		if neg {
			dst[pos] = '-'
			pos++
		}
		dst[pos] = '0'
		return pos + 1
	}

	var exp int
	lowerCloser := false
	if rawExp == 0 {
		exp = 1 + bias - mantBits
	} else {
		lowerCloser = mant == 0 && rawExp > 1
		mant |= uint64(1) << uint(mantBits)
		exp = rawExp + bias - mantBits
	}

	var digs [24]byte
	nd, dp := rtShortestDigits(&digs, mant, exp, lowerCloser)

	if neg {
		dst[pos] = '-'
		pos++
	}

	// Match Go strconv fmtEFG for fmt='g', shortest=true (eprec=6).
	e := dp - 1
	if e < -4 || e >= 6 {
		dst[pos] = digs[0]
		pos++
		if nd > 1 {
			dst[pos] = '.'
			pos++
			for i := 1; i < nd; i++ {
				dst[pos] = digs[i]
				pos++
			}
		}
		dst[pos] = 'e'
		pos++
		if e < 0 {
			dst[pos] = '-'
			e = -e
		} else {
			dst[pos] = '+'
		}
		pos++
		if e < 10 {
			dst[pos] = '0'
			dst[pos+1] = byte(e + '0')
			return pos + 2
		}
		if e < 100 {
			dst[pos] = byte(e/10 + '0')
			dst[pos+1] = byte(e%10 + '0')
			return pos + 2
		}
		dst[pos] = byte(e/100 + '0')
		dst[pos+1] = byte((e/10)%10 + '0')
		dst[pos+2] = byte(e%10 + '0')
		return pos + 3
	}

	// Fixed-point 'f' form with prec = max(nd - dp, 0).
	if dp > 0 {
		m := nd
		if dp < m {
			m = dp
		}
		for i := 0; i < m; i++ {
			dst[pos] = digs[i]
			pos++
		}
		for i := m; i < dp; i++ {
			dst[pos] = '0'
			pos++
		}
	} else {
		dst[pos] = '0'
		pos++
	}

	if nd > dp {
		dst[pos] = '.'
		pos++
		if dp < 0 {
			for i := 0; i < -dp; i++ {
				dst[pos] = '0'
				pos++
			}
			for i := 0; i < nd; i++ {
				dst[pos] = digs[i]
				pos++
			}
		} else {
			for i := dp; i < nd; i++ {
				dst[pos] = digs[i]
				pos++
			}
		}
	}
	return pos
}

//go:nosplit
func rtAppendFloat64(dst *[64]byte, pos int, v float64) int {
	b := *(*uint64)(unsafe.Pointer(&v))
	neg := (b >> 63) != 0
	rawExp := int((b >> 52) & 0x7ff)
	mant := b & ((uint64(1) << 52) - 1)
	return rtAppendFloatG(dst, pos, neg, rawExp, 0x7ff, 52, -1023, mant)
}

//go:nosplit
func rtAppendFloat32(dst *[64]byte, pos int, v float32) int {
	b := uint64(*(*uint32)(unsafe.Pointer(&v)))
	neg := (b >> 31) != 0
	rawExp := int((b >> 23) & 0xff)
	mant := b & ((uint64(1) << 23) - 1)
	return rtAppendFloatG(dst, pos, neg, rawExp, 0xff, 23, -127, mant)
}

//go:nosplit
func rtAppendComplex128(buf *[64]byte, re, im float64) int {
	buf[0] = '('
	pos := rtAppendFloat64(buf, 1, re)
	imStart := pos
	pos = rtAppendFloat64(buf, pos, im)
	if buf[imStart] != '+' && buf[imStart] != '-' {
		for k := pos; k > imStart; k-- {
			buf[k] = buf[k-1]
		}
		buf[imStart] = '+'
		pos++
	}
	buf[pos] = 'i'
	buf[pos+1] = ')'
	return pos + 2
}

//go:nosplit
func rtAppendComplex64(buf *[64]byte, re, im float32) int {
	buf[0] = '('
	pos := rtAppendFloat32(buf, 1, re)
	imStart := pos
	pos = rtAppendFloat32(buf, pos, im)
	if buf[imStart] != '+' && buf[imStart] != '-' {
		for k := pos; k > imStart; k-- {
			buf[k] = buf[k-1]
		}
		buf[imStart] = '+'
		pos++
	}
	buf[pos] = 'i'
	buf[pos+1] = ')'
	return pos + 2
}

func printfloat64(v float64) {
	var buf [64]byte
	n := rtAppendFloat64(&buf, 0, v)
	printWriteBytes(unsafe.Pointer(&buf[0]), n)
}

// printfloat is retained as the float64 CompilerABI entrypoint.
func printfloat(v float64) {
	printfloat64(v)
}

func printfloat32(v float32) {
	var buf [64]byte
	n := rtAppendFloat32(&buf, 0, v)
	printWriteBytes(unsafe.Pointer(&buf[0]), n)
}

func printcomplex128(re, im float64) {
	var buf [64]byte
	n := rtAppendComplex128(&buf, re, im)
	printWriteBytes(unsafe.Pointer(&buf[0]), n)
}

func printcomplex64(re, im float32) {
	var buf [64]byte
	n := rtAppendComplex64(&buf, re, im)
	printWriteBytes(unsafe.Pointer(&buf[0]), n)
}
