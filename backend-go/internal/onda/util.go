package onda

import (
	"crypto/sha256"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// parseJSFloat mirrors Number(string): trims JS whitespace, accepts decimal,
// hex/binary/octal integer literals, exponent and Infinity; NaN otherwise.
func parseJSFloat(s string) (float64, error) {
	t := strings.Trim(s, " \t\n\r\v\f   ")
	if t == "" {
		return 0, nil
	}
	switch t {
	case "Infinity", "+Infinity":
		return math.Inf(1), nil
	case "-Infinity":
		return math.Inf(-1), nil
	}
	if len(t) > 2 && t[0] == '0' && (t[1] == 'x' || t[1] == 'X') {
		n, err := strconv.ParseUint(t[2:], 16, 64)
		if err != nil {
			return math.NaN(), fmt.Errorf("NaN")
		}
		return float64(n), nil
	}
	f, err := strconv.ParseFloat(t, 64)
	if err != nil {
		return math.NaN(), fmt.Errorf("NaN")
	}
	return f, nil
}

// JSNumValue is Number(v) for request JSON values: numbers stay, strings go
// through Number(), booleans -> 1/0, null -> 0, objects/arrays -> NaN (except
// array-to-number coercions that never occur for these fields).
func JSNumValue(v any) float64 {
	switch t := v.(type) {
	case nil:
		return 0
	case float64:
		return t
	case bool:
		if t {
			return 1
		}
		return 0
	case string:
		f, err := parseJSFloat(t)
		if err != nil {
			return math.NaN()
		}
		return f
	case JObj:
		return math.NaN()
	case []any:
		switch len(t) {
		case 0:
			return 0
		case 1:
			return JSNumValue(t[0])
		}
		return math.NaN()
	}
	return math.NaN()
}

// JSStrValue is String(v): template/heading coercions used for ids and text.
func JSStrValue(v any) string {
	switch t := v.(type) {
	case nil:
		return "null"
	case string:
		return t
	case bool:
		if t {
			return "true"
		}
		return "false"
	case float64:
		return JSNumber(t)
	case JObj:
		return "[object Object]"
	case []any:
		parts := make([]string, len(t))
		for i, e := range t {
			if e == nil {
				parts[i] = ""
			} else {
				parts[i] = JSStrValue(e)
			}
		}
		return strings.Join(parts, ",")
	}
	return fmt.Sprintf("%v", v)
}

// JSTruthy mirrors JS truthiness for JSON values.
func JSTruthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case float64:
		return t != 0 && !math.IsNaN(t)
	case string:
		return t != ""
	}
	return true
}

// bigAddSigned adds two integer strings (optional leading "-").
func bigAddSigned(a, b string) string {
	an, aDigits := splitSign(a)
	bn, bDigits := splitSign(b)
	if an == bn {
		return withSign(addDigits(aDigits, bDigits), an)
	}
	cmp := cmpDigits(aDigits, bDigits)
	if cmp == 0 {
		return "0"
	}
	if cmp > 0 {
		return withSign(subDigits(aDigits, bDigits), an)
	}
	return withSign(subDigits(bDigits, aDigits), bn)
}

func splitSign(s string) (bool, string) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "-") {
		return true, strings.TrimLeft(s[1:], "0")
	}
	d := strings.TrimLeft(strings.TrimPrefix(s, "+"), "0")
	return false, d
}

func withSign(digits string, neg bool) string {
	if digits == "" || digits == "0" {
		return "0"
	}
	if neg {
		return "-" + digits
	}
	return digits
}

func cmpDigits(a, b string) int {
	if a == "" {
		a = "0"
	}
	if b == "" {
		b = "0"
	}
	if len(a) != len(b) {
		if len(a) < len(b) {
			return -1
		}
		return 1
	}
	return strings.Compare(a, b)
}

func addDigits(a, b string) string {
	if a == "" {
		if b == "" {
			return "0"
		}
		return b
	}
	if b == "" {
		return a
	}
	i, j := len(a)-1, len(b)-1
	carry := 0
	var out []byte
	for i >= 0 || j >= 0 || carry > 0 {
		s := carry
		if i >= 0 {
			s += int(a[i] - '0')
			i--
		}
		if j >= 0 {
			s += int(b[j] - '0')
			j--
		}
		out = append([]byte{byte('0' + s%10)}, out...)
		carry = s / 10
	}
	return string(out)
}

func subDigits(a, b string) string { // requires a >= b
	if b == "" {
		return a
	}
	i, j := len(a)-1, len(b)-1
	borrow := 0
	out := make([]byte, len(a))
	for i >= 0 {
		d := int(a[i]-'0') - borrow
		if j >= 0 {
			d -= int(b[j] - '0')
			j--
		}
		if d < 0 {
			d += 10
			borrow = 1
		} else {
			borrow = 0
		}
		out[i] = byte('0' + d)
		i--
	}
	s := strings.TrimLeft(string(out), "0")
	if s == "" {
		return "0"
	}
	return s
}

// bigCmp compares two signed integer strings.
func bigCmp(a, b string) int {
	an, ad := splitSign(a)
	bn, bd := splitSign(b)
	if an != bn {
		if an {
			return -1
		}
		return 1
	}
	c := cmpDigits(ad, bd)
	if an {
		return -c
	}
	return c
}

// bigNegate flips the sign of an integer string.
func bigNegate(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "-") {
		return s[1:]
	}
	if s == "0" || s == "" {
		return "0"
	}
	return "-" + s
}

// escHTML mirrors oauth.ts esc().
func escHTML(s string) string {
	r := strings.NewReplacer(
		"&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#39;",
	)
	return r.Replace(s)
}

func sha256Of(s string) [32]byte { return sha256.Sum256([]byte(s)) }

// ISOIn formats an instant offset from now the way Node's toISOString does.
func ISOIn(deltaMs int64) string { return isoMs(NowMs() + deltaMs) }
