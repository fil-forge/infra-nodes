// Package reportimportcerts is the port of scripts/host/report-import-certs.sh:
// report when the import service's mutual-TLS certificates expire to Alloy's
// textfile collector, as import_certs.prom. The help text below says what it
// reports and when.
package reportimportcerts

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name.
const Name = "report-import-certs"

// PKIMount is the OpenBao PKI engine the client certificates are read from.
const PKIMount = "import-pki"

// help is what --help prints: the bash script's header comment.
const help = `Report when the import service's mutual-TLS certificates expire to Alloy's
textfile collector, as import_certs.prom:

  import_tls_not_after_timestamp{cert="ca", name}      each CA in the client
                                                       CA bundle the service
                                                       trusts
  import_tls_not_after_timestamp{cert="server", name}  the service's own
                                                       certificate
  import_tls_not_after_timestamp{cert="client", name}  the newest unrevoked
                                                       certificate the PKI
                                                       store holds for each
                                                       allow-listed client

The value is the certificate's notAfter as Unix time, and name is its common
name. The CA and server values come from client-ca.pem and server.pem, the
files deploy-import.sh renders for the service, so they say what the service
runs with. While the bundle holds two CAs, during a CA switch, each has its
own series; two certificates with the same name report the earlier expiry.

The client values come from the node's OpenBao PKI engine at import-pki,
read with the host token: the newest certificate, by notBefore, for each name
in IMPORT_SERVICE_ALLOWED_CLIENTS. A client whose certificate was not signed
there, such as one from the CA it replaced, has no series. Until the engine
is mounted, the client series are left out and the run still succeeds. Once
it is mounted, a list the host token is refused fails the run.

A node whose apps compose.yml has no import-service gets no file. A rendered
file that is missing, as on a reboot before the import service is deployed
again, leaves its series out of the report.

Runs from filone-import-certs.timer every fifteen minutes; the import
service's runbook enables the timer. Run it by hand, as root, to report now.
It reads and changes nothing but its own file, so it takes no lock. When
OpenBao cannot be read, the last report stays in place and the run fails:
node_textfile_mtime_seconds for the file then stops moving.

Usage:
  scripts/host/report-import-certs.sh
`

// Main runs the command.
func Main(h *sys.Host, args []string) {
	arg := ""
	if len(args) > 0 {
		arg = args[0]
	}
	switch arg {
	case "":
	case "-h", "--help":
		io.WriteString(h.Stdout, help)
		h.Exit(0)
	default:
		h.Die("unknown option: %s", arg)
	}

	n := node.New(h)
	n.Init()

	prom := n.MetricsDir + "/import_certs.prom"
	serviceSecrets := node.SecretsDir + "/import-service"

	// Read without interpolation, as deploy-import does, so a node whose
	// settings are still placeholders is read the same as one that runs.
	r := h.Exec(sys.Cmd{Argv: []string{"docker", "compose", "--project-directory", n.NodeDir + "/apps", "-p", "filone-apps",
		"config", "--no-interpolate", "--services"}, Stderr: h.Stderr})
	if !r.OK() {
		h.Die("could not read the services in nodes/%s/apps/compose.yml", n.Name)
	}
	if !hasLine(r.Out(), "import-service") {
		_ = h.Files.Remove(prom)
		h.Exit(0)
	}

	// The series, one per line as "<cert>\t<name>\t<not after>".
	var series []string

	caFile := serviceSecrets + "/client-ca.pem"
	if h.Files.IsFile(caFile) {
		for _, line := range certLines(n, caFile, readFile(h, caFile)) {
			f := strings.Split(line, "\t")
			series = append(series, "ca\t"+field(f, 3)+"\t"+field(f, 2))
		}
	} else {
		h.Say("no %s; the CA series are left out until deploy-import.sh renders it", caFile)
	}

	serverFile := serviceSecrets + "/server.pem"
	if h.Files.IsFile(serverFile) {
		// The first certificate is the service's own; any after it is a chain.
		if lines := certLines(n, serverFile, readFile(h, serverFile)); len(lines) > 0 {
			f := strings.Split(lines[0], "\t")
			series = append(series, "server\t"+field(f, 3)+"\t"+field(f, 2))
		}
	} else {
		h.Say("no %s; the server series is left out until deploy-import.sh renders it", serverFile)
	}

	// bao dies when there is no token; say it here instead.
	if h.Env.Get("BAO_TOKEN") == "" && !h.Files.NonEmpty(node.BaoTokenFile) {
		h.Die("no OpenBao token at %s; run provision-platform.sh first", node.BaoTokenFile)
	}

	// With -format=json the CLI answers a LIST with nothing under the path,
	// mount or no mount, by printing {} and exiting 2: there is no client to
	// report either way. A token whose policy does not cover the path is
	// refused with a 403 whether or not the mount exists, so reading the CA,
	// which needs no token, tells those apart: a missing mount answers "No
	// value found", or a 403 to a token with no policy for it, and a mounted
	// engine answers. A missing mount is skipped; a mounted engine the host
	// token may not list fails the run, as does anything else, such as a
	// sealed or unreachable OpenBao.
	var serials []string
	list := n.Bao("list", "-format=json", PKIMount+"/certs")
	switch {
	case list.OK():
		var ok bool
		if serials, ok = jqEach(list.Stdout); !ok {
			h.Die("could not read the list of %s certificates as JSON", PKIMount)
		}
	case isEmptyObject(list.Stdout):
		h.Say("OpenBao's %s holds no certificates, or is not mounted yet; the client series are left out", PKIMount)
	case !bytes.Contains(list.Stderr, []byte("Code: 403")):
		h.Stderr.Write(list.Stderr)
		h.Die("could not list the certificates in OpenBao's %s", PKIMount)
	default:
		ca := n.Bao("read", "-format=json", PKIMount+"/cert/ca")
		switch {
		case ca.OK():
			h.Stderr.Write(list.Stderr)
			h.Die("OpenBao's %s is mounted but the host token may not list its certificates; does the host policy cover %s/certs?", PKIMount, PKIMount)
		case bytes.Contains(ca.Stderr, []byte("No value found")) || bytes.Contains(ca.Stderr, []byte("Code: 403")):
			h.Say("OpenBao has no %s engine yet; the client series are left out", PKIMount)
		default:
			h.Stderr.Write(list.Stderr)
			h.Stderr.Write(ca.Stderr)
			h.Die("could not tell whether OpenBao's %s is mounted", PKIMount)
		}
	}

	allowed := "," + n.Getenv("IMPORT_SERVICE_ALLOWED_CLIENTS") + ","
	var clients []string
	for _, serial := range serials {
		if serial == "" {
			continue
		}
		cert := n.Bao("read", "-format=json", PKIMount+"/cert/"+serial)
		h.Stderr.Write(cert.Stderr)
		if !cert.OK() {
			h.Die("could not read certificate %s from OpenBao's %s", serial, PKIMount)
		}
		revoked, pem, ok := certRecord(cert.Stdout)
		if !ok {
			h.Die("could not read certificate %s from OpenBao's %s as JSON", serial, PKIMount)
		}
		if revoked != "0" {
			continue
		}
		label := "OpenBao's " + PKIMount + "/cert/" + serial
		for _, line := range certLines(n, label, pem) {
			notBefore, notAfter, cn := tabFields(line)
			if strings.Contains(allowed, ","+cn+",") {
				clients = append(clients, cn+"\t"+notBefore+"\t"+notAfter)
			}
		}
	}

	// The newest certificate per name: the latest notBefore, then the latest
	// notAfter.
	sortLines(clients, []key{{1, false, false}, {2, true, true}, {3, true, true}})
	seen := map[string]bool{}
	for _, line := range clients {
		f := strings.Split(line, "\t")
		if !seen[field(f, 1)] {
			seen[field(f, 1)] = true
			series = append(series, "client\t"+field(f, 1)+"\t"+field(f, 3))
		}
	}

	// Written aside and moved, as deploy.prom is, so a scrape never reads
	// half a file. The family is declared once, here, and in no other file.
	var b strings.Builder
	b.WriteString("# HELP import_tls_not_after_timestamp Unix time a certificate of the import service's mutual TLS expires.\n")
	b.WriteString("# TYPE import_tls_not_after_timestamp gauge\n")
	// The earliest expiry for a cert and name that appear twice.
	sortLines(series, []key{{1, false, false}, {2, false, false}, {3, true, false}})
	seen = map[string]bool{}
	for _, line := range series {
		f := strings.Split(line, "\t")
		k := field(f, 1) + "\t" + field(f, 2)
		if seen[k] {
			continue
		}
		seen[k] = true
		name := strings.ReplaceAll(field(f, 2), `\`, `\\`)
		name = strings.ReplaceAll(name, `"`, `\"`)
		fmt.Fprintf(&b, "import_tls_not_after_timestamp{cert=\"%s\",name=\"%s\"} %s\n", field(f, 1), name, field(f, 3))
	}
	if err := h.Files.WriteAtomic(prom, []byte(b.String()), 0o644); err != nil {
		h.Warn("mktemp: failed to create file via template '%s/.import-certs.XXXXXX': %v", n.MetricsDir, err)
		h.Exit(1)
	}
}

// tabFields is `IFS=$'\t' read -r not_before not_after cn`.
func tabFields(line string) (string, string, string) {
	rest := strings.TrimLeft(line, "\t")
	a, rest, _ := strings.Cut(rest, "\t")
	rest = strings.TrimLeft(rest, "\t")
	b, rest, _ := strings.Cut(rest, "\t")
	return a, b, strings.Trim(rest, "\t")
}

// field is awk's $i: "" past the last field.
func field(f []string, i int) string {
	if i-1 < len(f) {
		return f[i-1]
	}
	return ""
}

// hasLine is grep -qx.
func hasLine(text, line string) bool {
	for _, l := range sys.Lines(text) {
		if l == line {
			return true
		}
	}
	return false
}

func readFile(h *sys.Host, p string) []byte {
	data, err := h.Files.Read(p)
	if err != nil {
		h.Warn("%s: %v", p, err)
		h.Exit(1)
	}
	return data
}

var (
	subjectPrefix = regexp.MustCompile(`^subject= ?`)
	subjectCN     = regexp.MustCompile(`^(.*,)?CN=([^,]*).*`)
)

// certLines is cert_lines: one line per certificate in PEM data, notBefore
// and notAfter as Unix time, then the common name, tab-separated. Anything
// that is not a certificate is skipped. label names the data in a message.
func certLines(n *node.Node, label string, data []byte) []string {
	var out []string
	block := ""
	inCert := false
	for _, line := range readLines(data) {
		switch line {
		case "-----BEGIN CERTIFICATE-----":
			inCert = true
			block = line + "\n"
		case "-----END CERTIFICATE-----":
			if !inCert {
				continue
			}
			inCert = false
			block += line + "\n"
			dates := n.Exec(sys.Cmd{Argv: []string{"openssl", "x509", "-noout", "-startdate", "-enddate"},
				Stdin: []byte(block + "\n"), Stderr: n.Stderr})
			if !dates.OK() {
				n.Die("could not read a certificate in %s", label)
			}
			subj := n.Exec(sys.Cmd{Argv: []string{"openssl", "x509", "-noout", "-subject", "-nameopt", "RFC2253"},
				Stdin: []byte(block + "\n"), Stderr: n.Stderr})
			if !subj.OK() {
				n.Die("could not read a certificate's subject in %s", label)
			}
			subject := subj.Out()
			cn := ""
			for _, l := range sys.Lines(subject + "\n") {
				l = subjectPrefix.ReplaceAllString(l, "")
				if m := subjectCN.FindStringSubmatch(l); m != nil {
					cn += m[2] + "\n"
				}
			}
			cn = sys.TrimNewlines(cn)
			if cn == "" {
				cn = subject
			}
			times, ok := jqDates(dates.Out())
			if !ok {
				n.Die("could not read a certificate's dates in %s", label)
			}
			out = append(out, times[0]+"\t"+times[1]+"\t"+cn)
		default:
			if inCert {
				block += line + "\n"
			}
		}
	}
	return out
}

// readLines is `while IFS= read -r line || [ -n "$line" ]`: every line, the
// last one without its newline too, and NUL bytes dropped as bash drops them.
func readLines(data []byte) []string {
	return sys.Lines(strings.ReplaceAll(string(data), "\x00", ""))
}

var notPrefix = regexp.MustCompile(`^not(Before|After)=`)

// jqDates is what
//
//	jq -nRr '[inputs] | map(sub("^not(Before|After)="; "")
//	        | strptime("%b %d %H:%M:%S %Y GMT") | mktime)'
//
// made of openssl's two lines: each date as Unix time. It indexes .[0] and
// .[1], which are null, printed as "null", when openssl printed fewer.
func jqDates(text string) ([2]string, bool) {
	out := [2]string{"null", "null"}
	for i, line := range sys.Lines(text + "\n") {
		s := notPrefix.ReplaceAllString(line, "")
		t, err := strptime(s)
		if err != nil {
			return out, false
		}
		if i < 2 {
			out[i] = strconv.FormatInt(t.Unix(), 10)
		}
	}
	return out, true
}

// strptime is glibc's strptime with "%b %d %H:%M:%S %Y GMT" in the C locale,
// for the dates openssl prints: "Jun  3 00:00:00 2027 GMT".
func strptime(s string) (time.Time, error) {
	return time.Parse("Jan _2 15:04:05 2006 GMT", normalise(s))
}

// normalise puts the single spaces strptime's format reads as "any blanks"
// back where openssl pads the day with a second one.
func normalise(s string) string {
	f := strings.Fields(s)
	if len(f) != 5 {
		return s
	}
	if len(f[1]) == 1 {
		f[1] = " " + f[1]
	}
	return strings.Join(f, " ")
}

// jqEach is jq -r '.[]' of the list OpenBao printed: each element of an
// array, or each value of an object, raw when a string. False where jq
// fails: on anything else, or on what is not JSON.
func jqEach(data []byte) ([]string, bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var out []string
	for {
		t, err := dec.Token()
		if err == io.EOF {
			return out, true
		}
		if err != nil {
			return nil, false
		}
		d, ok := t.(json.Delim)
		if !ok || (d != '[' && d != '{') {
			return nil, false
		}
		for dec.More() {
			if d == '{' {
				if _, err := dec.Token(); err != nil {
					return nil, false
				}
			}
			var v any
			if err := dec.Decode(&v); err != nil {
				return nil, false
			}
			out = append(out, jqRaw(v))
		}
		if _, err := dec.Token(); err != nil {
			return nil, false
		}
	}
}

// jqRaw is a value as jq -r prints it: a string raw, anything else as
// compact JSON.
func jqRaw(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// isEmptyObject is [ "$(jq -c . <file>)" = "{}" ]: the output is one empty
// JSON object.
func isEmptyObject(data []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(data))
	var v any
	if err := dec.Decode(&v); err != nil {
		return false
	}
	if m, ok := v.(map[string]any); !ok || len(m) != 0 {
		return false
	}
	var more any
	return dec.Decode(&more) == io.EOF
}

// certRecord reads `bao read -format=json <mount>/cert/<serial>`: what
// jq -r '.data.revocation_time // 0' and jq -r '.data.certificate' printed,
// the second with jq's newline. False where jq would fail.
func certRecord(data []byte) (revoked string, pem []byte, ok bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return "", nil, false
	}
	index := func(v any, k string) (any, bool) {
		switch x := v.(type) {
		case nil:
			return nil, true
		case map[string]any:
			return x[k], true
		}
		return nil, false
	}
	d, ok := index(doc, "data")
	if !ok {
		return "", nil, false
	}
	rt, ok := index(d, "revocation_time")
	if !ok {
		return "", nil, false
	}
	switch x := rt.(type) {
	case nil:
		revoked = "0"
	case bool:
		revoked = "0"
		if x {
			revoked = "true"
		}
	case json.Number:
		if f, err := strconv.ParseFloat(x.String(), 64); err == nil && f == 0 {
			revoked = "0"
		} else {
			revoked = x.String()
		}
	default:
		revoked = jqRaw(x)
	}
	c, _ := index(d, "certificate")
	if c == nil {
		return revoked, []byte("null\n"), true
	}
	return revoked, []byte(jqRaw(c) + "\n"), true
}

// key is one sort -k<field>,<field>[n][r] key.
type key struct {
	field   int
	numeric bool
	reverse bool
}

// sortLines is `sort -t $'\t' -k...` in the C locale: by each key in turn,
// then by the whole line, as GNU sort breaks ties.
func sortLines(lines []string, keys []key) {
	sort.SliceStable(lines, func(i, j int) bool {
		a, b := strings.Split(lines[i], "\t"), strings.Split(lines[j], "\t")
		for _, k := range keys {
			x, y := field(a, k.field), field(b, k.field)
			c := 0
			if k.numeric {
				c = compareNumbers(x, y)
			} else {
				c = strings.Compare(x, y)
			}
			if k.reverse {
				c = -c
			}
			if c != 0 {
				return c < 0
			}
		}
		return lines[i] < lines[j]
	})
}

// compareNumbers is sort -n on two fields: their leading numbers, and 0 for a
// field that does not start with one.
func compareNumbers(x, y string) int {
	a, b := leadingNumber(x), leadingNumber(y)
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

var numberPrefix = regexp.MustCompile(`^[ \t]*-?[0-9]*(\.[0-9]*)?`)

func leadingNumber(s string) float64 {
	m := strings.TrimSpace(numberPrefix.FindString(s))
	f, _ := strconv.ParseFloat(m, 64)
	return f
}
