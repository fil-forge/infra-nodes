package sys

import (
	"strconv"
	"strings"
)

// The places where a port must reproduce bash exactly, written once.

// TrimNewlines strips trailing newlines and nothing else, as $(...) does.
// Trailing spaces, tabs and carriage returns stay.
func TrimNewlines(s string) string { return strings.TrimRight(s, "\n") }

// IsGraph is [[:graph:]] in the C locale: ASCII 0x21 to 0x7e. Not
// unicode.IsGraphic, which also takes letters outside ASCII.
func IsGraph(c byte) bool { return c >= 0x21 && c <= 0x7e }

// AllGraph reports whether s is non-empty and every byte is [[:graph:]].
func AllGraph(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !IsGraph(s[i]) {
			return false
		}
	}
	return true
}

// ParseIPv4 reads a dotted-quad address the way the scripts validate one:
// four decimal octets of 0-255, and an octet with a leading zero, such as 010,
// refused, since tools disagree on whether it is octal.
func ParseIPv4(s string) ([4]byte, bool) {
	var out [4]byte
	parts := strings.Split(s, ".")
	if len(parts) != 4 {
		return out, false
	}
	for i, p := range parts {
		if p == "" || len(p) > 3 || (len(p) > 1 && p[0] == '0') {
			return out, false
		}
		for j := 0; j < len(p); j++ {
			if p[j] < '0' || p[j] > '9' {
				return out, false
			}
		}
		n, err := strconv.Atoi(p)
		if err != nil || n > 255 {
			return out, false
		}
		out[i] = byte(n)
	}
	return out, true
}

// TrimSuffixShortest is ${x%sep*}: everything before the last sep, or x
// unchanged when it has none.
func TrimSuffixShortest(x, sep string) string {
	if i := strings.LastIndex(x, sep); i >= 0 {
		return x[:i]
	}
	return x
}

// TrimPrefixShortest is ${x#*sep}: everything after the first sep, or x
// unchanged when it has none.
func TrimPrefixShortest(x, sep string) string {
	if i := strings.Index(x, sep); i >= 0 {
		return x[i+len(sep):]
	}
	return x
}

// TrimSuffixLongest is ${x%%sep*}: everything before the first sep, or x.
func TrimSuffixLongest(x, sep string) string {
	if i := strings.Index(x, sep); i >= 0 {
		return x[:i]
	}
	return x
}

// TrimPrefixLongest is ${x##*sep}: everything after the last sep, or x.
func TrimPrefixLongest(x, sep string) string {
	if i := strings.LastIndex(x, sep); i >= 0 {
		return x[i+len(sep):]
	}
	return x
}

// Lines splits text into lines as `while read -r line` sees them: a final
// line without a newline still counts, and empty text has none.
func Lines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n")
}

// Fields splits on runs of spaces, tabs and newlines, as an unquoted
// expansion does with the default IFS.
func Fields(s string) []string { return strings.Fields(s) }
