package goals

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

// IntegralJSON reads an exact integral JSON number within the supplied bounds.
// Decimal and exponent spellings never pass through floating point.
func IntegralJSON(raw []byte, min, max int) (int, bool) {
	s := string(bytes.TrimSpace(raw))
	if s == "" || !json.Valid([]byte(s)) || (s[0] != '-' && (s[0] < '0' || s[0] > '9')) {
		return 0, false
	}
	negative := s[0] == '-'
	if negative {
		s = s[1:]
	}
	mantissa, exponent := s, "0"
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		mantissa, exponent = s[:i], s[i+1:]
	}
	fraction := 0
	if i := strings.IndexByte(mantissa, '.'); i >= 0 {
		fraction = len(mantissa) - i - 1
		mantissa = mantissa[:i] + mantissa[i+1:]
	}
	digits := strings.TrimLeft(mantissa, "0")
	if digits == "" {
		return 0, min <= 0 && max >= 0
	}
	trimmed := strings.TrimRight(digits, "0")
	fraction -= len(digits) - len(trimmed)
	digits = trimmed
	// A nonzero in-range integer needs only a small exponent after cancellation.
	exp, err := strconv.ParseInt(exponent, 10, 64)
	if err != nil || exp < int64(fraction) || exp > int64(fraction)+19 || int64(len(digits))+exp-int64(fraction) > 19 {
		return 0, false
	}
	s = digits + strings.Repeat("0", int(exp-int64(fraction)))
	if negative {
		s = "-" + s
	}
	n, err := strconv.Atoi(s)
	return n, err == nil && n >= min && n <= max
}

// NormalizeIntegralNumbers preserves JSON structure and rewrites integral tokens.
// Unknown keys, duplicate keys and fractional values remain for strict decoding.
func NormalizeIntegralNumbers(raw []byte) []byte {
	if !json.Valid(raw) {
		return raw
	}
	var out bytes.Buffer
	max := int(^uint(0) >> 1)
	for i := 0; i < len(raw); {
		start := i
		switch {
		case raw[i] == '"':
			i++
			for i < len(raw) {
				c := raw[i]
				i++
				if c == '\\' {
					i++
				} else if c == '"' {
					break
				}
			}
		case raw[i] == '-' || raw[i] >= '0' && raw[i] <= '9':
			for i < len(raw) && strings.ContainsRune("0123456789.eE+-", rune(raw[i])) {
				i++
			}
			if n, ok := IntegralJSON(raw[start:i], -max-1, max); ok {
				out.WriteString(strconv.Itoa(n))
				continue
			}
		default:
			i++
		}
		out.Write(raw[start:i])
	}
	return out.Bytes()
}
