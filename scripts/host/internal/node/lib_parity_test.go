package node

// TestLibPythonParity runs lib.sh's Python programs (lib_pyprograms_test.go)
// and their Go ports on the same inputs and compares what they print, write
// and exit with, apart from the compose config hash, which Go computes over
// its own encoding, and the quoting of a value in a message. One python3
// process runs every case, through a harness that executes each program as
// `python3 -c` would. Skipped without python3.

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

const laPyHarness = `
import contextlib, io, json, os, sys, traceback, base64
req = json.load(sys.stdin)
saved_env = dict(os.environ)
results = []
for case in req:
    os.environ.clear()
    os.environ.update(saved_env if case.get("env") is None else case["env"])
    sys.argv = ["-c"] + (case["argv"] or [])
    sys.stdin = io.TextIOWrapper(io.BytesIO(base64.b64decode(case["stdin"])), encoding="utf-8")
    outb, errb = io.BytesIO(), io.BytesIO()
    out = io.TextIOWrapper(outb, encoding="utf-8", write_through=True)
    err = io.TextIOWrapper(errb, encoding="utf-8", write_through=True)
    status = 0
    with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
        try:
            exec(compile(case["program"], "<string>", "exec"), {"__name__": "__main__"})
        except SystemExit as e:
            if e.code is None:
                status = 0
            elif isinstance(e.code, int):
                status = e.code
            else:
                print(e.code, file=sys.stderr)
                status = 1
        except BaseException:
            traceback.print_exc()
            status = 1
    out.flush(); err.flush()
    results.append({"status": status, "stdout": base64.b64encode(outb.getvalue()).decode(),
                    "stderr": base64.b64encode(errb.getvalue()).decode()})
sys.stdout = sys.__stdout__
json.dump(results, sys.stdout)
`

type laPyCase struct {
	Program string            `json:"program"`
	Argv    []string          `json:"argv"`
	Stdin   string            `json:"stdin"` // base64
	Env     map[string]string `json:"env"`
}

type laPyResult struct {
	Status         int
	Stdout, Stderr string
}

// laPython runs the cases in one python3 and returns what each printed.
func laPython(t *testing.T, cases []laPyCase) []laPyResult {
	t.Helper()
	req, _ := json.Marshal(cases)
	cmd := exec.Command("python3", "-c", laPyHarness)
	cmd.Stdin = strings.NewReader(string(req))
	cmd.Env = append(os.Environ(), "PYTHONIOENCODING=utf-8")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("python3: %v\n%s", err, stderr.String())
	}
	var raw []struct {
		Status         int
		Stdout, Stderr string
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		t.Fatalf("python3 answered %q: %v", out, err)
	}
	res := make([]laPyResult, len(raw))
	for i, r := range raw {
		o, _ := base64.StdEncoding.DecodeString(r.Stdout)
		e, _ := base64.StdEncoding.DecodeString(r.Stderr)
		res[i] = laPyResult{r.Status, string(o), string(e)}
	}
	return res
}

func laB64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// laPyCheck is one comparison: a case for Python and what the Go port gave.
type laPyCheck struct {
	name string
	py   laPyCase
	// compare reports how the Go port's answer differs from Python's, or "".
	compare func(r laPyResult) string
}

var (
	laHexHash   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	laReprValue = regexp.MustCompile(`to '([^'\\]*)', not`)
)

func TestLibPythonParity(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("no python3")
	}
	dir := t.TempDir()
	var checks []laPyCheck

	// render_template.
	env := map[string]string{"A": "alpha", "B": "b$c ${D}", "EMPTY": "", "U": "üñí €", "_X1": "x1"}
	templates := map[string]string{
		"plain":      "a=${A}\nb=$B ${B}\n$ alone, ${A}${A}x ${_X1} ${EMPTY}.\n",
		"crlf":       "line one ${A}\r\nline two\rthree\r\n",
		"unicode":    "ü ${U} ${A}\n",
		"missing":    "${A} ${NOPE} ${ALSO_NOT} ${NOPE}\n",
		"not names":  "${1A} ${A-B} ${ A} $${A} ${A\n",
		"no newline": "${A}",
	}
	for name, text := range templates {
		src := filepath.Join(dir, "tpl-"+strings.ReplaceAll(name, " ", "-"))
		dst := src + ".out"
		if err := os.WriteFile(src, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		checks = append(checks, laPyCheck{"render_template " + name,
			laPyCase{Program: laPyRenderTemplate, Argv: []string{src, dst}, Env: env},
			func(r laPyResult) string {
				n, e := laNew(t)
				for k, v := range env {
					n.Env.Set(k, v)
				}
				got, ok := n.libRenderText([]byte(text))
				want, _ := os.ReadFile(dst)
				switch {
				case ok != (r.Status == 0):
					return fmt.Sprintf("Go ok %v, Python status %d", ok, r.Status)
				case ok && got != string(want):
					return fmt.Sprintf("Go rendered %q, Python %q", got, want)
				case e.Err.String() != r.Stderr:
					return fmt.Sprintf("Go said %q, Python %q", e.Err.String(), r.Stderr)
				}
				return ""
			}})
	}

	// piri_wallet_hex.
	for _, key := range []string{"00", "0123456789abcdef", "DEADbeef" + strings.Repeat("11", 28), " a1b2\n", "\x1ca1b2 ", "abc", "zz", ""} {
		key := key
		checks = append(checks, laPyCheck{"piri_wallet_hex " + fmt.Sprintf("%q", key),
			laPyCase{Program: laPyPiriWalletHex, Stdin: laB64(key)},
			func(r laPyResult) string {
				got, msg := libPiriWalletHex(key)
				if (msg == "") != (r.Status == 0) || got != r.Stdout {
					return fmt.Sprintf("Go %q (%q), Python %q status %d", got, msg, r.Stdout, r.Status)
				}
				return ""
			}})
	}

	// stopped_services.
	definition := laStoppedCompose + "\n"
	for _, c := range []struct{ states, services string }{
		{"caddy running\npostgres exited\npostgres-init exited", ""},
		{"caddy exited\ncaddy running\nunset-restart exited", ""},
		{"", ""},
		{"postgres paused", "postgres caddy"},
		{"caddy dead", "unset-restart postgres-init caddy"},
		{"x", "ingot"},
	} {
		c := c
		argv := append([]string{c.states}, sys.Fields(c.services)...)
		checks = append(checks, laPyCheck{"stopped_services " + fmt.Sprintf("%q %q", c.states, c.services),
			laPyCase{Program: laPyStoppedServices, Argv: argv, Stdin: laB64(definition)},
			func(r laPyResult) string {
				n, e := laNew(t)
				e.Run.On(laOK(laStoppedCompose), "docker", "compose")
				e.Run.On(laOK(c.states+"\n"), "docker", "ps")
				got, ok := n.StoppedServices("platform", sys.Fields(c.services)...)
				want := sys.TrimNewlines(r.Stdout)
				if ok != (r.Status == 0) || got != want {
					return fmt.Sprintf("Go %q %v, Python %q status %d", got, ok, want, r.Status)
				}
				return ""
			}})
	}

	// compose_config_hash, on a node directory with files, a directory, and
	// symlinks into and out of it.
	root := filepath.Join(dir, "node")
	for p, content := range map[string]string{
		"platform/Caddyfile":             "site {\n}\n",
		"platform/alloy/config.alloy":    "logging {}\n",
		"platform/alloy/sub/extra.river": "x\n",
		"platform/alloy/.hidden":         "h\n",
		"outside.txt":                    "never hashed\n",
	} {
		full := filepath.Join(root, p)
		if p == "outside.txt" {
			full = filepath.Join(dir, p)
		}
		_ = os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.Symlink(filepath.Join(root, "platform/Caddyfile"), filepath.Join(root, "platform/alloy/link-to-file"))
	_ = os.Symlink(filepath.Join(root, "platform"), filepath.Join(root, "platform/alloy/link-to-dir"))
	_ = os.Symlink(filepath.Join(dir, "outside.txt"), filepath.Join(root, "platform/outside-link"))
	_ = os.Symlink(filepath.Join(dir, "nowhere"), filepath.Join(root, "platform/alloy/dangling"))
	bind := func(source string) string {
		return fmt.Sprintf(`{"type": "bind", "source": %q, "target": "/x"}`, source)
	}
	document := `{"name": "filone-platform", "services": {
  "caddy": {"image": "caddy@sha256:any", "environment": {"A": "ü€\u0001\u007f😀", "N": null}, "restart": "unless-stopped",
    "cpus": 0.5, "mem": 1e16, "tiny": 1.5e-7, "big": 123456789012345678901234567890, "neg": -0, "f": 100.0, "e2": 1E2,
    "networks": {"default": null, "edge": {"aliases": ["a"]}},
    "volumes": [` + bind(filepath.Join(root, "platform/Caddyfile")) + `, ` + bind(filepath.Join(root, "platform/outside-link")) + `,
      {"type": "volume", "source": "caddy_data", "target": "/data"}, ` + bind("") + `, ` + bind(filepath.Join(root, "missing")) + `],
    "secrets": [{"source": "s1", "target": "s1"}, "short"], "configs": [{"source": "c1"}]},
  "alloy": {"image": "grafana/alloy", "networks": ["default", "missing-net"],
    "volumes": [` + bind(filepath.Join(root, "platform/alloy")) + `, ` + bind(root) + `]},
  "bare": {"image": "x"}},
  "networks": {"default": {"name": "filone"}, "edge": {"external": true}},
  "volumes": {"caddy_data": {"name": "d"}}, "secrets": {"s1": {"file": "/run/s1"}}, "configs": {}}`
	for _, c := range []struct{ service, scope string }{{"", ""}, {"caddy", ""}, {"caddy", "definition"}, {"alloy", ""}, {"alloy", "definition"}, {"bare", ""}, {"", "definition"}, {"nope", ""}} {
		c := c
		argv := []string{}
		if c.service != "" {
			argv = append(argv, c.service)
		}
		checks = append(checks, laPyCheck{"compose_config_hash " + c.service + " " + c.scope,
			laPyCase{Program: laPyComposeConfigHash, Argv: argv, Stdin: laB64(document),
				Env: map[string]string{"FILONE_HASH_ROOT": root, "FILONE_HASH_SCOPE": c.scope}},
			func(r laPyResult) string {
				// The Go hash is over Go's encoding of the definition, so only
				// the decision to hash at all is Python's.
				doc, err := decodeComposeDocument([]byte(document))
				if err != nil {
					return err.Error()
				}
				got, err := libComposeHash(&sys.Files{UID: -1, GID: -1}, root, doc, c.service, c.scope)
				if (err == nil) != (r.Status == 0) || (err == nil && !laHexHash.MatchString(got)) {
					return fmt.Sprintf("Go %q (%v), Python status %d: %s", got, err, r.Status, r.Stderr)
				}
				return ""
			}})
	}

	// import_service_address.
	for _, subnet := range []string{"172.18.0.0/16", "192.0.2.0/30", "192.0.2.0/31", "192.0.2.0/32", "10.0.0.0/8", "0.0.0.0/0",
		"10.1.2.0/255.255.255.0", "10.1.2.0/0.0.0.255", "10.1.2.0/255.0.255.0", "10.1.2.0/016", "10.1.2.1/24", "10.1.2.0",
		"010.1.2.0/24", "10.1.2.0/33", "10.1.2.0/", "10.1.2/24", "2001:db8::/64", "2001:0db8:0:0::/48", "2001:db8::1/64",
		"filone", "", "1.2.3.4/24/1", "256.0.0.0/8"} {
		subnet := subnet
		checks = append(checks, laPyCheck{"import_service_address " + subnet,
			laPyCase{Program: laPyImportServiceAddress, Argv: []string{subnet}},
			func(r laPyResult) string {
				got, msg := libImportServiceAddress(subnet)
				gotOut, gotErr := "", ""
				if msg == "" {
					gotOut = got + "\n"
				} else {
					gotErr = msg + "\n"
				}
				if (msg == "") != (r.Status == 0) || gotOut != r.Stdout || gotErr != r.Stderr {
					return fmt.Sprintf("Go %q %q, Python %q %q status %d", gotOut, gotErr, r.Stdout, r.Stderr, r.Status)
				}
				return ""
			}})
	}

	// import_site_secret_file's check.
	a32 := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 32)))
	for _, v := range []string{a32, " " + a32 + "\n", "\t" + a32 + "\v\f\r", a32[:20] + "\n" + a32[20:], strings.TrimSuffix(a32, "="),
		a32 + "=", "=" + a32, a32[:40] + "=" + a32[41:], base64.URLEncoding.EncodeToString([]byte(strings.Repeat("\xfb", 32))),
		base64.StdEncoding.EncodeToString([]byte(strings.Repeat("c", 31))), base64.StdEncoding.EncodeToString([]byte(strings.Repeat("c", 48))),
		strings.Repeat("e", 64), "not base64 at all!", "", "YR==", strings.TrimSuffix(a32, "=") + "B", a32 + "YWE=", " " + a32} {
		v := v
		checks = append(checks, laPyCheck{"import_site_secret_file " + fmt.Sprintf("%q", v),
			laPyCase{Program: laPyImportSiteSecretFile, Stdin: laB64(v)},
			func(r laPyResult) string {
				text, status := libSiteSecretText(v)
				if status != r.Status || text != r.Stdout {
					return fmt.Sprintf("Go %q status %d, Python %q status %d", text, status, r.Stdout, r.Status)
				}
				return ""
			}})
	}

	// ledger_dsn_fields.
	base := "host=db.example port=5433 dbname=ledger user=import sslmode=verify-full"
	for _, dsn := range []string{base, base + " connect_timeout=7 application_name=x options=-cstatement_timeout=15s",
		base + " options=--lock-timeout=5s", base + " options=-cfoo.bar='x'", base + " options=-c", base + " options=-cx=",
		"host = db.example dbname= ledger user =import sslmode=verify-full", base + " port=0", base + " port=65536", base + " port=007",
		base + " port=x", base + " connect_timeout=0", base + " keepalives=0 keepalives_idle=60 keepalives_interval=15 keepalives_count=4",
		base + " keepalives=-1", base + " target_session_attrs=any password=x", "postgresql://u@h/d", `host=a\b`, "host=a,b dbname=d user=u sslmode=verify-full",
		"host= dbname=d user=u sslmode=verify-full", "dbname=d user=u sslmode=verify-full", "sslmode=verify-full host=h dbname=d user=u host=h2",
		"  ", "", "host", "host=h =x", "1host=h", "host=h\vdbname=d\x1cuser=u sslmode=verify-full", base + " application_name=ü"} {
		dsn := dsn
		checks = append(checks, laPyCheck{"ledger_dsn_fields " + fmt.Sprintf("%q", dsn),
			laPyCase{Program: laPyLedgerDsnFields, Argv: []string{dsn}},
			func(r laPyResult) string {
				lines, msg := libLedgerDSNFields(dsn)
				gotOut, gotErr := "", ""
				if msg == "" {
					gotOut = strings.Join(lines, "\n") + "\n"
				} else {
					gotErr = "the ledger DSN " + msg + "\n"
				}
				// Python quoted a refused value as repr does, Go as %q does.
				wantErr := laReprValue.ReplaceAllString(r.Stderr, `to "$1", not`)
				if (msg == "") != (r.Status == 0) || gotOut != r.Stdout || gotErr != wantErr {
					return fmt.Sprintf("Go %q %q, Python %q %q status %d", gotOut, gotErr, r.Stdout, r.Stderr, r.Status)
				}
				return ""
			}})
	}

	// piri_data_dir's and require_reset_for_postgres_18's readers.
	dataDoc := `{"services": {"piri-1": {"volumes": [{"type": "bind", "source": "/d/p1", "target": "/data/piri"}, {"source": "/d/p1b", "target": "/data/piri"}]},
  "piri": {"volumes": [{"source": "/d/p", "target": "/data/piri"}, "short:/x"]}, "ingot": {"volumes": [{"source": "/d/i", "target": "/data"}]},
  "piri-x": {"volumes": [{"source": "/d/px", "target": "/data/piri"}]}, "rag": {"volumes": [{"source": "/d/r", "target": "/data"}]}, "none": {}}}`
	for _, service := range []string{"piri-1", "piri", "ingot", "none", "missing"} {
		service := service
		checks = append(checks, laPyCheck{"piri_data_dir " + service,
			laPyCase{Program: laPyPiriDataDir, Argv: []string{service}, Stdin: laB64(dataDoc)},
			func(r laPyResult) string {
				n, _ := laNew(t)
				dirs, ok := n.libDataDirsOf([]byte(dataDoc), func(name string) (string, bool) { return "/data/piri", name == service }, service)
				got := ""
				for _, d := range dirs {
					got += d + "\n"
				}
				if ok != (r.Status == 0) || got != r.Stdout {
					return fmt.Sprintf("Go %q %v, Python %q status %d", got, ok, r.Stdout, r.Status)
				}
				return ""
			}})
	}
	checks = append(checks, laPyCheck{"require_reset_for_postgres_18's directories",
		laPyCase{Program: laPyRequireResetForPostgres18, Stdin: laB64(dataDoc)},
		func(r laPyResult) string {
			n, _ := laNew(t)
			dirs, ok := n.libDataDirsOf([]byte(dataDoc), func(name string) (string, bool) {
				switch {
				case libAppDataService.MatchString(name):
					return "/data/piri", true
				case name == "ingot":
					return "/data", true
				}
				return "", false
			}, "")
			got := ""
			for _, d := range dirs {
				got += d + "\n"
			}
			if ok != (r.Status == 0) || got != r.Stdout {
				return fmt.Sprintf("Go %q %v, Python %q status %d", got, ok, r.Stdout, r.Status)
			}
			return ""
		}})

	cases := make([]laPyCase, len(checks))
	for i, c := range checks {
		cases[i] = c.py
	}
	results := laPython(t, cases)
	for i, c := range checks {
		if diff := c.compare(results[i]); diff != "" {
			t.Errorf("%s: %s", c.name, diff)
		}
	}
}
