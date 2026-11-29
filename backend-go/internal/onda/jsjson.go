package onda

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// JObj is an insertion-ordered JSON object. Node's JSON.stringify emits keys
// in insertion order, and the persisted audit/confirmation hash chains are
// computed over those exact bytes, so Go must reproduce them byte for byte.
type JObj []JField

type JField struct {
	K string
	V any
}

func F(k string, v any) JField { return JField{K: k, V: v} }
func O(fields ...JField) JObj  { return JObj(fields) }

// MarshalJS renders v exactly like JSON.stringify for the value kinds this
// codebase produces: nil, bool, string, float64, int, int64, JObj, []any.
func MarshalJS(v any) []byte {
	var b strings.Builder
	writeJS(&b, v)
	return []byte(b.String())
}

func writeJS(b *strings.Builder, v any) {
	switch t := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if t {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		writeJSString(b, t)
	case float64:
		b.WriteString(JSNumber(t))
	case float32:
		b.WriteString(JSNumber(float64(t)))
	case int:
		b.WriteString(strconv.Itoa(t))
	case int64:
		b.WriteString(strconv.FormatInt(t, 10))
	case int32:
		b.WriteString(strconv.FormatInt(int64(t), 10))
	case JObj:
		b.WriteByte('{')
		for i, f := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			writeJSString(b, f.K)
			b.WriteByte(':')
			writeJS(b, f.V)
		}
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			writeJS(b, e)
		}
		b.WriteByte(']')
	case []string:
		b.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			writeJSString(b, e)
		}
		b.WriteByte(']')
	default:
		panic(fmt.Sprintf("MarshalJS: unsupported type %T", v))
	}
}

func writeJSString(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}

// JSNumber formats a float64 like JS Number.prototype.toString / JSON.stringify.
func JSNumber(f float64) string {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return "null"
	}
	if f == 0 {
		return "0"
	}
	neg := false
	if f < 0 {
		neg = true
		f = -f
	}
	// Shortest round-trip decimal in scientific form: d.dddde±X
	sci := strconv.FormatFloat(f, 'e', -1, 64)
	ei := strings.IndexByte(sci, 'e')
	exp, _ := strconv.Atoi(sci[ei+1:])
	digits := strings.Replace(sci[:ei], ".", "", 1)
	n := exp + 1 // value = digits * 10^(n-len(digits))
	var out string
	switch {
	case len(digits) <= n && n <= 21:
		out = digits + strings.Repeat("0", n-len(digits))
	case 0 < n && n <= 21:
		out = digits[:n] + "." + digits[n:]
	case -6 < n && n <= 0:
		out = "0." + strings.Repeat("0", -n) + digits
	default:
		e := n - 1
		sign := "+"
		if e < 0 {
			sign = "-"
			e = -e
		}
		if len(digits) == 1 {
			out = digits + "e" + sign + strconv.Itoa(e)
		} else {
			out = digits[:1] + "." + digits[1:] + "e" + sign + strconv.Itoa(e)
		}
	}
	if neg {
		return "-" + out
	}
	return out
}

// jsParse parses JSON text into the Go values MarshalJS consumes, turning all
// numbers into float64 exactly as JSON.parse does.
func jsParse(data []byte) (any, error) {
	p := &jsParser{s: string(data)}
	p.ws()
	v, err := p.value()
	if err != nil {
		return nil, err
	}
	p.ws()
	if p.i != len(p.s) {
		return nil, fmt.Errorf("trailing data")
	}
	return v, nil
}

type jsParser struct {
	s string
	i int
}

func (p *jsParser) ws() {
	for p.i < len(p.s) {
		switch p.s[p.i] {
		case ' ', '\t', '\n', '\r':
			p.i++
		default:
			return
		}
	}
}

func (p *jsParser) value() (any, error) {
	if p.i >= len(p.s) {
		return nil, fmt.Errorf("unexpected end")
	}
	switch c := p.s[p.i]; {
	case c == '{':
		p.i++
		obj := JObj{}
		p.ws()
		if p.i < len(p.s) && p.s[p.i] == '}' {
			p.i++
			return obj, nil
		}
		for {
			p.ws()
			k, err := p.str()
			if err != nil {
				return nil, err
			}
			p.ws()
			if p.i >= len(p.s) || p.s[p.i] != ':' {
				return nil, fmt.Errorf("expected ':'")
			}
			p.i++
			p.ws()
			v, err := p.value()
			if err != nil {
				return nil, err
			}
			obj = append(obj, F(k, v))
			p.ws()
			if p.i >= len(p.s) {
				return nil, fmt.Errorf("unterminated object")
			}
			if p.s[p.i] == '}' {
				p.i++
				return obj, nil
			}
			if p.s[p.i] != ',' {
				return nil, fmt.Errorf("expected ','")
			}
			p.i++
		}
	case c == '[':
		p.i++
		arr := []any{}
		p.ws()
		if p.i < len(p.s) && p.s[p.i] == ']' {
			p.i++
			return arr, nil
		}
		for {
			p.ws()
			v, err := p.value()
			if err != nil {
				return nil, err
			}
			arr = append(arr, v)
			p.ws()
			if p.i >= len(p.s) {
				return nil, fmt.Errorf("unterminated array")
			}
			if p.s[p.i] == ']' {
				p.i++
				return arr, nil
			}
			if p.s[p.i] != ',' {
				return nil, fmt.Errorf("expected ','")
			}
			p.i++
		}
	case c == '"':
		return p.str()
	case c == 't':
		if strings.HasPrefix(p.s[p.i:], "true") {
			p.i += 4
			return true, nil
		}
	case c == 'f':
		if strings.HasPrefix(p.s[p.i:], "false") {
			p.i += 5
			return false, nil
		}
	case c == 'n':
		if strings.HasPrefix(p.s[p.i:], "null") {
			p.i += 4
			return nil, nil
		}
	}
	// number
	start := p.i
	for p.i < len(p.s) && strings.IndexByte("-+0123456789.eE", p.s[p.i]) >= 0 {
		p.i++
	}
	if start == p.i {
		return nil, fmt.Errorf("unexpected char %q", p.s[p.i])
	}
	f, err := strconv.ParseFloat(p.s[start:p.i], 64)
	if err != nil {
		return nil, err
	}
	return f, nil
}

func (p *jsParser) str() (string, error) {
	if p.i >= len(p.s) || p.s[p.i] != '"' {
		return "", fmt.Errorf("expected string")
	}
	p.i++
	var b strings.Builder
	for p.i < len(p.s) {
		c := p.s[p.i]
		if c == '"' {
			p.i++
			return b.String(), nil
		}
		if c == '\\' && p.i+1 < len(p.s) {
			p.i++
			switch p.s[p.i] {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			case 'b':
				b.WriteByte('\b')
			case 'f':
				b.WriteByte('\f')
			case 'u':
				if p.i+4 < len(p.s) {
					n, err := strconv.ParseUint(p.s[p.i+1:p.i+5], 16, 32)
					if err == nil {
						b.WriteRune(rune(n))
						p.i += 4
					}
				}
			default:
				b.WriteByte(p.s[p.i])
			}
			p.i++
			continue
		}
		b.WriteByte(c)
		p.i++
	}
	return "", fmt.Errorf("unterminated string")
}

// ObjGet looks up a key in a parsed JObj.
func ObjGet(o JObj, key string) any {
	for _, f := range o {
		if f.K == key {
			return f.V
		}
	}
	return nil
}
