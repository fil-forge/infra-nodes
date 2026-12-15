package node

import (
	"encoding/json"
	"testing"
)

// print() of a number json.load read, as Python 3 shows it.
func TestPyStrNumbers(t *testing.T) {
	for in, want := range map[string]string{"1e999": "inf", "1.5e300": "1.5e+300", "-0.0": "-0.0", "1e16": "1e+16", "0.0001": "0.0001", "12": "12"} {
		if got := libPyStr(json.Number(in)); got != want {
			t.Errorf("libPyStr(%s) = %q, want %q", in, got, want)
		}
	}
}
