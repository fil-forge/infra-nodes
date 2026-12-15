package node

import (
	"bytes"
	"encoding/json"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
)

// What the embedded Python programs of lib/openbao.sh and lib/walg.sh did with
// JSON, reproduced: json.dump's encoding, print()'s rendering of a value, and
// str.strip().

// pyQuote is json.dumps of a string with ensure_ascii, Python's default.
func pyQuote(s string) string {
	var b strings.Builder
	libPyDumpString(&b, s)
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

// pyStrip is str.strip() with no argument.
func pyStrip(s string) string { return libPyStrip(s) }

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

// pyFloatRepr is str(float), as print() shows it: json.dumps's repr apart
// from the infinities and NaN, which str spells inf, -inf and nan.
func pyFloatRepr(f float64) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	return libPyFloatRepr(f)
}
