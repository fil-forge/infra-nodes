package main

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

// With FILONE_TEST_ROOT set, this test binary is appliancectl active-role on a
// machine whose files are under that directory: TestActiveRoleSuite passes the
// binary itself to the script's tests.
func TestMain(m *testing.M) {
	root := os.Getenv("FILONE_TEST_ROOT")
	if root == "" {
		os.Exit(m.Run())
	}
	h := node.New()
	h.Root = root
	h.Euid = func() int { return 0 }
	h.Chown = func(string, int, int) error { return nil }
	h.Sleep = func(time.Duration) {}
	h.Device = func(path string) (uint64, error) {
		if path == "/" {
			return 1, nil
		}
		return 2, nil
	}
	os.Exit(run(h, append([]string{"active-role"}, os.Args[1:]...)))
}

func TestActiveRoleSuite(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	suite := exec.Command("bash", "../scripts/host/tests/active-role.test.sh")
	suite.Env = append(os.Environ(), "ACTIVE_ROLE_COMMAND="+binary)
	output, err := suite.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
	t.Logf("%d checks passed", strings.Count(string(output), "  ok   "))
}

func TestCommandLine(t *testing.T) {
	for name, test := range map[string]struct {
		args       []string
		code       int
		out, error string
	}{
		"no command prints the usage":                   {nil, 2, "", usage},
		"a group alone prints the usage":                {[]string{"openbao"}, 2, "", usage},
		"an unknown command prints the usage":           {[]string{"openbao", "promotes"}, 2, "", usage},
		"an unknown role command prints the usage":      {[]string{"active-role", "claims"}, 2, "", usage},
		"promote takes no argument":                     {[]string{"openbao", "promote", "now"}, 2, "", usage},
		"a role command takes no argument":              {[]string{"active-role", "claim", "now"}, 2, "", usage},
		"help describes every command":                  {[]string{"openbao", "rejoin", "--help"}, 0, help, ""},
		"version prints the version":                    {[]string{"version"}, 0, "dev\n", ""},
		"switchover without a letter says what to pass": {[]string{"openbao", "switchover"}, 1, "", "ERROR: pass the letter of the machine to hand over to, such as b\n"},
		"a command refuses to run without root":         {[]string{"active-role", "status"}, 1, "", "ERROR: must run as root\n"},
		"an unknown postgres command prints the usage":  {[]string{"postgres", "demote"}, 2, "", usage},
		"step-down takes no argument":                   {[]string{"postgres", "step-down", "now"}, 2, "", usage},
		"rejoin without a letter says what to pass":     {[]string{"postgres", "rejoin"}, 1, "", "ERROR: pass the letter of the machine to follow, such as b\n"},
		// "soon" is no WAL position.
		"promote refuses what is no WAL position":        {[]string{"postgres", "promote", "--after", "soon"}, 1, "", "ERROR: 'soon' is not a WAL position, such as 0/5000028: pass the one step-down printed\n"},
		"promote takes only --after":                     {[]string{"postgres", "promote", "now"}, 1, "", "ERROR: promote takes only --after <position>\n"},
		"a postgres command refuses to run without root": {[]string{"postgres", "step-down"}, 1, "", "ERROR: must run as root\n"},
	} {
		t.Run(name, func(t *testing.T) {
			var out, errors bytes.Buffer
			h := node.New()
			h.Out, h.Err = &out, &errors
			h.Euid = func() int { return 1000 }
			h.Run = func(c node.Command) node.Result { t.Fatalf("ran %s", c.Name); return node.Result{} }
			code := run(h, test.args)
			if code != test.code || out.String() != test.out || errors.String() != test.error {
				t.Errorf("exit %d, stdout %q, stderr %q", code, out.String(), errors.String())
			}
		})
	}
}
