package reportpoolhealth

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// The JSON values the jq program read, kept the way jq 1.7 keeps them: object
// keys in the order the input gave them, a repeated key holding its last value
// at its first place, and a number as its literal, which jq prints back in
// decNumber's canonical form.

type kind int

const (
	kNull kind = iota
	kFalse
	kTrue
	kNumber
	kString
	kArray
	kObject
)

type member struct {
	key string
	val value
}

type value struct {
	kind kind
	s    string // a string, or a number's literal
	arr  []value
	obj  []member
	// computed marks a number jq computed rather than read, such as an
	// array index from to_entries, printed as a plain integer.
	computed bool
}

func str(s string) value { return value{kind: kString, s: s} }

// truthy is what `//` keeps: anything but null and false.
func (v value) truthy() bool { return v.kind != kNull && v.kind != kFalse }

func (v value) get(k string) (value, bool) {
	for _, m := range v.obj {
		if m.key == k {
			return m.val, true
		}
	}
	return value{}, false
}

func (v value) typeName() string {
	switch v.kind {
	case kNull:
		return "null"
	case kFalse, kTrue:
		return "boolean"
	case kNumber:
		return "number"
	case kString:
		return "string"
	case kArray:
		return "array"
	}
	return "object"
}

// index is .k: null on null, the member or null on an object, and jq's error
// on anything else.
func (v value) index(k string) (value, error) {
	switch v.kind {
	case kNull:
		return value{}, nil
	case kObject:
		m, _ := v.get(k)
		return m, nil
	}
	return value{}, runtimeError(fmt.Sprintf("Cannot index %s with string %s", v.typeName(), str(k).dump()))
}

func (v value) path(keys ...string) (value, error) {
	var err error
	for _, k := range keys {
		if v, err = v.index(k); err != nil {
			return value{}, err
		}
	}
	return v, nil
}

type entry struct{ key, val value }

// entries is to_entries[]: an object's members in order, or an array's
// elements under their indexes.
func (v value) entries() ([]entry, error) {
	var out []entry
	switch v.kind {
	case kObject:
		for _, m := range v.obj {
			out = append(out, entry{str(m.key), m.val})
		}
	case kArray:
		for i, e := range v.arr {
			out = append(out, entry{value{kind: kNumber, s: fmt.Sprint(i), computed: true}, e})
		}
	default:
		d := v.dump()
		if len(d) > 14 {
			d = d[:11] + "..."
		}
		return nil, runtimeError(fmt.Sprintf("%s (%s) has no keys", v.typeName(), d))
	}
	return out, nil
}

// tostring is jq's: a string as it is, anything else as compact JSON.
func (v value) tostring() string {
	if v.kind == kString {
		return v.s
	}
	return v.dump()
}

// dump is jq -c's rendering of the value.
func (v value) dump() string {
	var b strings.Builder
	v.dumpTo(&b)
	return b.String()
}

func (v value) dumpTo(b *strings.Builder) {
	switch v.kind {
	case kNull:
		b.WriteString("null")
	case kFalse:
		b.WriteString("false")
	case kTrue:
		b.WriteString("true")
	case kNumber:
		if v.computed {
			b.WriteString(v.s)
		} else {
			b.WriteString(canonicalNumber(v.s))
		}
	case kString:
		dumpString(b, v.s)
	case kArray:
		b.WriteByte('[')
		for i, e := range v.arr {
			if i > 0 {
				b.WriteByte(',')
			}
			e.dumpTo(b)
		}
		b.WriteByte(']')
	case kObject:
		b.WriteByte('{')
		for i, m := range v.obj {
			if i > 0 {
				b.WriteByte(',')
			}
			dumpString(b, m.key)
			b.WriteByte(':')
			m.val.dumpTo(b)
		}
		b.WriteByte('}')
	}
}

// dumpString quotes a string as jq does: \" and \\, the usual escapes for
// control characters, \u00XX for the others and DEL, and everything else as
// it is.
func dumpString(b *strings.Builder, s string) {
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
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
			if c < 0x20 || c == 0x7f {
				fmt.Fprintf(b, `\u%04x`, c)
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
}

// canonicalNumber is how jq 1.7 prints a number literal it read and did not
// change: decNumber's to-scientific-string of the literal's digits and
// exponent. An integer comes out as written; 1.0 stays 1.0; 1e3 becomes 1E+3.
func canonicalNumber(lit string) string {
	sign := ""
	if strings.HasPrefix(lit, "-") {
		sign, lit = "-", lit[1:]
	}
	mant, expPart := lit, ""
	if i := strings.IndexAny(lit, "eE"); i >= 0 {
		mant, expPart = lit[:i], lit[i+1:]
	}
	intPart, frac, _ := strings.Cut(mant, ".")
	exp := 0
	if expPart != "" {
		neg := false
		switch expPart[0] {
		case '-':
			neg, expPart = true, expPart[1:]
		case '+':
			expPart = expPart[1:]
		}
		for _, c := range expPart {
			exp = exp*10 + int(c-'0')
			if exp > 1e9 {
				return sign + lit // beyond anything zpool prints
			}
		}
		if neg {
			exp = -exp
		}
	}
	digits := strings.TrimLeft(intPart+frac, "0")
	if digits == "" {
		digits = "0"
	}
	exp -= len(frac)
	adjusted := exp + len(digits) - 1
	if exp <= 0 && adjusted >= -6 {
		if exp == 0 {
			return sign + digits
		}
		point := len(digits) + exp
		if point > 0 {
			return sign + digits[:point] + "." + digits[point:]
		}
		return sign + "0." + strings.Repeat("0", -point) + digits
	}
	out := digits[:1]
	if len(digits) > 1 {
		out += "." + digits[1:]
	}
	if adjusted >= 0 {
		return sign + out + "E+" + fmt.Sprint(adjusted)
	}
	return sign + out + "E" + fmt.Sprint(adjusted)
}

// jqError is how jq reported a failure, after its "jq: " prefix.
type jqError struct{ msg string }

func (e *jqError) Error() string { return e.msg }

func runtimeError(msg string) error { return &jqError{"error (at <stdin>:0): " + msg} }

// decodeAll reads every JSON value in the input, as jq reads its stdin.
func decodeAll(input string) ([]value, error) {
	dec := json.NewDecoder(strings.NewReader(input))
	dec.UseNumber()
	var out []value
	for {
		v, err := decodeValue(dec)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, &jqError{"parse error: " + err.Error()}
		}
		out = append(out, v)
	}
}

func decodeValue(dec *json.Decoder) (value, error) {
	tok, err := dec.Token()
	if err != nil {
		return value{}, err
	}
	return fromToken(dec, tok)
}

func fromToken(dec *json.Decoder, tok json.Token) (value, error) {
	switch t := tok.(type) {
	case nil:
		return value{}, nil
	case bool:
		if t {
			return value{kind: kTrue}, nil
		}
		return value{kind: kFalse}, nil
	case json.Number:
		return value{kind: kNumber, s: string(t)}, nil
	case string:
		return str(t), nil
	case json.Delim:
		switch t {
		case '[':
			v := value{kind: kArray}
			for dec.More() {
				e, err := decodeValue(dec)
				if err != nil {
					return value{}, unexpectedEOF(err)
				}
				v.arr = append(v.arr, e)
			}
			_, err := dec.Token()
			return v, unexpectedEOF(err)
		case '{':
			v := value{kind: kObject}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return value{}, unexpectedEOF(err)
				}
				k, _ := kt.(string)
				e, err := decodeValue(dec)
				if err != nil {
					return value{}, unexpectedEOF(err)
				}
				replaced := false
				for i := range v.obj {
					if v.obj[i].key == k {
						v.obj[i].val, replaced = e, true
						break
					}
				}
				if !replaced {
					v.obj = append(v.obj, member{k, e})
				}
			}
			_, err := dec.Token()
			return v, unexpectedEOF(err)
		}
	}
	return value{}, fmt.Errorf("unexpected %v", tok)
}

// unexpectedEOF keeps a value cut short from reading as the end of the input.
func unexpectedEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}
