package node

// The port of lib/openbao.sh: the node's own OpenBao, starting it, running its
// CLI, the tokens it holds, the secrets it stores and the snapshots taken of
// it. bao, bao_in, bao_get, bao_has, bao_path_exists and is_mount_root are in
// node.go.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// baoExec runs the bao CLI in a container under token, with stdout and
// stderr going where the caller says: nil captures, which is what a bash
// redirect to /dev/null or a $(...) did, and n.Stdout or n.Stderr pass the
// output through, as a bare command line did.
func (n *Node) baoExec(container, token string, stdin []byte, stdout, stderr io.Writer, args ...string) sys.Result {
	argv := append([]string{"docker", "exec", "-i", "-e", "BAO_ADDR=http://127.0.0.1:8200", "-e", "BAO_TOKEN", container, "bao"}, args...)
	return n.Exec(sys.Cmd{Argv: argv, Env: n.Env.With("BAO_TOKEN=" + token), Stdin: stdin, Stdout: stdout, Stderr: stderr})
}

// baoLoud is `bao args >/dev/null`: the node's OpenBao under the caller's
// token, its stderr passed through.
func (n *Node) baoLoud(stdin []byte, args ...string) sys.Result {
	return n.baoExec(BaoContainer, n.BaoToken(), stdin, nil, n.Stderr, args...)
}

// baoQuiet is `bao args >/dev/null 2>&1`.
func (n *Node) baoQuiet(args ...string) bool {
	return n.baoExec(BaoContainer, n.BaoToken(), nil, nil, nil, args...).OK()
}

// baoStatus is `docker exec -i -e BAO_ADDR=... <container> bao status
// >/dev/null 2>&1`, which needs no token: 0 unsealed, 2 sealed, 1
// unreachable.
func (n *Node) baoStatus(container string) int {
	return n.Exec(sys.Cmd{Argv: []string{"docker", "exec", "-i", "-e", "BAO_ADDR=http://127.0.0.1:8200", container, "bao", "status"}}).Code
}

// --- Running OpenBao -------------------------------------------------------

// WriteOpenbaoEnv is write_openbao_env: put the seal token where compose can
// interpolate it, and make sure the file holding the rest exists. Compose
// refuses to start when a named --env-file is missing, and on a first run the
// rest cannot exist yet: it is read out of the OpenBao this token is about to
// unseal.
func (n *Node) WriteOpenbaoEnv() {
	if !n.readable(SealTokenFile) {
		n.Die("no seal token at %s; run provision-platform.sh", SealTokenFile)
	}
	seal, err := n.Files.ReadString(SealTokenFile)
	if err != nil {
		n.Warn("cat: %s: %s", SealTokenFile, errText(err))
	}
	// WriteSecretFile reports "unchanged" as false, which is not a failure,
	// and dies on an actual write failure.
	n.WriteSecretFile(SecretsDir+"/openbao.env", "SEAL_TOKEN="+seal+"\n")

	platformEnv := SecretsDir + "/platform.env"
	if !n.Files.IsFile(platformEnv) {
		if err := n.Files.WriteAtomic(platformEnv, nil, 0o400); err != nil {
			n.Warn("install: cannot create regular file '%s': %s", platformEnv, errText(err))
			n.Exit(1)
		}
	}
}

var (
	sealStanza = regexp.MustCompile(`^seal[ \t\n\v\f\r]+"`)
	quoted     = regexp.MustCompile(`"[^"]*"`)
)

// CentralSealAddr is central_seal_addr: where the central OpenBao is, read
// from the seal stanza in the node's bao.hcl. That stanza is the only
// statement of the address, so nothing here keeps a second copy that can
// disagree with the one OpenBao actually seals against.
//
// Scoped to the stanza rather than to the whole file. `address` appears in the
// listener block too, and that block comes first, so the first match in the
// file is this node's own loopback.
func (n *Node) CentralSealAddr() string {
	config := n.NodeDir + "/platform/config/openbao/bao.hcl"
	data, err := n.Files.Read(config)
	value := ""
	if err != nil {
		n.Warn("awk: cannot open \"%s\" (%s)", config, errText(err))
	} else {
		inside := false
		for _, line := range sys.Lines(string(data)) {
			if sealStanza.MatchString(line) {
				inside = true
				continue
			}
			if inside && strings.HasPrefix(line, "}") {
				inside = false
			}
			if inside && firstAwkField(line) == "address" {
				if m := quoted.FindString(line); m != "" {
					value = sys.TrimNewlines(m[1 : len(m)-1])
					break
				}
			}
		}
	}
	if value == "" {
		n.Die("no address in the seal stanza of %s", config)
	}
	return value
}

// firstAwkField is awk's $1 under the default FS: the first run of characters
// that are not blanks.
func firstAwkField(line string) string {
	f := strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == '\t' })
	if len(f) == 0 {
		return ""
	}
	return f[0]
}

// UnwrapAtCentral is unwrap_at_central: exchange a wrapping token minted at
// central for what it wraps, and return the response body. reissueFlag is the
// mint flag that replaces the credential, which the failure messages tell the
// operator to ask for. On a 200 the body holds the credential, so callers keep
// it and never print it.
func (n *Node) UnwrapAtCentral(wrappingToken, reissueFlag string) string {
	// bash ran this in a command substitution, where die ends only the
	// subshell and errexit is off, so a missing address was reported and the
	// exchange went on against an empty one, which curl refuses.
	var central string
	sys.Catch(func() { central = n.CentralSealAddr() })

	// curl puts --header values in its own argv, where anything on the host
	// that can read /proc can take the token while the request is in flight,
	// so the header goes in on stdin. The exit code is kept because it is what
	// says whether the request ever left.
	r := n.Exec(sys.Cmd{
		Argv: []string{"curl", "-sS", "--max-time", "30", "-w", `\n%{http_code}`, "--header", "@-",
			"--request", "POST", central + "/v1/sys/wrapping/unwrap"},
		Stdin:  []byte("X-Vault-Token: " + wrappingToken + "\n"),
		Stderr: n.Stderr,
	})
	switch r.Code {
	case 0:
	case 6, 7:
		n.Die(`could not reach the central OpenBao at %s (curl %d).
       Nothing left this node, so the wrapping token is unspent: fix the route to
       central and re-run with the same token.`, central, r.Code)
	default:
		n.Die(`the exchange with %s broke off mid-flight (curl %d), so
       whether central spent the wrapping token is unknown, and so is whether the
       credential it unwrapped went anywhere. Do not paste this token again: if it
       was spent, the next attempt is refused and that refusal says nothing about
       who spent it. Re-mint at central with MINT_ARGS=%s, which
       replaces the credential, and claim the token that comes back.`, central, r.Code, reissueFlag)
	}

	status, body := splitStatus(sys.TrimNewlines(string(r.Stdout)))
	switch status {
	case "200":
	case "400", "403", "404":
		n.Die(`central refused the wrapping token (HTTP %s): %s
       A wrapping token can be spent once and expires 24 hours after it is minted,
       so this is a token that has already been exchanged or one that has run out.
       An earlier run of this script that broke off mid-flight spends it the same
       way; failing that, somebody who could read the channel it was delivered on
       spent it. Either way this is not a retry: re-mint at central with
       MINT_ARGS=%s, which replaces the credential that was taken.`, status, body, reissueFlag)
	default:
		n.Die("the exchange with %s failed with HTTP %s: %s", central, status, body)
	}
	return body
}

// splitStatus is `tail -1` and `sed '$d'` of curl's response with the status
// line -w appended: the last line, and the lines before it.
func splitStatus(response string) (status, body string) {
	if response == "" {
		return "", ""
	}
	lines := strings.Split(response, "\n")
	return lines[len(lines)-1], sys.TrimNewlines(strings.Join(lines[:len(lines)-1], "\n"))
}

// BaoIsUnsealed is bao_is_unsealed. `bao status` exits 0 unsealed, 2 sealed,
// 1 unreachable, and needs no token. It gets no stdin, so it cannot swallow a
// token or CSR the caller has yet to read.
func (n *Node) BaoIsUnsealed() bool { return n.baoStatus(BaoContainer) == 0 }

// ClaimSealToken is claim_seal_token: ask the operator for the wrapping token
// central minted for this node's seal token, exchange it, and store the seal
// token 0400 root. The caller says where the wrapping token comes from before
// calling this.
//
// Central mints the seal token wrapped, so an operator carries a single-use
// wrapping token here and the seal token itself stays inside the central
// OpenBao until this node claims it. Nothing but this exchange ever sees the
// credential, and because the exchange can happen once, a token central
// refuses is one that has already been spent, whether by somebody else or by
// a run that broke off before it stored anything.
func (n *Node) ClaimSealToken() {
	wrappingToken, ok := n.ReadSecret("unseal-token wrapping token: ")
	if !ok {
		n.Exit(1)
	}
	n.Say("")
	if wrappingToken == "" {
		n.Die("no wrapping token given")
	}

	// On success this holds the seal token, so it is never printed.
	body := n.UnwrapAtCentral(wrappingToken, "--reissue-unseal-token")

	// Assert the one path the credential comes back on rather than searching
	// for it. A response shaped any other way is worth stopping on: the
	// alternative is storing an empty file and finding out at the unseal.
	sealToken, ok := n.pyTokenAt(body, "the unwrapped response carries no auth.client_token", "auth", "client_token")
	if !ok {
		n.Die("central returned something other than a wrapped token; nothing was stored")
	}

	if err := n.Files.WriteAtomic(SealTokenFile, []byte(sealToken+"\n"), 0o400); err != nil {
		n.Warn("install: cannot create regular file '%s': %s", SealTokenFile, errText(err))
		n.Exit(1)
	}
	n.Say("  stored in %s", SealTokenFile)
}

// pyTokenAt is the Python both token reads ran: the token at keys[0] (and,
// for claim_seal_token, keys[1] under it, an absent or empty object read as
// {}), printed, or the message on stderr and a failure when it is missing or
// empty.
func (n *Node) pyTokenAt(body, missing string, keys ...string) (string, bool) {
	v, ok := pyLoad([]byte(body))
	if !ok {
		return "", false
	}
	for i, k := range keys {
		obj, isObj := v.(map[string]any)
		if !isObj {
			return "", false
		}
		v = obj[k]
		if i < len(keys)-1 && pyFalsy(v) {
			v = map[string]any{}
		}
	}
	if pyFalsy(v) {
		n.Warn("%s", missing)
		return "", false
	}
	s, ok := pyStr(v)
	if !ok {
		return "", false
	}
	return sys.TrimNewlines(s), true
}

// pyFalsy is Python's `not value` for a decoded JSON value.
func pyFalsy(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return x == ""
	case bool:
		return !x
	case map[string]any:
		return len(x) == 0
	case []any:
		return len(x) == 0
	case interface{ String() string }:
		f, err := strconv.ParseFloat(x.String(), 64)
		return err == nil && f == 0
	}
	return false
}

// ReadSecret is `read -rsp <prompt> var`: a line from stdin, with the prompt
// on stderr and echo off only when stdin is a terminal, and leading and
// trailing blanks trimmed as read does. ok is false at the end of input
// before a newline, where read fails and errexit ends the script.
func (n *Node) ReadSecret(prompt string) (string, bool) {
	if f, isFile := n.Stdin.(*os.File); isFile && isTerminal(f.Fd()) {
		fmt.Fprint(n.Stderr, prompt)
		defer noEcho(f.Fd())()
	}
	var line []byte
	buf := make([]byte, 1)
	for {
		k, err := n.Stdin.Read(buf)
		if k == 1 {
			if buf[0] == '\n' {
				return strings.Trim(string(line), " \t\n"), true
			}
			if buf[0] != 0 {
				line = append(line, buf[0])
			}
			continue
		}
		if err != nil {
			return strings.Trim(string(line), " \t\n"), false
		}
	}
}

func termios(fd uintptr, req uintptr, t *syscall.Termios) bool {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, req, uintptr(unsafe.Pointer(t)))
	return errno == 0
}

func isTerminal(fd uintptr) bool {
	var t syscall.Termios
	return termios(fd, syscall.TCGETS, &t)
}

// noEcho turns off a terminal's echo, as read -s does, and returns what turns
// it back on. A SIGINT, SIGTERM or SIGHUP while it is off turns it back on
// first, as read -s does, and is then raised again, so it ends the process,
// or reaches the command's own handler when it has one.
func noEcho(fd uintptr) func() {
	var old syscall.Termios
	if !termios(fd, syscall.TCGETS, &old) {
		return func() {}
	}
	t := old
	t.Lflag &^= syscall.ECHO
	signals := make(chan os.Signal, 1)
	done := make(chan struct{})
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	termios(fd, syscall.TCSETS, &t)
	go func() {
		select {
		case sig := <-signals:
			termios(fd, syscall.TCSETS, &old)
			signal.Stop(signals)
			_ = syscall.Kill(os.Getpid(), sig.(syscall.Signal))
		case <-done:
		}
	}()
	return func() {
		signal.Stop(signals)
		close(done)
		termios(fd, syscall.TCSETS, &old)
	}
}

// StartOpenbao is start_openbao: start the OpenBao container with the seal
// token on disk, and wait until it answers.
func (n *Node) StartOpenbao() {
	n.WriteOpenbaoEnv()
	n.StreamOK(n.ComposePlatform("up", "-d", "openbao")...)
	n.WaitForBao(BaoContainer)
}

// WaitForBao is wait_for_bao: wait up to a minute for the OpenBao in a
// container to answer. An uninitialised OpenBao reports sealed, so this waits
// for it to answer at all rather than for it to be unsealed. One that never
// answers is left for BaoIsInitialised to report.
func (n *Node) WaitForBao(container string) {
	for i := 0; i < 30; i++ {
		status := n.baoStatus(container)
		if status == 0 || status == 2 {
			break
		}
		n.Sleep(2 * time.Second)
	}
}

// BaoIsInitialised is bao_is_initialised: whether the OpenBao in a container,
// the node's own when container is empty, has been initialised. Dies when it
// cannot tell, because both answers lead somewhere irreversible: one to an
// init, the other past it.
func (n *Node) BaoIsInitialised(container string) bool {
	if container == "" {
		container = BaoContainer
	}
	// `bao status` exits 2 on a sealed server, which an uninitialised one is,
	// so its status is ignored and only its output parsed.
	r := n.Exec(sys.Cmd{Argv: []string{"docker", "exec", "-i", "-e", "BAO_ADDR=http://127.0.0.1:8200", container, "bao", "status", "-format=json"}})
	initialised := "unknown"
	if v, ok := pyLoad([]byte(sys.TrimNewlines(string(r.Stdout)))); ok {
		if obj, isObj := v.(map[string]any); isObj {
			if field, has := obj["initialized"]; has {
				if s, ok := pyStr(field); ok {
					initialised = sys.TrimNewlines(s)
				}
			}
		}
	}
	switch initialised {
	case "True":
		return true
	case "False":
		return false
	}
	n.Die("cannot tell whether OpenBao is initialised; check 'docker logs %s'", container)
	return false
}

// --- Tokens ----------------------------------------------------------------

// RenewBaoToken is renew_bao_token: renew the node's local host token. It is
// periodic, which means it renews forever but only for as long as something
// calls renew, and nothing on the node holds it long enough to: every use is a
// one-shot `docker exec ... bao` that exits when the command does, leaving no
// client behind to keep a lease alive. The seal token works the other way,
// and the local OpenBao renews that one itself through the lifetime watcher on
// its transit seal.
//
// So this runs on every reconcile pass, including a pass with nothing to
// deploy. Let the period lapse and the next deploy stops at its first secret
// read.
func (n *Node) RenewBaoToken() {
	if !n.baoLoud(nil, "token", "renew").OK() {
		n.Die("could not renew the local OpenBao host token")
	}
}

// RenewIngotRegionkeyToken is renew_ingot_regionkey_token: renew the token
// Ingot holds for the region wrap key. Periodic like the deploy token, and
// renewed on the same schedule and for the same reason: Ingot's own lifetime
// watcher is not shipped yet, so nothing inside the running process keeps its
// lease alive.
//
// The read runs under the host token, which is allowed to read the secret,
// and the renewal under the region token it read.
func (n *Node) RenewIngotRegionkeyToken() {
	if !n.BaoHas("ingot", "regionkey_token") {
		n.Die(`OpenBao has no token for the region wrap key. Run
       scripts/host/provision-regionkey.sh; without it Ingot cannot encrypt or
       decrypt any object.`)
	}
	token := n.BaoGet("ingot", "regionkey_token")
	if !n.baoExec(BaoContainer, token, nil, nil, n.Stderr, "token", "renew").OK() {
		n.Die(`could not renew Ingot's region-key token. If it has already lapsed,
       scripts/host/provision-regionkey.sh mints a replacement.`)
	}
}

// writePolicy is `bao policy write <name> - <<POLICY >/dev/null` under errexit.
func (n *Node) writePolicy(name, policy string) {
	if r := n.baoLoud([]byte(policy), "policy", "write", name, "-"); !r.OK() {
		n.Exit(r.Code)
	}
}

// WriteHostPolicy is write_host_policy: the filone-host policy, what the
// node's automation does and nothing else. Deploys read and write the node's
// own secrets, keygen and the provisioning scripts add to them, and the
// snapshot job reads raft snapshots to push off the host. It cannot delete a
// secret, restore a snapshot, or touch a policy, a mount or the transit
// engine, so everything that changes OpenBao itself still needs the root
// token. A host job that needs more extends this policy rather than getting a
// token of its own.
//
// The one exception is root generation. OpenBao 2.6 serves generate-root only
// to an authenticated caller, and a node that has lost its root token has no
// other token to start it with. The attempt still needs the recovery key,
// which is never on the node, so this token alone yields nothing.
//
// The import service's capture CA is readable and its issued certificates
// listable, so an expiry exporter can report when the CA and every box and
// server certificate run out. Nothing here signs or issues: a box certificate
// takes the separate issuer token, and the server's the root token.
//
// Written by ProvisionHostToken, and by import-ca.sh init so a node gains the
// capture CA lines without a new host token. A policy change applies to
// tokens already minted under it.
func (n *Node) WriteHostPolicy() {
	n.writePolicy("filone-host", `path "`+BaoMount+`/data/*" {
  capabilities = ["create", "read", "update", "patch"]
}
path "`+BaoMount+`/metadata/*" {
  capabilities = ["read", "list"]
}
path "sys/storage/raft/snapshot" {
  capabilities = ["read"]
}
path "sys/generate-root-token/attempt" {
  capabilities = ["read", "update", "delete"]
}
path "sys/generate-root-token/update" {
  capabilities = ["update"]
}
path "`+ImportPKIMount+`/cert/*" {
  capabilities = ["read", "list"]
}
path "`+ImportPKIMount+`/certs" {
  capabilities = ["read", "list"]
}
`)
}

// WriteImportCAIssuerPolicy is write_import_ca_issuer_policy: the policy of
// the import service's issuer token, to sign a capture box's CSR under the
// client role, and nothing else. It cannot issue a server certificate, read a
// secret or change the PKI mount. renew-self comes from OpenBao's default
// policy, which the token keeps, so each signing extends it.
func (n *Node) WriteImportCAIssuerPolicy() {
	n.writePolicy(ImportCAIssuer, `path "`+ImportPKIMount+`/sign/client" {
  capabilities = ["update"]
  # The role's max_ttl does not cap an explicit not_after, so the 180-day
  # bound holds only while the token cannot set one.
  denied_parameters = {
    "not_after" = []
  }
}
`)
}

// ProvisionHostToken is provision_host_token: create the KV mount, the
// filone-host policy and the token the node's own automation runs as: every
// deploy, every reconcile pass and the OpenBao snapshot job. Called by
// provision-platform.sh on a new node and by provision-host-token.sh on one
// that holds an older token; both run it under the root token, which is what
// writing a policy and minting an orphan need.
//
// Minted on every run, like the region-key token, because this is also the
// rotation path. The new token is in place before the old one is revoked, so a
// reconcile pass that starts in between reads one or the other and both work.
func (n *Node) ProvisionHostToken() {
	if !n.baoQuiet("secrets", "enable", "-path="+BaoMount, "-version=2", "kv") {
		n.Say("  kv mount %s already enabled", BaoMount)
	}

	n.WriteHostPolicy()

	// Orphan, so revoking the root token later does not take the node's
	// deploys with it. Periodic, so it renews forever; every reconcile pass
	// renews it, which is every five minutes.
	r := n.baoLoud(nil, "token", "create", "-policy=filone-host", "-orphan", "-period=72h", "-field=token")
	if !r.OK() {
		n.Die("could not create the filone-host token")
	}
	token := r.Out()
	if token == "" {
		n.Die("OpenBao returned an empty filone-host token")
	}

	oldToken := ""
	if n.readable(BaoTokenFile) {
		old, err := n.Files.ReadString(BaoTokenFile)
		if err != nil {
			n.Warn("cat: %s: %s", BaoTokenFile, errText(err))
			n.Exit(1)
		}
		oldToken = old
	}

	dir := parentDir(BaoTokenFile)
	if err := n.Files.InstallDir(dir, 0o755); err != nil {
		n.Warn("install: cannot create directory '%s': %s", dir, errText(err))
		n.Exit(1)
	}
	if err := n.Files.WriteAtomic(BaoTokenFile, []byte(token+"\n"), 0o400); err != nil {
		n.Warn("mv: cannot move to '%s': %s", BaoTokenFile, errText(err))
		n.Exit(1)
	}
	n.Say("  filone-host token stored in %s", BaoTokenFile)

	// The old token revokes itself, through revoke-self in OpenBao's default
	// policy, so it never travels in an argv. A token that has already lapsed
	// cannot, and needs nothing.
	if oldToken != "" {
		if n.baoExec(BaoContainer, oldToken, nil, nil, nil, "token", "revoke", "-self").OK() {
			n.Say("  previous host token revoked")
		} else {
			n.Say("  previous host token could not revoke itself; it has most likely lapsed already")
		}
	}

	// The policy the host token held before it was named for the whole host.
	// Nothing references it once the token above is revoked. A new node never
	// had it.
	if n.baoQuiet("policy", "read", "filone-deploy") {
		if !n.baoLoud(nil, "policy", "delete", "filone-deploy").OK() {
			n.Die("could not delete the filone-deploy policy")
		}
		n.Say("  filone-deploy policy deleted")
	}

	n.MarkOpenbaoWritten()
}

// ProvisionRegionkey is provision_regionkey: create the transit engine, the
// region key, the policy that reaches it and the token Ingot holds. Called by
// provision-platform.sh on a new node and by provision-regionkey.sh on one
// that predates the key; both run it under the root token, which is what
// enabling an engine and writing a policy need.
func (n *Node) ProvisionRegionkey() {
	if !n.baoQuiet("secrets", "enable", "-path=transit", "transit") {
		n.Say("  transit engine already enabled")
	}

	// aes256-gcm96 with derived keys: Ingot passes each object's own context
	// to encrypt and decrypt, so one region key produces a distinct key per
	// object and the ciphertexts cannot be moved between them.
	key := "transit/keys/" + n.RegionKeyName
	if n.baoQuiet("read", key) {
		n.Say("  transit key %s already exists", n.RegionKeyName)
	} else {
		if !n.baoLoud(nil, "write", key, "type=aes256-gcm96", "derived=true").OK() {
			n.Die("could not create %s", key)
		}
		n.Say("  transit key %s created", n.RegionKeyName)
	}

	// Wrap and unwrap under this one key, and nothing else. Reading the key
	// material is not on the list, so a copy of the token lifted out of
	// Ingot's config wraps and unwraps against this node's OpenBao while it is
	// running and is worth nothing once the node is out of service.
	n.writePolicy("ingot-regionkey", `path "transit/encrypt/`+n.RegionKeyName+`" {
  capabilities = ["update"]
}
path "transit/decrypt/`+n.RegionKeyName+`" {
  capabilities = ["update"]
}
`)

	// No -no-default-policy: renew-self and lookup-self come from `default`,
	// which is how the host token renews as well.
	//
	// Orphan, so revoking the root token later does not take Ingot's writes
	// with it. Periodic, so it renews forever; every reconcile pass renews it,
	// which is every five minutes, because nothing inside the running Ingot
	// keeps its lease alive yet.
	//
	// Minted on every run, unlike everything above it. This is the path back
	// from a revoked or lapsed token, and a re-run that kept the dead one
	// would report success and leave Ingot unable to write an object.
	r := n.baoLoud(nil, "token", "create", "-policy=ingot-regionkey", "-orphan", "-period=72h", "-field=token")
	if !r.OK() {
		n.Die("could not create the ingot-regionkey token")
	}
	token := r.Out()

	// patch where the path exists, so Ingot's key, DID and hilt proof
	// survive; put where it does not, because patch fails on a missing path
	// and on a new node this runs before keygen creates it. Over stdin either
	// way: on the command line the token would be in the container's argv.
	if n.BaoPathExists("ingot") {
		if !n.baoLoud([]byte(token+"\n"), "kv", "patch", "-mount="+BaoMount, "ingot", "regionkey_token=-").OK() {
			n.Die("could not write %s/ingot#regionkey_token", BaoMount)
		}
	} else {
		if !n.baoLoud([]byte(token+"\n"), "kv", "put", "-mount="+BaoMount, "ingot", "regionkey_token=-").OK() {
			n.Die("could not create %s/ingot", BaoMount)
		}
	}
	n.Say("  ingot#regionkey_token written")
	n.MarkOpenbaoWritten()
}

// --- Secrets ---------------------------------------------------------------

// BaoPutIfAbsent is bao_put_if_absent: write one or more field/value pairs,
// in a single OpenBao write, and only if the first field is not already
// there. Key generation runs on every provision, and a second run must not
// mint a new identity for a node that is already registered with central.
//
// The whole group lands or none of it does, because a key and the metadata
// that names it are useless apart. A Piri key written without its DID leaves a
// node that cannot be provisioned and cannot be retried either: the next run
// finds the key, refuses to mint a second identity, and has nothing to derive
// the DID from. The first field is the one that is looked up, so pass the key
// itself first and its metadata after it.
func (n *Node) BaoPutIfAbsent(path string, fieldValues ...string) {
	if len(fieldValues) < 2 || len(fieldValues)%2 != 0 {
		n.Die("bao_put_if_absent %s: expected field/value pairs, got %d arguments", path, len(fieldValues))
	}
	field := fieldValues[0]
	if n.BaoHas(path, field) {
		n.Say("  %s#%s already set, keeping it", path, field)
		return
	}
	n.BaoWriteFields(path, fieldValues...)
}

// PromptSecret is prompt_secret: ask the operator for a secret OpenBao lacks,
// without echoing it, and store it. A secret already stored is kept and not
// asked for, so a provisioning script that failed halfway can be re-run.
func (n *Node) PromptSecret(path, field, description string) {
	if n.BaoHas(path, field) {
		n.Say("  %s already stored", description)
		return
	}
	value, ok := n.ReadSecret("  " + description + ": ")
	if !ok {
		n.Exit(1)
	}
	n.Say("")
	if value == "" {
		n.Die("no value given for %s", description)
	}
	n.BaoPutIfAbsent(path, field, value)
}

// BaoReplaceFields is bao_replace_fields: write one or more field/value pairs
// unconditionally, overwriting any that are already there. For rotating a
// value BaoPutIfAbsent would otherwise leave alone, such as a delegation whose
// audience has changed underneath it.
func (n *Node) BaoReplaceFields(path string, fieldValues ...string) {
	if len(fieldValues) < 2 || len(fieldValues)%2 != 0 {
		n.Die("bao_replace_fields %s: expected field/value pairs, got %d arguments", path, len(fieldValues))
	}
	n.BaoWriteFields(path, fieldValues...)
}

// BaoWriteFields is bao_write_fields, the write both functions above share,
// in a single OpenBao write. The whole group lands or none of it does,
// because a value and the metadata that names it are useless apart.
func (n *Node) BaoWriteFields(path string, fieldValues ...string) {
	js, ok := BaoFieldsJSON(fieldValues...)
	if !ok {
		n.Die("could not encode the fields for %s/%s", BaoMount, path)
	}

	// patch adds fields, put replaces the whole data map. Which one is correct
	// depends on whether the path is there at all, so this asks rather than
	// trying patch and falling back: a patch that failed for any other reason
	// would send a put at a populated path and delete every field already on
	// it.
	//
	// The values go in over stdin as one JSON object. On the command line they
	// would be in the container's argv, which every user on the box can read.
	fields := BaoFieldNames(fieldValues...)
	stdin := []byte(js + "\n")
	if n.BaoPathExists(path) {
		if !n.baoLoud(stdin, "kv", "patch", "-mount="+BaoMount, path, "-").OK() {
			n.Die("could not add %s to %s/%s", fields, BaoMount, path)
		}
	} else {
		if !n.baoLoud(stdin, "kv", "put", "-mount="+BaoMount, path, "-").OK() {
			n.Die("could not create %s/%s", BaoMount, path)
		}
	}
	n.Say("  %s#%s written", path, fields)
	n.MarkOpenbaoWritten()
}

// BaoFieldsJSON is bao_fields_json: field/value pairs as a JSON object,
// encoded as Python's json.dump encoded them. A name given twice keeps its
// first place and its last value. ok is false for a name or value that is
// not UTF-8, which Python's decode refused.
func BaoFieldsJSON(fieldValues ...string) (string, bool) {
	var keys []string
	values := map[string]string{}
	for i := 0; i+1 < len(fieldValues); i += 2 {
		name, value := fieldValues[i], fieldValues[i+1]
		if !utf8.ValidString(name) || !utf8.ValidString(value) {
			return "", false
		}
		if _, seen := values[name]; !seen {
			keys = append(keys, name)
		}
		values[name] = value
	}
	return pyDumpObject(keys, values, false), true
}

// BaoFieldNames is bao_field_names: the field names of field/value pairs,
// comma separated.
func BaoFieldNames(fieldValues ...string) string {
	var names []string
	for i := 0; i < len(fieldValues); i += 2 {
		names = append(names, fieldValues[i])
	}
	return strings.Join(names, ",")
}

// --- Snapshots -------------------------------------------------------------

// MarkOpenbaoWritten is mark_openbao_written. Raft snapshots follow writes.
// Anything that writes to the node's OpenBao leaves this marker, and
// RequestOpenbaoSnapshot turns it into a snapshot at the end of the script
// that wrote. The snapshot job removes it only after an upload succeeds and
// sets it after any run that fails, so a failed snapshot is retried on the
// next reconcile pass rather than waiting for the daily run.
func (n *Node) MarkOpenbaoWritten() {
	marker := n.StateDir + "/openbao-snapshot-pending"
	if err := n.Files.Touch(marker); err != nil {
		n.Warn("touch: cannot touch '%s': %s", marker, errText(err))
		n.Exit(1)
	}
}

// RequestOpenbaoSnapshot is request_openbao_snapshot: start a snapshot in the
// background when something wrote to OpenBao since the last one. --no-block,
// because the caller is a deploy or a provisioning run that has no reason to
// wait on S3. Only where the timer is enabled: that is what
// provision-backups.sh does once the node holds a working backup key, and
// before then there is nothing to upload with.
func (n *Node) RequestOpenbaoSnapshot() {
	if !n.Files.Exists(n.StateDir + "/openbao-snapshot-pending") {
		return
	}
	if !n.NodeTakesBackups() {
		return
	}
	if !n.Quiet("systemctl", "is-enabled", "--quiet", SnapshotTimer) {
		return
	}
	n.Say("  OpenBao changed since its last snapshot; starting one")
	if n.Stream("systemctl", "start", "--no-block", SnapshotService) != 0 {
		n.Say("  WARNING: could not start %s; the next reconcile pass retries", SnapshotService)
	}
}

// StampOpenbaoSnapshotSuccess is stamp_openbao_snapshot_success: stamp an
// OpenBao snapshot that reached the backup target. The deadman for backups,
// in the same shape as the deploy stamp: a snapshot job that fails, or a
// timer that stops firing, leaves the value to age.
func (n *Node) StampOpenbaoSnapshotSuccess() {
	n.stampMetric("openbao-snapshot.prom", "openbao_snapshot_last_success_timestamp",
		"Unix time of the last OpenBao raft snapshot uploaded to the backup target.")
}

// stampMetric writes a one-gauge textfile, aside and moved, as the snapshot
// and base backup stamps do, and exits under errexit on a failure.
func (n *Node) stampMetric(file, name, help string) {
	if !n.writeStamp(file, name, help) {
		n.Exit(1)
	}
}

// writeStamp writes the stamp and reports, on stderr and in its result,
// whether it failed.
func (n *Node) writeStamp(file, name, help string) bool {
	if err := n.Files.MkdirAll(n.MetricsDir, 0o755); err != nil {
		n.Warn("mkdir: cannot create directory '%s': %s", n.MetricsDir, errText(err))
		return false
	}
	body := fmt.Sprintf("# HELP %s %s\n# TYPE %s gauge\n%s %d\n", name, help, name, name, n.Now().Unix())
	dest := n.MetricsDir + "/" + file
	if err := n.Files.WriteAtomic(dest, []byte(body), 0o644); err != nil {
		n.Warn("mv: cannot write '%s': %s", dest, errText(err))
		return false
	}
	return true
}

// --- Restoring --------------------------------------------------------------

// PauseNodeTimers is pause_node_timers: disable the node's timers and wait for
// a deploy in flight to finish, so nothing resets the checkout, writes to
// OpenBao or snapshots it while its store is replaced. It returns the timers
// it disabled, space separated, PAUSED_TIMERS. Nothing re-enables them: the
// operator does, once the node checks out.
func (n *Node) PauseNodeTimers() string {
	var paused []string
	for _, timer := range []string{"filone-reconcile.timer", SnapshotTimer, "filone-seal-token-renew.timer"} {
		if !n.Quiet("systemctl", "is-enabled", "--quiet", timer) {
			continue
		}
		if !n.Quiet("systemctl", "disable", "--now", timer) {
			n.Die("could not disable %s", timer)
		}
		paused = append(paused, timer)
		n.Say("  disabled %s", timer)
	}

	// Disabling a timer leaves a run already in flight alone. A snapshot in
	// flight is stopped, since it only reads. A reconcile pass may be
	// part-way through a deploy, so this waits for it on the deploy lock
	// instead.
	n.Exec(sys.Cmd{Argv: []string{"systemctl", "stop", SnapshotService}, Stdout: n.Stdout})
	n.TakeDeployLock()
	// A failed reconcile pass is retried by systemd, not by its timer, so a
	// retry can still be queued. Stopping the service cancels it. With the
	// lock held, no pass is past the point where it takes the lock, so none is
	// cut off mid-deploy.
	n.Exec(sys.Cmd{Argv: []string{"systemctl", "stop", "filone-reconcile.service"}, Stdout: n.Stdout})
	return strings.Join(paused, " ")
}

// MoveBaoStoreAside is move_bao_store_aside: move the store in
// <control>/openbao to destination, and leave an empty raft directory with the
// same owner and mode in its place. The caller stops OpenBao first, and this
// refuses while its container is running: on a node whose raft directory is a
// mount point the store is copied, and a copy taken while OpenBao writes can
// hold half of a change. The destination is in the control directory;
// MoveDirAside says how the store gets there.
func (n *Node) MoveBaoStoreAside(destination string) {
	if n.ContainerRunning(BaoContainer) {
		n.Die("%s is running; stop it before moving its store", BaoContainer)
	}
	n.MoveDirAside(n.ControlDir+"/openbao", destination)
}

// MoveDirAside is move_dir_aside: move dir to destination, which must not
// exist yet and sits on the filesystem of dir's parent, and leave an empty
// dir with the same owner and mode in its place.
//
// Where dir is on its parent's filesystem, as on the cloud nodes and staging,
// the move is a rename and cannot leave half a directory behind. A mount
// point, as control/openbao is on prod/us-east-2, cannot be renamed: Linux
// refuses with EBUSY. Its contents are copied to destination instead and
// deleted from dir only once the copy is complete, so a failure leaves dir as
// it was. dir stays the mount point.
func (n *Node) MoveDirAside(dir, destination string) {
	if n.Files.Exists(destination) {
		n.Die("%s exists already", destination)
	}
	uid, gid, mode := n.statOwnerMode(dir)
	if !n.IsMountRoot(dir) {
		n.renameT(dir, destination)
		n.installDirAs(dir, uid, gid, mode)
		return
	}
	n.installDirAs(destination, uid, gid, mode)
	if n.Stream("cp", "-a", "--", n.Files.Path(dir)+"/.", n.Files.Path(destination)+"/") != 0 {
		_ = n.Files.RemoveAll(destination)
		n.Die("could not copy %s to %s; %s is unchanged", dir, destination, dir)
	}
	if !n.emptyDir(dir) {
		n.Die("copied %s to %s but could not empty %s; the full copy is in %s", dir, destination, dir, destination)
	}
}

// MoveDirBack is move_dir_back: put back what MoveDirAside moved. dir's
// contents now go to displaced, which must not exist yet, and the directory at
// aside becomes dir again.
//
// Two renames where dir is on its parent's filesystem. Where it is a mount
// point, dir is moved aside by MoveDirAside, aside's contents are copied into
// it, and aside is then renamed <aside>.rolled-back, so nothing is deleted
// and a second run finds no aside to put back.
func (n *Node) MoveDirBack(dir, aside, displaced string) {
	if !n.Files.IsDir(aside) {
		n.Die("%s is not a directory", aside)
	}
	if n.Files.Exists(displaced) {
		n.Die("%s exists already", displaced)
	}
	if !n.IsMountRoot(dir) {
		n.renameT(dir, displaced)
		n.renameT(aside, dir)
		return
	}
	n.MoveDirAside(dir, displaced)
	if n.Stream("cp", "-a", "--", n.Files.Path(aside)+"/.", n.Files.Path(dir)+"/") != 0 {
		n.Die(`could not copy %s into %s. %s still holds the store moved aside, and
       %s the one %s held`, aside, dir, aside, displaced, dir)
	}
	n.renameT(aside, aside+".rolled-back")
}

// statOwnerMode is `stat -c '%u %g %a'`, ending the command as a failed read
// under errexit does when the directory is not there.
func (n *Node) statOwnerMode(p string) (uid, gid int, mode fs.FileMode) {
	fi, err := n.Files.Stat(p)
	if err != nil {
		n.Warn("stat: cannot statx '%s': %s", p, errText(err))
		n.Exit(1)
	}
	st := fi.Sys().(*syscall.Stat_t)
	return int(st.Uid), int(st.Gid), unixMode(st.Mode)
}

// unixMode is a stat mode's permission and special bits as an fs.FileMode.
func unixMode(m uint32) fs.FileMode {
	mode := fs.FileMode(m & 0o777)
	if m&syscall.S_ISUID != 0 {
		mode |= fs.ModeSetuid
	}
	if m&syscall.S_ISGID != 0 {
		mode |= fs.ModeSetgid
	}
	if m&syscall.S_ISVTX != 0 {
		mode |= fs.ModeSticky
	}
	return mode
}

// renameT is `mv -T from to` under errexit.
func (n *Node) renameT(from, to string) {
	if err := n.Files.Rename(from, to); err != nil {
		n.Warn("mv: cannot move '%s' to '%s': %s", from, to, errText(err))
		n.Exit(1)
	}
}

// installDirAs is `install -d -o uid -g gid -m mode dir` under errexit.
func (n *Node) installDirAs(dir string, uid, gid int, mode fs.FileMode) {
	err := n.Files.MkdirAll(dir, 0o755)
	if err == nil {
		err = n.Files.Chown(dir, uid, gid)
	}
	if err == nil {
		err = n.Files.Chmod(dir, mode)
	}
	if err != nil {
		n.Warn("install: cannot create directory '%s': %s", dir, errText(err))
		n.Exit(1)
	}
}

// emptyDir is `find dir -mindepth 1 -delete`: every entry removed, the ones
// that cannot be reported, and whether all went.
func (n *Node) emptyDir(dir string) bool {
	names, err := n.Files.ReadDir(dir)
	if err != nil {
		n.Warn("find: '%s': %s", dir, errText(err))
		return false
	}
	ok := true
	for _, name := range names {
		if err := n.Files.RemoveAll(dir + "/" + name); err != nil {
			n.Warn("find: cannot delete '%s': %s", dir+"/"+name, errText(err))
			ok = false
		}
	}
	return ok
}

// RestoreBaoSnapshot is restore_bao_snapshot: initialise the empty store in a
// running OpenBao container, restore a raft snapshot over it, and wait until
// the snapshot's store is the one answering. The snapshot file has to be in
// the container's /openbao/logs.
//
// OpenBao restores only into an initialised, unsealed server and only under a
// root token, so this initialises one that exists for the restore alone. Its
// recovery key and root token are never printed or stored: the restore
// replaces the store they belong to, and from then on the valid root token is
// the one in 1Password that was valid when the snapshot was taken.
func (n *Node) RestoreBaoSnapshot(container, snapshotName string) {
	r := n.Exec(sys.Cmd{
		Argv: []string{"docker", "exec", "-i", "-e", "BAO_ADDR=http://127.0.0.1:8200", container,
			"bao", "operator", "init", "-recovery-shares=1", "-recovery-threshold=1", "-format=json"},
		Stderr: n.Stderr,
	})
	if !r.OK() {
		n.Die("could not initialise the empty OpenBao in %s", container)
	}
	throwawayRoot, ok := n.pyTokenAt(r.Out(), "the init response carries no root_token", "root_token")
	if !ok {
		n.Die("could not read the root token of the store just initialised in %s", container)
	}

	if !n.WaitForBaoUnsealed(container) {
		n.Die(`the empty store in %s did not unseal. The seal token cannot reach
       or use central's transit key; 'docker logs %s' says which.`, container, container)
	}

	if !n.baoExec(container, throwawayRoot, nil, nil, n.Stderr,
		"operator", "raft", "snapshot", "restore", "-force", "/openbao/logs/"+snapshotName).OK() {
		n.Die("OpenBao in %s refused the snapshot %s", container, snapshotName)
	}

	// Unsealed alone does not show the restore took: the store initialised
	// above was unsealed too. That store's root token is unknown to the
	// snapshot's, so an unsealed server that rejects it is serving the
	// snapshot.
	if !n.WaitForSnapshotStore(container, throwawayRoot) {
		n.Say("  %s has not unsealed the restored store yet; restarting it once", container)
		if !n.Exec(sys.Cmd{Argv: []string{"docker", "restart", container}, Stderr: n.Stderr}).OK() {
			n.Die("could not restart %s", container)
		}
		if !n.WaitForSnapshotStore(container, throwawayRoot) {
			n.Die(`%s took the snapshot but did not unseal it. The snapshot's root key
       is wrapped by central's appliance-unseal-%s key, so either that
       key's min_decryption_version is now above the version that wrapped it, or
       the seal token cannot use the key. 'docker logs %s' says which.`, container, n.Getenv("REGION_LABEL"), container)
		}
	}
}

// WaitForBaoUnsealed is wait_for_bao_unsealed: wait up to a minute for the
// OpenBao in a container to report unsealed.
func (n *Node) WaitForBaoUnsealed(container string) bool {
	for i := 0; i < 30; i++ {
		if n.baoStatus(container) == 0 {
			return true
		}
		n.Sleep(2 * time.Second)
	}
	return false
}

// WaitForSnapshotStore is wait_for_snapshot_store: wait up to a minute for
// the OpenBao in a container to be unsealed and to reject the token of the
// store it served before the restore.
func (n *Node) WaitForSnapshotStore(container, replacedToken string) bool {
	for i := 0; i < 30; i++ {
		if n.baoStatus(container) == 0 && n.BaoRejectsToken(container, replacedToken) == 0 {
			return true
		}
		n.Sleep(2 * time.Second)
	}
	return false
}

// BaoRejectsToken is bao_rejects_token: whether the OpenBao in a container
// answers a token with permission denied. 0 when it does, 1 when it accepts
// the token, and 2 on any other answer, such as a sealed or unreachable
// server, which says nothing about the token.
func (n *Node) BaoRejectsToken(container, token string) int {
	r := n.baoExec(container, token, nil, nil, nil, "token", "lookup")
	if r.OK() {
		return 1
	}
	if bytes.Contains(append(append([]byte(nil), r.Stdout...), r.Stderr...), []byte("Code: 403")) {
		return 0
	}
	return 2
}

// --- Small helpers -----------------------------------------------------------

// readable is [ -r p ] for root: the file exists.
func (n *Node) readable(p string) bool { return n.Files.Exists(p) }

// errText is the strerror text coreutils prints for err: "No such file or
// directory", capitalised as strerror(3) gives it.
func errText(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		s := errno.Error()
		if s != "" {
			return strings.ToUpper(s[:1]) + s[1:]
		}
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return errText(pe.Err)
	}
	return err.Error()
}
