package specialize

func (c *pkgContext) registerJSONUnmarshalCoreHelpers() {
	c.helpers.add(helperJSONSkipWS, `func __llgo_spec_json_skip_ws(data []byte, pos int) int {
	for pos < len(data) {
		c := data[pos]
		if c > ' ' || (c != ' ' && c != '\t' && c != '\n' && c != '\r') {
			break
		}
		pos++
	}
	return pos
}
`)
	c.helpers.add(helperJSONHex4, `func __llgo_spec_json_hex4(data []byte, pos int) (int32, bool) {
	if pos+4 > len(data) {
		return 0, false
	}
	var v int32
	for i := 0; i < 4; i++ {
		c := data[pos+i]
		var d int32
		switch {
		case c >= '0' && c <= '9':
			d = int32(c - '0')
		case c >= 'a' && c <= 'f':
			d = int32(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = int32(c-'A') + 10
		default:
			return 0, false
		}
		v = (v << 4) | d
	}
	return v, true
}
`)
	c.helpers.add(helperJSONAppendRune, `func __llgo_spec_json_append_rune(buf []byte, r int32) []byte {
	if r < 0 || r > 0x10FFFF || (r >= 0xD800 && r <= 0xDFFF) {
		r = 0xFFFD
	}
	switch {
	case r < 0x80:
		return append(buf, byte(r))
	case r < 0x800:
		return append(buf, byte(0xC0|(r>>6)), byte(0x80|(r&0x3F)))
	case r < 0x10000:
		return append(buf, byte(0xE0|(r>>12)), byte(0x80|((r>>6)&0x3F)), byte(0x80|(r&0x3F)))
	default:
		return append(buf, byte(0xF0|(r>>18)), byte(0x80|((r>>12)&0x3F)), byte(0x80|((r>>6)&0x3F)), byte(0x80|(r&0x3F)))
	}
}
`)
	c.helpers.add(helperJSONParseStrB, `func __llgo_spec_json_parse_string_bytes(data []byte, pos int) ([]byte, int, error) {
	if pos >= len(data) || data[pos] != '"' {
		return nil, pos, __llgo_spec_json_err("json: expected string")
	}
	pos++
	start := pos
	for pos < len(data) {
		c := data[pos]
		if c == '"' {
			return data[start:pos], pos + 1, nil
		}
		if c == '\\' || c < 0x20 || c >= 0x80 {
			break
		}
		pos++
	}
	if pos >= len(data) {
		return nil, pos, __llgo_spec_json_err("json: unexpected EOF in string")
	}
	if data[pos] < 0x20 {
		return nil, pos, __llgo_spec_json_err("json: invalid control char in string")
	}
	out := make([]byte, 0, (pos-start)+16)
	out = append(out, data[start:pos]...)
	for pos < len(data) {
		c := data[pos]
		if c == '"' {
			return out, pos + 1, nil
		}
		if c < 0x20 {
			return nil, pos, __llgo_spec_json_err("json: invalid control char in string")
		}
		if c == '\\' {
			pos++
			if pos >= len(data) {
				return nil, pos, __llgo_spec_json_err("json: unexpected EOF in string")
			}
			switch data[pos] {
			case '"', '\\', '/':
				out = append(out, data[pos])
				pos++
			case 'b':
				out = append(out, '\b')
				pos++
			case 'f':
				out = append(out, '\f')
				pos++
			case 'n':
				out = append(out, '\n')
				pos++
			case 'r':
				out = append(out, '\r')
				pos++
			case 't':
				out = append(out, '\t')
				pos++
			case 'u':
				r1, ok := __llgo_spec_json_hex4(data, pos+1)
				if !ok {
					return nil, pos, __llgo_spec_json_err("json: invalid unicode escape")
				}
				pos += 5
				if r1 >= 0xD800 && r1 <= 0xDBFF {
					if pos+6 <= len(data) && data[pos] == '\\' && data[pos+1] == 'u' {
						r2, ok2 := __llgo_spec_json_hex4(data, pos+2)
						if ok2 && r2 >= 0xDC00 && r2 <= 0xDFFF {
							r1 = 0x10000 + ((r1 - 0xD800) << 10) + (r2 - 0xDC00)
							pos += 6
						} else {
							r1 = 0xFFFD
						}
					} else {
						r1 = 0xFFFD
					}
				} else if r1 >= 0xDC00 && r1 <= 0xDFFF {
					r1 = 0xFFFD
				}
				out = __llgo_spec_json_append_rune(out, r1)
			default:
				return nil, pos, __llgo_spec_json_err("json: invalid escape")
			}
			continue
		}
		if c < 0x80 {
			out = append(out, c)
			pos++
			continue
		}
		// Coerce raw non-ASCII bytes to valid UTF-8 (invalid bytes become U+FFFD).
		if c >= 0xC2 && c <= 0xDF && pos+1 < len(data) && data[pos+1]&0xC0 == 0x80 {
			out = append(out, data[pos], data[pos+1])
			pos += 2
		} else if c >= 0xE0 && c <= 0xEF && pos+2 < len(data) &&
			data[pos+1]&0xC0 == 0x80 && data[pos+2]&0xC0 == 0x80 &&
			(c != 0xE0 || data[pos+1] >= 0xA0) && (c != 0xED || data[pos+1] <= 0x9F) {
			out = append(out, data[pos], data[pos+1], data[pos+2])
			pos += 3
		} else if c >= 0xF0 && c <= 0xF4 && pos+3 < len(data) &&
			data[pos+1]&0xC0 == 0x80 && data[pos+2]&0xC0 == 0x80 && data[pos+3]&0xC0 == 0x80 &&
			(c != 0xF0 || data[pos+1] >= 0x90) && (c != 0xF4 || data[pos+1] <= 0x8F) {
			out = append(out, data[pos], data[pos+1], data[pos+2], data[pos+3])
			pos += 4
		} else {
			out = append(out, 0xEF, 0xBF, 0xBD)
			pos++
		}
	}
	return nil, pos, __llgo_spec_json_err("json: unexpected EOF in string")
}
`)
	c.helpers.add(helperJSONSkipStr, `func __llgo_spec_json_skip_string(data []byte, pos int) (int, error) {
	if pos >= len(data) || data[pos] != '"' {
		return pos, __llgo_spec_json_err("json: expected string")
	}
	pos++
	for pos < len(data) {
		c := data[pos]
		if c == '"' {
			return pos + 1, nil
		}
		if c < 0x20 {
			return pos, __llgo_spec_json_err("json: invalid control char in string")
		}
		if c == '\\' {
			pos++
			if pos >= len(data) {
				return pos, __llgo_spec_json_err("json: unexpected EOF in string")
			}
			switch data[pos] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				pos++
			case 'u':
				if _, ok := __llgo_spec_json_hex4(data, pos+1); !ok {
					return pos, __llgo_spec_json_err("json: invalid unicode escape")
				}
				pos += 5
			default:
				return pos, __llgo_spec_json_err("json: invalid escape")
			}
			continue
		}
		pos++
	}
	return pos, __llgo_spec_json_err("json: unexpected EOF in string")
}
`)
	c.helpers.add(helperJSONScanNum, `func __llgo_spec_json_scan_number(data []byte, pos int) (int, error) {
	if pos >= len(data) {
		return pos, __llgo_spec_json_err("json: unexpected EOF in number")
	}
	if data[pos] == '-' {
		pos++
		if pos >= len(data) {
			return pos, __llgo_spec_json_err("json: invalid number")
		}
	}
	if data[pos] == '0' {
		pos++
		if pos < len(data) && data[pos] >= '0' && data[pos] <= '9' {
			return pos, __llgo_spec_json_err("json: leading zero in number")
		}
	} else if data[pos] >= '1' && data[pos] <= '9' {
		pos++
		for pos < len(data) && data[pos] >= '0' && data[pos] <= '9' {
			pos++
		}
	} else {
		return pos, __llgo_spec_json_err("json: invalid number")
	}
	if pos < len(data) && data[pos] == '.' {
		pos++
		if pos >= len(data) || data[pos] < '0' || data[pos] > '9' {
			return pos, __llgo_spec_json_err("json: invalid fraction")
		}
		for pos < len(data) && data[pos] >= '0' && data[pos] <= '9' {
			pos++
		}
	}
	if pos < len(data) && (data[pos] == 'e' || data[pos] == 'E') {
		pos++
		if pos < len(data) && (data[pos] == '+' || data[pos] == '-') {
			pos++
		}
		if pos >= len(data) || data[pos] < '0' || data[pos] > '9' {
			return pos, __llgo_spec_json_err("json: invalid exponent")
		}
		for pos < len(data) && data[pos] >= '0' && data[pos] <= '9' {
			pos++
		}
	}
	return pos, nil
}
`)
	c.helpers.add(helperJSONSkipVal, `func __llgo_spec_json_skip_value(data []byte, pos int, depth int) (int, error) {
	if depth > 10000 {
		return pos, __llgo_spec_json_err("json: exceeded max depth")
	}
	pos = __llgo_spec_json_skip_ws(data, pos)
	if pos >= len(data) {
		return pos, __llgo_spec_json_err("json: unexpected EOF")
	}
	switch data[pos] {
	case '"':
		return __llgo_spec_json_skip_string(data, pos)
	case '{':
		pos++
		pos = __llgo_spec_json_skip_ws(data, pos)
		if pos < len(data) && data[pos] == '}' {
			return pos + 1, nil
		}
		var err error
		for {
			pos = __llgo_spec_json_skip_ws(data, pos)
			pos, err = __llgo_spec_json_skip_string(data, pos)
			if err != nil {
				return pos, err
			}
			pos = __llgo_spec_json_skip_ws(data, pos)
			if pos >= len(data) || data[pos] != ':' {
				return pos, __llgo_spec_json_err("json: expected ':'")
			}
			pos++
			pos, err = __llgo_spec_json_skip_value(data, pos, depth+1)
			if err != nil {
				return pos, err
			}
			pos = __llgo_spec_json_skip_ws(data, pos)
			if pos >= len(data) {
				return pos, __llgo_spec_json_err("json: unexpected EOF in object")
			}
			if data[pos] == ',' {
				pos++
				continue
			}
			if data[pos] == '}' {
				return pos + 1, nil
			}
			return pos, __llgo_spec_json_err("json: expected ',' or '}'")
		}
	case '[':
		pos++
		pos = __llgo_spec_json_skip_ws(data, pos)
		if pos < len(data) && data[pos] == ']' {
			return pos + 1, nil
		}
		var err error
		for {
			pos, err = __llgo_spec_json_skip_value(data, pos, depth+1)
			if err != nil {
				return pos, err
			}
			pos = __llgo_spec_json_skip_ws(data, pos)
			if pos >= len(data) {
				return pos, __llgo_spec_json_err("json: unexpected EOF in array")
			}
			if data[pos] == ',' {
				pos++
				continue
			}
			if data[pos] == ']' {
				return pos + 1, nil
			}
			return pos, __llgo_spec_json_err("json: expected ',' or ']'")
		}
	case 't':
		if pos+4 <= len(data) && data[pos+1] == 'r' && data[pos+2] == 'u' && data[pos+3] == 'e' {
			return pos + 4, nil
		}
		return pos, __llgo_spec_json_err("json: invalid literal")
	case 'f':
		if pos+5 <= len(data) && data[pos+1] == 'a' && data[pos+2] == 'l' && data[pos+3] == 's' && data[pos+4] == 'e' {
			return pos + 5, nil
		}
		return pos, __llgo_spec_json_err("json: invalid literal")
	case 'n':
		if pos+4 <= len(data) && data[pos+1] == 'u' && data[pos+2] == 'l' && data[pos+3] == 'l' {
			return pos + 4, nil
		}
		return pos, __llgo_spec_json_err("json: invalid literal")
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return __llgo_spec_json_scan_number(data, pos)
	default:
		return pos, __llgo_spec_json_err("json: invalid character")
	}
}
`)
}

func (c *pkgContext) registerJSONEqFoldHelper() {
	c.helpers.add(helperJSONEqFold, `func __llgo_spec_json_eq_fold(b []byte, target string) bool {
	if len(b) != len(target) {
		return false
	}
	for i := 0; i < len(b); i++ {
		c1 := b[i]
		c2 := target[i]
		if c1 == c2 {
			continue
		}
		if c1 >= 'A' && c1 <= 'Z' {
			c1 += 'a' - 'A'
		}
		if c2 >= 'A' && c2 <= 'Z' {
			c2 += 'a' - 'A'
		}
		if c1 != c2 {
			return false
		}
	}
	return true
}
`)
}

func (c *pkgContext) registerJSONParseStringHelper() {
	c.helpers.add(helperJSONParseStr, `func __llgo_spec_json_parse_string(data []byte, pos int, dst *string) (int, error) {
	pos = __llgo_spec_json_skip_ws(data, pos)
	if pos >= len(data) {
		return pos, __llgo_spec_json_err("json: unexpected EOF")
	}
	if data[pos] == 'n' {
		if pos+4 <= len(data) && data[pos+1] == 'u' && data[pos+2] == 'l' && data[pos+3] == 'l' {
			return pos + 4, nil
		}
		return pos, __llgo_spec_json_err("json: invalid literal")
	}
	raw, next, err := __llgo_spec_json_parse_string_bytes(data, pos)
	if err != nil {
		return next, err
	}
	*dst = string(raw)
	return next, nil
}
`)
}

func (c *pkgContext) registerJSONParseBoolHelper() {
	c.helpers.add(helperJSONParseBool, `func __llgo_spec_json_parse_bool(data []byte, pos int, dst *bool) (int, error) {
	pos = __llgo_spec_json_skip_ws(data, pos)
	if pos >= len(data) {
		return pos, __llgo_spec_json_err("json: unexpected EOF")
	}
	switch data[pos] {
	case 't':
		if pos+4 <= len(data) && data[pos+1] == 'r' && data[pos+2] == 'u' && data[pos+3] == 'e' {
			*dst = true
			return pos + 4, nil
		}
	case 'f':
		if pos+5 <= len(data) && data[pos+1] == 'a' && data[pos+2] == 'l' && data[pos+3] == 's' && data[pos+4] == 'e' {
			*dst = false
			return pos + 5, nil
		}
	case 'n':
		if pos+4 <= len(data) && data[pos+1] == 'u' && data[pos+2] == 'l' && data[pos+3] == 'l' {
			return pos + 4, nil
		}
	}
	return pos, __llgo_spec_json_err("json: invalid bool")
}
`)
}

func (c *pkgContext) registerJSONParseIntHelper() {
	c.helpers.add(helperJSONParseInt, `func __llgo_spec_json_parse_int(data []byte, pos int, minVal, maxVal int64) (int64, bool, int, error) {
	pos = __llgo_spec_json_skip_ws(data, pos)
	if pos >= len(data) {
		return 0, false, pos, __llgo_spec_json_err("json: unexpected EOF")
	}
	if data[pos] == 'n' {
		if pos+4 <= len(data) && data[pos+1] == 'u' && data[pos+2] == 'l' && data[pos+3] == 'l' {
			return 0, false, pos + 4, nil
		}
		return 0, false, pos, __llgo_spec_json_err("json: invalid literal")
	}
	neg := false
	if data[pos] == '-' {
		neg = true
		pos++
		if pos >= len(data) {
			return 0, false, pos, __llgo_spec_json_err("json: invalid integer")
		}
	}
	c := data[pos]
	if c < '0' || c > '9' {
		return 0, false, pos, __llgo_spec_json_err("json: invalid integer")
	}
	var u uint64
	if c == '0' {
		pos++
		if pos < len(data) && data[pos] >= '0' && data[pos] <= '9' {
			return 0, false, pos, __llgo_spec_json_err("json: leading zero in integer")
		}
	} else {
		var limit uint64
		if neg {
			limit = ^uint64(minVal) + 1
		} else {
			limit = uint64(maxVal)
		}
		cutoff := limit / 10
		for pos < len(data) {
			d := data[pos]
			if d < '0' || d > '9' {
				break
			}
			dig := uint64(d - '0')
			if u > cutoff || (u == cutoff && dig > limit-u*10) {
				return 0, false, pos, __llgo_spec_json_err("json: integer overflow")
			}
			u = u*10 + dig
			pos++
		}
	}
	if pos < len(data) && (data[pos] == '.' || data[pos] == 'e' || data[pos] == 'E') {
		return 0, false, pos, __llgo_spec_json_err("json: non-integer number")
	}
	if neg {
		return int64(^u + 1), true, pos, nil
	}
	return int64(u), true, pos, nil
}
`)
}

func (c *pkgContext) registerJSONParseUintHelper() {
	c.helpers.add(helperJSONParseUint, `func __llgo_spec_json_parse_uint(data []byte, pos int, maxVal uint64) (uint64, bool, int, error) {
	pos = __llgo_spec_json_skip_ws(data, pos)
	if pos >= len(data) {
		return 0, false, pos, __llgo_spec_json_err("json: unexpected EOF")
	}
	if data[pos] == 'n' {
		if pos+4 <= len(data) && data[pos+1] == 'u' && data[pos+2] == 'l' && data[pos+3] == 'l' {
			return 0, false, pos + 4, nil
		}
		return 0, false, pos, __llgo_spec_json_err("json: invalid literal")
	}
	c := data[pos]
	if c < '0' || c > '9' {
		return 0, false, pos, __llgo_spec_json_err("json: invalid unsigned integer")
	}
	var u uint64
	if c == '0' {
		pos++
		if pos < len(data) && data[pos] >= '0' && data[pos] <= '9' {
			return 0, false, pos, __llgo_spec_json_err("json: leading zero in integer")
		}
	} else {
		cutoff := maxVal / 10
		for pos < len(data) {
			d := data[pos]
			if d < '0' || d > '9' {
				break
			}
			dig := uint64(d - '0')
			if u > cutoff || (u == cutoff && dig > maxVal-u*10) {
				return 0, false, pos, __llgo_spec_json_err("json: unsigned integer overflow")
			}
			u = u*10 + dig
			pos++
		}
	}
	if pos < len(data) && (data[pos] == '.' || data[pos] == 'e' || data[pos] == 'E') {
		return 0, false, pos, __llgo_spec_json_err("json: non-integer number")
	}
	return u, true, pos, nil
}
`)
}

func (c *pkgContext) registerJSONParseFloatHelper() {
	c.helpers.addImport(helperStrconvAlias, pkgPathStrconv)
	c.helpers.add(helperJSONParseFloat, `func __llgo_spec_json_parse_float(data []byte, pos int, bits int) (float64, bool, int, error) {
	pos = __llgo_spec_json_skip_ws(data, pos)
	if pos >= len(data) {
		return 0, false, pos, __llgo_spec_json_err("json: unexpected EOF")
	}
	if data[pos] == 'n' {
		if pos+4 <= len(data) && data[pos+1] == 'u' && data[pos+2] == 'l' && data[pos+3] == 'l' {
			return 0, false, pos + 4, nil
		}
		return 0, false, pos, __llgo_spec_json_err("json: invalid literal")
	}
	start := pos
	end, err := __llgo_spec_json_scan_number(data, pos)
	if err != nil {
		return 0, false, end, err
	}
	v, perr := __llgo_spec_strconv.ParseFloat(string(data[start:end]), bits)
	if perr != nil {
		return 0, false, end, __llgo_spec_json_err("json: invalid float")
	}
	return v, true, end, nil
}
`)
}
