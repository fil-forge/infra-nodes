package node

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// What the embedded Python programs of lib/openbao.sh and lib/walg.sh did with
// JSON, reproduced: json.dump's encoding, print()'s rendering of a value, and
// str.strip().

// pyQuote is json.dumps of a string with ensure_ascii, Python's default:
// every character outside printable ASCII escaped as \uXXXX, lowercase hex, a
// character past the BMP as a surrogate pair. A byte that is not UTF-8 is what
// Python's surrogateescape error handler makes of it on stdin in the C locale,
// the lone surrogate U+DC80+byte.
func pyQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			fmt.Fprintf(&b, `\u%04x`, 0xdc00+int(s[i]))
			i++
			continue
		}
		i += size
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r >= 0x20 && r <= 0x7e:
			b.WriteRune(r)
		case r > 0xffff:
			r -= 0x10000
			fmt.Fprintf(&b, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// pyDumpObject is json.dump of a dict of strings: compact with ", " and ": "
// separators, or with indent and sort_keys as write_walg_config asks.
func pyDumpObject(keys []string, values map[string]string, indent bool) string {
	if indent {
		keys = append([]string(nil), keys...)
		sort.Strings(keys)
	}
	if len(keys) == 0 {
		return "{}"
	}
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
			if !indent {
				b.WriteByte(' ')
			}
		}
		if indent {
			b.WriteString("\n  ")
		}
		b.WriteString(pyQuote(k))
		b.WriteString(": ")
		b.WriteString(pyQuote(values[k]))
	}
	if indent {
		b.WriteByte('\n')
	}
	b.WriteByte('}')
	return b.String()
}

// pyWhitespace is str.isspace() for one character.
func pyWhitespace(r rune) bool {
	switch {
	case r >= '\t' && r <= '\r', r >= 0x1c && r <= 0x20, r == 0x85, r == 0xa0, r == 0x1680,
		r >= 0x2000 && r <= 0x200a, r == 0x2028, r == 0x2029, r == 0x202f, r == 0x205f, r == 0x3000:
		return true
	}
	return false
}

// pyStrip is str.strip() with no argument.
func pyStrip(s string) string { return strings.TrimFunc(s, pyWhitespace) }

// pyLoad is json.load: one JSON document, numbers kept as written.
func pyLoad(data []byte) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	// json.load refuses anything after the document but whitespace.
	rest := data[dec.InputOffset():]
	if len(bytes.TrimLeft(rest, " \t\r\n")) != 0 {
		return nil, false
	}
	return v, true
}

// pyStr is what print() writes for a decoded JSON scalar: a string as it is,
// None, True, False, an int in decimal, a float as repr gives it. ok is false
// for a list or a dict, whose repr the scripts never print.
func pyStr(v any) (string, bool) {
	switch x := v.(type) {
	case nil:
		return "None", true
	case string:
		return x, true
	case bool:
		if x {
			return "True", true
		}
		return "False", true
	case json.Number:
		s := string(x)
		if !strings.ContainsAny(s, ".eE") {
			n, ok := new(big.Int).SetString(s, 10)
			if !ok {
				return "", false
			}
			return n.String(), true
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil && f == 0 {
			return "", false
		}
		return pyFloatRepr(f), true
	}
	return "", false
}

// pyFloatRepr is repr(float): the shortest digits that round-trip, positional
// from 1e-4 up to 1e16 and in exponent form outside it.
func pyFloatRepr(f float64) string {
	switch {
	case f != f:
		return "nan"
	case f > 1.7976931348623157e308:
		return "inf"
	case f < -1.7976931348623157e308:
		return "-inf"
	}
	e := strconv.FormatFloat(f, 'e', -1, 64)
	mant, expPart, _ := strings.Cut(e, "e")
	exp, _ := strconv.Atoi(expPart)
	if exp < -4 || exp >= 16 {
		sign := "+"
		if exp < 0 {
			sign, exp = "-", -exp
		}
		return fmt.Sprintf("%se%s%02d", mant, sign, exp)
	}
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}
