// Package importca is the port of scripts/host/import-ca.sh: the import
// service's capture CA, the CA its mutual TLS trusts for the capture boxes'
// client certificates, and that signs its own server certificate. The help
// text below says what each subcommand does.
package importca

import (
	"bytes"
	"encoding/json"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name.
const Name = "import-ca"

// help is what --help prints: the bash script's header comment.
const help = `The import service's capture CA: the CA its mutual TLS trusts for the capture
boxes' client certificates, and that signs its own server certificate. It
lives in the PKI engine of this node's OpenBao, so its key is generated there
and never leaves.

Run by an operator in an SSM session. Every subcommand checks what OpenBao
returned with ` + "`" + `openssl verify -x509_strict` + "`" + ` and prints the subject, issuer
and expiry of each certificate, never a key or a token but the one init mints.
A certificate that runs out within 30 days gets a warning, and so does a CA
with less than 210 days left, since from then on it can no longer issue a
180-day certificate.

  init            Root token on stdin. Enables the PKI mount, generates the
                  CA (EC P-256, two years) unless it exists, writes the server
                  and client roles, the issuer policy and the host policy's
                  read lines, and mints the issuer token, printed once for
                  1Password and never stored here. Earlier issuer tokens are
                  revoked. Safe to re-run, which is also how the issuer token
                  is replaced.
  sign <name> [csr-file]
                  Issuer token on stdin, then the box's CSR on stdin unless a
                  file is named. <name> must be in
                  IMPORT_SERVICE_ALLOWED_CLIENTS. Prints the box's
                  certificate, valid 180 days.
  server --ip <address>
                  Root token on stdin. Issues the service's certificate for
                  the appliance's address, valid 180 days, and writes it and
                  its key to filone/import-service tls_cert and tls_key.
  trust [--with-old]
                  Under the host token. Sets filone/import-service client_ca
                  to this CA, or with --with-old to this CA and the one in
                  filone/import-ca ca_cert, for the switch from that CA.

A token on stdin is its first line, or is asked for without echo when stdin
is a terminal. Every subcommand reads stdin before it runs anything through
` + "`" + `docker exec -i` + "`" + `, which would otherwise swallow it. The next deploy-import.sh
renders what server and trust wrote.

Usage:
  scripts/host/import-ca.sh init
  scripts/host/import-ca.sh sign <name> [csr-file]
  scripts/host/import-ca.sh server --ip <address>
  scripts/host/import-ca.sh trust [--with-old]
`

const (
	pki          = node.ImportPKIMount
	caCommonName = "import-service capture CA"
	// caTTL is two years. The mount's max-lease-ttl is raised to match,
	// since a mount caps what it issues at its own maximum.
	caTTL = "17520h"
	// leafTTL is 180 days, for the box certificates and the service's.
	leafTTL = "4320h"
	// issuerPeriod is the issuer token's period. OpenBao caps a period at the
	// token store's maximum TTL, 32 days unless raised, so the token lapses 32
	// days after it was minted or last used: every sign renews it, and init
	// mints a replacement.
	issuerPeriod     = "768h"
	serverCommonName = "import-service"
	// In the node's KV mount.
	servicePath = "import-service"
	oldCAPath   = "import-ca"
	// warnSeconds is 30 days, in seconds, for openssl x509 -checkend.
	warnSeconds = "2592000"
	// caWarnSeconds is 210 days: a CA with less left than a leaf's 180 days
	// and the 30-day warning refuses to issue one, since
	// leaf_not_after_behavior is err.
	caWarnSeconds = "18144000"

	// script is the bash version's $0 as the usage lines name it, which the
	// messages that tell the operator what to run give.
	script = "scripts/host/import-ca.sh"
)

// Main runs the command.
func Main(h *sys.Host, args []string) {
	command := ""
	if len(args) > 0 {
		command, args = args[0], args[1:]
	}
	switch command {
	case "-h", "--help":
		io.WriteString(h.Stdout, help)
		h.Exit(0)
	case "init", "sign", "server", "trust":
	default:
		io.WriteString(h.Stderr, help)
		h.Exit(2)
	}

	n := node.New(h)
	n.Init()

	base := h.Env.Default("TMPDIR", "/tmp")
	_ = h.Files.MkdirAll(base, 0o755)
	work, err := os.MkdirTemp(h.Files.Path(base), "import-ca.")
	if err != nil {
		h.Warn("mktemp: failed to create directory via template '%s/import-ca.XXXXXX': %v", base, err)
		h.Exit(1)
	}
	defer os.RemoveAll(work)

	c := &ca{n: n, h: h, work: work}
	switch command {
	case "init":
		c.init(args)
	case "sign":
		c.sign(args)
	case "server":
		c.server(args)
	case "trust":
		c.trust(args)
	}
}

type ca struct {
	n    *node.Node
	h    *sys.Host
	work string
}

// --- Helpers -----------------------------------------------------------------

// bao is lib.sh's bao: the bao CLI in the node's OpenBao container under
// token, or BAO_TOKEN, or the host token, with stdin given and its output
// where the caller sends it; nil captures it.
func (c *ca) bao(token string, stdin []byte, stdout, stderr io.Writer, args ...string) sys.Result {
	if token == "" {
		token = c.n.BaoToken()
	}
	argv := append([]string{"docker", "exec", "-i", "-e", "BAO_ADDR=http://127.0.0.1:8200", "-e", "BAO_TOKEN", node.BaoContainer, "bao"}, args...)
	return c.h.Exec(sys.Cmd{Argv: argv, Env: c.h.Env.With("BAO_TOKEN=" + token), Stdin: stdin, Stdout: stdout, Stderr: stderr})
}

// loud is `bao args >/dev/null`: stderr passed through.
func (c *ca) loud(args ...string) bool { return c.bao("", nil, nil, c.h.Stderr, args...).OK() }

// out is $(bao args): stdout captured, stderr passed through.
func (c *ca) out(token string, stdin []byte, args ...string) (string, bool) {
	r := c.bao(token, stdin, nil, c.h.Stderr, args...)
	return r.Out(), r.OK()
}

// openssl runs openssl with stdout captured and stderr passed through.
func (c *ca) openssl(args ...string) sys.Result {
	return c.h.Exec(sys.Cmd{Argv: append([]string{"openssl"}, args...), Stderr: c.h.Stderr})
}

// quietSSL runs openssl with stderr discarded too.
func (c *ca) quietSSL(args ...string) sys.Result {
	return c.h.Exec(sys.Cmd{Argv: append([]string{"openssl"}, args...)})
}

func (c *ca) write(name, content string) string {
	p := filepath.Join(c.work, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		c.h.Warn("%s: %v", p, err)
		c.h.Exit(1)
	}
	return p
}

// toStderr is the node with its stdout sent to stderr, as `fn >&2` runs a
// function.
func (c *ca) toStderr() *node.Node {
	host := *c.h
	host.Stdout = c.h.Stderr
	n := *c.n
	n.Host = &host
	return &n
}

// stdinIsTerminal is [ -t 0 ].
func (c *ca) stdinIsTerminal() bool {
	f, ok := c.h.Stdin.(*os.File)
	if !ok {
		return false
	}
	var t syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&t)))
	return errno == 0
}

// readToken is read_token: the first line of stdin, or a prompt without echo
// on a terminal. Callers keep it in a variable and never echo it.
func (c *ca) readToken(label string) string {
	token := ""
	if c.stdinIsTerminal() {
		token, _ = c.n.ReadSecret(label + ": ")
		io.WriteString(c.h.Stderr, "\n")
	} else {
		token = c.readLine()
	}
	if token == "" {
		c.h.Die("no %s given", label)
	}
	return token
}

// readLine is `IFS= read -r line || true`: one line of stdin, read a byte at
// a time so the rest stays for the next reader, NUL bytes dropped.
func (c *ca) readLine() string {
	var line []byte
	buf := make([]byte, 1)
	for {
		k, err := c.h.Stdin.Read(buf)
		if k == 1 {
			if buf[0] == '\n' {
				return string(line)
			}
			if buf[0] != 0 {
				line = append(line, buf[0])
			}
			continue
		}
		if err != nil {
			return string(line)
		}
	}
}

// jsonDataField is json_data_field: one field of the JSON object's "data",
// which must be a non-empty string. False, having said so on stderr as
// Python's sys.exit did, otherwise.
func (c *ca) jsonDataField(response, field string) (string, bool) {
	var doc map[string]any
	if err := json.Unmarshal([]byte(response), &doc); err != nil {
		c.h.Warn("json.decoder.JSONDecodeError: %v", err)
		return "", false
	}
	data, _ := doc["data"].(map[string]any)
	value, _ := data[field].(string)
	if value == "" {
		c.h.Warn("the response carries no data.%s", field)
		return "", false
	}
	return value, true
}

// summarise is summarise: the subject, issuer and expiry of each certificate
// in a PEM file, and a warning for any that runs out within 30 days, or for
// a CA within 210 days.
func (c *ca) summarise(pemFile string) {
	dir := filepath.Join(c.work, "summary")
	os.RemoveAll(dir)
	if err := os.Mkdir(dir, 0o755); err != nil {
		c.h.Warn("mkdir: cannot create directory '%s': %v", dir, err)
		c.h.Exit(1)
	}
	data, err := os.ReadFile(pemFile)
	if err != nil {
		c.h.Warn("awk: cannot open \"%s\" (No such file or directory)", pemFile)
		c.h.Exit(2)
	}
	// awk: each line from a BEGIN line on goes to the file of that
	// certificate, numbered from 1.
	files := map[int]*strings.Builder{}
	k := 0
	for _, line := range sys.Lines(string(data)) {
		if strings.Contains(line, "-----BEGIN CERTIFICATE-----") {
			k++
			files[k] = &strings.Builder{}
		}
		if k > 0 {
			files[k].WriteString(line + "\n")
		}
	}
	var certs []string
	for i, b := range files {
		p := filepath.Join(dir, strconv.Itoa(i)+".pem")
		if err := os.WriteFile(p, []byte(b.String()), 0o644); err != nil {
			c.h.Warn("%s: %v", p, err)
			c.h.Exit(2)
		}
		certs = append(certs, p)
	}
	// The order "$dir"/*.pem expands in.
	sort.Strings(certs)
	for _, cert := range certs {
		r := c.openssl("x509", "-in", cert, "-noout", "-subject", "-issuer", "-enddate")
		for _, line := range sys.Lines(string(r.Stdout)) {
			io.WriteString(c.h.Stderr, "  "+line+"\n")
		}
		if !r.OK() {
			c.h.Exit(r.Code)
		}
		if !c.openssl("x509", "-in", cert, "-noout", "-checkend", warnSeconds).OK() {
			c.h.Warn("  WARNING: this certificate expires within 30 days")
		} else if strings.Contains(string(c.quietSSL("x509", "-in", cert, "-noout", "-ext", "basicConstraints").Stdout), "CA:TRUE") &&
			!c.openssl("x509", "-in", cert, "-noout", "-checkend", caWarnSeconds).OK() {
			c.h.Warn("  WARNING: this CA expires within 210 days; it can no longer issue 180-day certificates, so replace it")
		}
	}
}

// fetchCA is fetch_ca: the CA's certificate, read under the host token (or
// whatever BAO_TOKEN the caller exported), into ca.pem in the work
// directory, and checked as a strict self-signed CA.
func (c *ca) fetchCA() string {
	cert, ok := c.out("", nil, "read", "-field=certificate", pki+"/cert/ca")
	if !ok {
		c.h.Die("could not read the capture CA from %s/cert/ca; run '%s init' first", pki, script)
	}
	p := c.write("ca.pem", cert+"\n")
	if !c.openssl("verify", "-x509_strict", "-CAfile", p, p).OK() {
		c.h.Die("the capture CA in %s fails strict verification", pki)
	}
	return p
}

// verifyLeaf is verify_leaf: check a leaf the CA issued: strict
// verification for the purpose given, and the extended key usage the
// purpose names, which Python's TLS checks.
func (c *ca) verifyLeaf(purpose, cert string) {
	usage := "TLS Web Server Authentication"
	if purpose == "sslclient" {
		usage = "TLS Web Client Authentication"
	}
	if !c.openssl("verify", "-x509_strict", "-purpose", purpose, "-CAfile", filepath.Join(c.work, "ca.pem"), cert).OK() {
		c.h.Die("the certificate OpenBao returned fails strict verification against the capture CA")
	}
	if !strings.Contains(string(c.quietSSL("x509", "-in", cert, "-noout", "-ext", "extendedKeyUsage").Stdout), usage) {
		c.h.Die("the certificate OpenBao returned lacks the extended key usage '%s'", usage)
	}
}

func (c *ca) requireUnsealed() {
	if !c.n.BaoIsUnsealed() {
		c.h.Die("OpenBao is sealed; run provision-platform.sh first")
	}
}

// --- init --------------------------------------------------------------------

func (c *ca) init(args []string) {
	h := c.h
	if len(args) != 0 {
		h.Die("init takes no arguments")
	}
	h.Warn("=== import capture CA: init (%s) ===", c.n.Name)
	if c.stdinIsTerminal() {
		h.Warn("  Paste this node's root token from 1Password. It is not echoed here.")
	}
	h.Env.Set("BAO_TOKEN", c.readToken("root token"))
	c.requireUnsealed()

	if c.bao("", nil, nil, nil, "read", "sys/mounts/"+pki).OK() {
		h.Warn("  PKI mount %s already enabled", pki)
	} else {
		if !c.loud("secrets", "enable", "-path="+pki, "pki") {
			h.Die("could not enable the PKI mount %s", pki)
		}
		h.Warn("  PKI mount %s enabled", pki)
	}
	if !c.loud("secrets", "tune", "-max-lease-ttl="+caTTL, pki) {
		h.Die("could not raise %s's max-lease-ttl to %s", pki, caTTL)
	}

	// Generated only where there is none, since a second root would orphan
	// every certificate the first one signed. OpenBao answers a mount without
	// a CA with "no default issuer"; anything else is a failure to stop on.
	var both bytes.Buffer
	r := c.bao("", nil, &both, &both, "read", "-field=certificate", pki+"/cert/ca")
	output := sys.TrimNewlines(both.String())
	switch {
	case r.OK():
		h.Warn("  CA already exists; keeping it")
	case strings.Contains(output, "no default issuer"):
		// Its output is kept for a failure: on success OpenBao adds a warning
		// about AIA URLs, which nothing here publishes.
		both.Reset()
		r = c.bao("", nil, &both, &both, "write", pki+"/root/generate/internal", "common_name="+caCommonName,
			"key_type=ec", "key_bits=256", "ttl="+caTTL, "issuer_name=capture-ca")
		if !r.OK() {
			h.Die("could not generate the capture CA in %s: %s", pki, sys.TrimNewlines(both.String()))
		}
		h.Warn("  CA generated inside OpenBao")
	default:
		h.Die("could not read %s/cert/ca: %s", pki, output)
	}

	// A leaf that would outlive the CA is refused rather than cut short.
	// patch, because a write to an issuer resets every field it does not name.
	if !c.loud("patch", pki+"/issuer/default", "leaf_not_after_behavior=err") {
		h.Die("could not set leaf_not_after_behavior on %s's issuer", pki)
	}

	// The service's certificate: server auth only, its fixed common name and
	// the appliance's IP addresses.
	if !c.loud("write", pki+"/roles/server", "key_type=ec", "key_bits=256", "ttl="+leafTTL, "max_ttl="+leafTTL,
		"allowed_domains="+serverCommonName, "allow_bare_domains=true", "allow_subdomains=false",
		"allow_glob_domains=false", "allow_localhost=false", "allow_ip_sans=true",
		"server_flag=true", "client_flag=false", "key_usage=DigitalSignature") {
		h.Die("could not write the server role")
	}

	// A box's certificate: client auth only, a capture-* common name taken
	// from the request rather than the CSR, and no names from the CSR at all.
	if !c.loud("write", pki+"/roles/client", "key_type=ec", "key_bits=256", "ttl="+leafTTL, "max_ttl="+leafTTL,
		"allowed_domains=capture-*", "allow_glob_domains=true", "allow_bare_domains=true",
		"allow_subdomains=false", "allow_localhost=false", "allow_ip_sans=false", "enforce_hostnames=false",
		"use_csr_common_name=false", "use_csr_sans=false",
		"server_flag=false", "client_flag=true", "key_usage=DigitalSignature") {
		h.Die("could not write the client role")
	}

	c.n.WriteImportCAIssuerPolicy()
	c.n.WriteHostPolicy()
	h.Warn("  roles, %s policy and filone-host read lines written", node.ImportCAIssuer)

	created, ok := c.out("", nil, "token", "create", "-policy="+node.ImportCAIssuer, "-orphan",
		"-period="+issuerPeriod, "-display-name=import-ca-issuer", "-format=json")
	if !ok {
		h.Die("could not mint the issuer token")
	}
	token, ok := authField(created, "client_token")
	if !ok {
		h.Die("the token response carries no client_token")
	}
	accessor, ok := authField(created, "accessor")
	if !ok {
		h.Die("the token response carries no accessor")
	}
	// Printed as soon as it is the only one, so a failure below cannot lose
	// it.
	c.revokeOtherIssuerTokens(accessor)
	h.Warn("")
	h.Warn("Issuer token (accessor %s). Store it in 1Password now; it is not shown again:", accessor)
	io.WriteString(h.Stdout, token+"\n")
	h.Warn("")

	ca := c.fetchCA()
	h.Warn("  capture CA:")
	c.summarise(ca)
	c.n.MarkOpenbaoWritten()
	h.Env.Unset("BAO_TOKEN")
	c.toStderr().RequestOpenbaoSnapshot()
}

// authField is $(... | python3 -c 'print(json.load(sys.stdin)["auth"][<field>])'):
// the field of the token response, a string. False where Python failed.
func authField(response, field string) (string, bool) {
	var doc struct {
		Auth map[string]any `json:"auth"`
	}
	if json.Unmarshal([]byte(response), &doc) != nil || doc.Auth == nil {
		return "", false
	}
	v, ok := doc.Auth[field].(string)
	return v, ok
}

// revokeOtherIssuerTokens is revoke_other_issuer_tokens: revoke every issuer
// token but the one just minted, so a re-run of init replaces the token
// rather than adding one. By accessor, so no other token's value is ever
// read.
func (c *ca) revokeOtherIssuerTokens(keep string) {
	listed, ok := c.out("", nil, "list", "-format=json", "auth/token/accessors")
	var accessors []string
	if ok {
		accessors, ok = jsonStrings(listed)
	}
	if !ok {
		c.h.Die("could not list token accessors")
	}
	for _, accessor := range accessors {
		if accessor == "" || accessor == keep {
			continue
		}
		r := c.bao("", nil, nil, nil, "token", "lookup", "-accessor", "-format=json", accessor)
		if !r.OK() {
			continue
		}
		policies, ok := tokenPolicies(r.Stdout)
		if !ok {
			continue
		}
		if !strings.Contains(" "+policies+" ", " "+node.ImportCAIssuer+" ") {
			continue
		}
		if !c.loud("token", "revoke", "-accessor", accessor) {
			c.h.Die("could not revoke the earlier issuer token %s", accessor)
		}
		c.h.Warn("  earlier issuer token %s revoked", accessor)
	}
}

// jsonStrings is python3 -c 'print("\n".join(json.load(sys.stdin)))' as the
// loop read it: the strings of a JSON list, or the keys of an object, split
// into lines.
func jsonStrings(text string) ([]string, bool) {
	dec := json.NewDecoder(strings.NewReader(text))
	t, err := dec.Token()
	if err != nil {
		return nil, false
	}
	d, _ := t.(json.Delim)
	if d != '[' && d != '{' {
		return nil, false
	}
	var items []string
	for dec.More() {
		if d == '{' {
			k, err := dec.Token()
			if err != nil {
				return nil, false
			}
			items = append(items, k.(string))
			var skip json.RawMessage
			if dec.Decode(&skip) != nil {
				return nil, false
			}
			continue
		}
		var s any
		if dec.Decode(&s) != nil {
			return nil, false
		}
		str, ok := s.(string)
		if !ok {
			return nil, false
		}
		items = append(items, str)
	}
	if _, err := dec.Token(); err != nil {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return sys.Lines(strings.Join(items, "\n") + "\n"), true
}

// tokenPolicies is the token lookup's data.policies joined by spaces, as
// python3 printed them. False where Python failed.
func tokenPolicies(data []byte) (string, bool) {
	var doc struct {
		Data map[string]any `json:"data"`
	}
	if json.Unmarshal(data, &doc) != nil || doc.Data == nil {
		return "", false
	}
	raw := doc.Data["policies"]
	if raw == nil {
		return "", true
	}
	list, ok := raw.([]any)
	if !ok {
		return "", false
	}
	var out []string
	for _, p := range list {
		s, ok := p.(string)
		if !ok {
			return "", false
		}
		out = append(out, s)
	}
	return strings.Join(out, " "), true
}

// --- sign --------------------------------------------------------------------

var captureName = regexp.MustCompile(`^capture-[A-Za-z0-9-]+$`)

func (c *ca) sign(args []string) {
	h := c.h
	name, csrFile := "", ""
	if len(args) > 0 {
		name = args[0]
	}
	if len(args) > 1 {
		csrFile = args[1]
	}
	if name == "" || len(args) > 2 {
		h.Die("usage: %s sign <name> [csr-file]", script)
	}
	// Before the list lookup, so a name holding a comma cannot match two
	// entries.
	if !captureName.MatchString(name) {
		h.Die("%s does not match capture-[A-Za-z0-9-]+, the names the client role signs", name)
	}
	allowed := c.n.Getenv("IMPORT_SERVICE_ALLOWED_CLIENTS")
	if !strings.Contains(","+allowed+",", ","+name+",") {
		h.Die("%s is not in IMPORT_SERVICE_ALLOWED_CLIENTS (%s);\n       add it to node.env first, since the service refuses any other name",
			name, c.n.Env.Default("IMPORT_SERVICE_ALLOWED_CLIENTS", "empty"))
	}
	if csrFile != "" && !h.Files.Exists(csrFile) {
		h.Die("cannot read %s", csrFile)
	}

	issuer := c.readToken("issuer token")
	csr := ""
	if csrFile != "" {
		data, err := h.Files.Read(csrFile)
		if err != nil {
			h.Warn("cat: %s: %v", csrFile, err)
			h.Exit(1)
		}
		csr = sys.TrimNewlines(strings.ReplaceAll(string(data), "\x00", ""))
	} else {
		if c.stdinIsTerminal() {
			h.Warn("  Paste the CSR, then Ctrl-D.")
		}
		data, _ := io.ReadAll(h.Stdin)
		csr = sys.TrimNewlines(strings.ReplaceAll(string(data), "\x00", ""))
	}
	if !h.Exec(sys.Cmd{Argv: []string{"openssl", "req", "-noout", "-verify"}, Stdin: []byte(csr + "\n")}).OK() {
		h.Die("that is not a CSR openssl can verify")
	}
	c.requireUnsealed()

	// The CA under the host token: the issuer token can sign and nothing
	// else.
	c.fetchCA()

	// The name goes in the request: the role ignores the CSR's subject and
	// names.
	response, ok := c.out(issuer, []byte(csr+"\n"), "write", "-format=json", pki+"/sign/client",
		"common_name="+name, "ttl="+leafTTL, "csr=-")
	if !ok {
		h.Die("OpenBao refused to sign the CSR for %s", name)
	}
	cert, ok := c.jsonDataField(response, "certificate")
	if !ok {
		h.Die("OpenBao's answer carries no certificate")
	}
	box := c.write("box.pem", sys.TrimNewlines(cert)+"\n")
	c.verifyLeaf("sslclient", box)
	subject := c.openssl("x509", "-in", box, "-noout", "-subject", "-nameopt", "multiline")
	if multilineCN(string(subject.Stdout)) != name {
		h.Die("the certificate OpenBao returned does not name %s", name)
	}

	// Each use keeps the token alive for another period.
	if !c.bao(issuer, nil, nil, nil, "token", "renew").OK() {
		h.Warn("  WARNING: could not renew the issuer token")
	}

	c.n.MarkOpenbaoWritten()
	c.toStderr().RequestOpenbaoSnapshot()
	h.Warn("  certificate for %s:", name)
	c.summarise(box)
	data, _ := os.ReadFile(box)
	h.Stdout.Write(data)
}

var multilineCommonName = regexp.MustCompile(`^ *commonName *= *`)

// multilineCN is $(... | sed -n 's/^ *commonName *= *//p').
func multilineCN(text string) string {
	var out []string
	for _, line := range sys.Lines(text) {
		if loc := multilineCommonName.FindStringIndex(line); loc != nil {
			out = append(out, line[loc[1]:])
		}
	}
	return sys.TrimNewlines(strings.Join(out, "\n") + "\n")
}

// --- server ------------------------------------------------------------------

func (c *ca) server(args []string) {
	h := c.h
	ip := ""
	for len(args) > 0 {
		switch args[0] {
		case "--ip":
			if len(args) < 2 {
				h.Die("--ip needs an address")
			}
			ip = args[1]
			args = args[2:]
		default:
			h.Die("usage: %s server --ip <address>", script)
		}
	}
	if ip == "" {
		h.Die("usage: %s server --ip <address>", script)
	}
	if !isIPAddress(ip) {
		h.Die("%s is not an IP address", ip)
	}

	if c.stdinIsTerminal() {
		h.Warn("  Paste this node's root token from 1Password. It is not echoed here.")
	}
	h.Env.Set("BAO_TOKEN", c.readToken("root token"))
	c.requireUnsealed()
	c.fetchCA()

	response, ok := c.out("", nil, "write", "-format=json", pki+"/issue/server", "common_name="+serverCommonName,
		"ip_sans="+ip, "ttl="+leafTTL)
	if !ok {
		h.Die("OpenBao refused to issue the server certificate")
	}
	cert, ok := c.jsonDataField(response, "certificate")
	if !ok {
		h.Die("no certificate in the answer")
	}
	issuingCA, ok := c.jsonDataField(response, "issuing_ca")
	if !ok {
		h.Die("no issuing_ca in the answer")
	}
	key, ok := c.jsonDataField(response, "private_key")
	if !ok {
		h.Die("no private_key in the answer")
	}
	cert, issuingCA, key = sys.TrimNewlines(cert), sys.TrimNewlines(issuingCA), sys.TrimNewlines(key)

	server := c.write("server.pem", cert+"\n")
	c.verifyLeaf("sslserver", server)
	// By the output rather than the exit code, which older openssl leaves 0
	// on a mismatch.
	if !strings.Contains(string(c.quietSSL("x509", "-in", server, "-noout", "-checkip", ip).Stdout), "does match") {
		h.Die("the server certificate does not carry %s", ip)
	}

	// The certificate with its chain, as the service reads it.
	c.toStderr().BaoWriteFields(servicePath, "tls_cert", cert+"\n"+issuingCA, "tls_key", key)
	h.Env.Unset("BAO_TOKEN")
	c.toStderr().RequestOpenbaoSnapshot()

	h.Warn("  server certificate:")
	c.summarise(server)
	h.Warn("Next: scripts/host/deploy-import.sh renders it and recreates the service.")
}

// isIPAddress is Python's ipaddress.ip_address on a string: an IPv4 address
// in dotted decimal with no leading zeros, or an IPv6 address, with a scope
// as Python 3.9 takes one.
func isIPAddress(s string) bool {
	_, err := netip.ParseAddr(s)
	return err == nil
}

// --- trust -------------------------------------------------------------------

func (c *ca) trust(args []string) {
	h := c.h
	withOld := false
	arg := ""
	if len(args) > 0 {
		arg = args[0]
	}
	switch arg {
	case "":
	case "--with-old":
		withOld = true
	default:
		h.Die("usage: %s trust [--with-old]", script)
	}
	c.requireUnsealed()
	caPEM := c.fetchCA()
	caData, _ := os.ReadFile(caPEM)
	clientCA := c.write("client-ca.pem", string(caData))

	if withOld {
		old := c.n.BaoGet(oldCAPath, "ca_cert")
		oldPEM := c.write("old-ca.pem", old+"\n")
		a := c.openssl("x509", "-in", oldPEM, "-noout", "-fingerprint", "-sha256")
		b := c.openssl("x509", "-in", caPEM, "-noout", "-fingerprint", "-sha256")
		if bytes.Equal(a.Stdout, b.Stdout) {
			h.Die("%s/%s#ca_cert is this CA already", node.BaoMount, oldCAPath)
		}
		// The boxes already hold certificates under it, so a CA that fails
		// the strict check is still trusted; the warning says to replace it
		// soon.
		if !c.quietSSL("verify", "-x509_strict", "-CAfile", oldPEM, oldPEM).OK() {
			h.Warn("  WARNING: the old CA fails strict verification")
		}
		clientCA = c.write("client-ca.pem", string(caData)+old+"\n")

		// Boxes reinstalled during the switch verify the service, strictly,
		// against both CAs while it still presents its current certificate,
		// so that certificate must pass that check before any box is
		// reinstalled.
		r := c.bao("", nil, nil, nil, "kv", "get", "-mount="+node.BaoMount, "-field=tls_cert", servicePath)
		if live := r.Out(); r.OK() && live != "" {
			live := c.write("live-server.pem", firstCertBlock(live+"\n"))
			if !c.quietSSL("verify", "-x509_strict", "-purpose", "sslserver", "-CAfile", clientCA, live).OK() {
				h.Warn("  WARNING: the service's current certificate fails strict verification against these CAs; a reinstalled box on Python 3.13 will refuse it, so reissue it under the old CA before reinstalling any box")
			}
		}
	}

	data, _ := os.ReadFile(clientCA)
	c.toStderr().BaoReplaceFields(servicePath, "client_ca", sys.TrimNewlines(string(data)))
	c.toStderr().RequestOpenbaoSnapshot()
	h.Warn("  client_ca now trusts:")
	c.summarise(clientCA)
	h.Warn("Next: scripts/host/deploy-import.sh renders it and recreates the service.")
}

// firstCertBlock is awk '/-----BEGIN CERTIFICATE-----/ { n++ } n == 1': the
// lines from the first certificate's BEGIN up to the next BEGIN.
func firstCertBlock(text string) string {
	var b strings.Builder
	k := 0
	for _, line := range sys.Lines(text) {
		if strings.Contains(line, "-----BEGIN CERTIFICATE-----") {
			k++
		}
		if k == 1 {
			b.WriteString(line + "\n")
		}
	}
	return b.String()
}
