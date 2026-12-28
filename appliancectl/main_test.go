package main

import (
	"bytes"
	"testing"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

func TestCommandLine(t *testing.T) {
	for name, test := range map[string]struct {
		args       []string
		code       int
		out, error string
	}{
		"no command prints the usage":  {nil, 2, "", usage},
		"help describes every command": {[]string{"openbao", "rejoin", "--help"}, 0, help, ""},
		"version prints the version":   {[]string{"version"}, 0, "dev\n", ""},
	} {
		t.Run(name, func(t *testing.T) {
			var out, errors bytes.Buffer
			h := node.New()
			h.Out, h.Err = &out, &errors
			h.Docker, h.Systemd = nil, nil
			code := run(h, test.args)
			if code != test.code || out.String() != test.out || errors.String() != test.error {
				t.Errorf("exit %d, stdout %q, stderr %q", code, out.String(), errors.String())
			}
		})
	}
}
