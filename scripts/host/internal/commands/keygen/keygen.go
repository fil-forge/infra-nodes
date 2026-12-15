// Package keygen is the port of keygen.sh: generate this node's identities,
// wallet and passwords, straight into its own OpenBao.
//
// Run once by provision-platform, and safe to run again: every secret is
// written only if it is not already there. That matters more than it sounds:
// a second run that minted a new Piri identity would leave a node whose DID is
// registered at central and whose key no longer matches it.
//
// No private key ever leaves this box, and none is written to a disk that
// survives a reboot. The one file that has to exist on disk, the PEM the
// delegation is signed with, is written into the secrets tmpfs and removed on
// the way out. A key the tools print is read from their output in memory and
// goes to OpenBao over stdin.
package keygen

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name, the script's without .sh.
const Name = "keygen"

// sprueProofCommands are the commands the Piri delegation to sprue grants.
// They travel with the proof, because sprue invokes each of them on Piri, and
// one added here does not reach a proof issued before it.
var sprueProofCommands = []string{
	"/blob/allocate",
	"/blob/accept",
	"/blob/release",
	"/blob/reject",
	"/blob/replica/allocate",
	"/pdp/info",
}

type keygen struct {
	*node.Node
	workDir string
	piris   []string
}

// Main runs keygen.
func Main(h *sys.Host, args []string) {
	k := &keygen{Node: node.New(h)}
	k.Init()

	k.workDir = k.makeWorkDir()
	defer k.Files.RemoveAll(k.workDir)

	k.Say("=== keygen (%s) ===", k.Name)

	if !k.onPath("ucantool") {
		k.Die("ucantool is not on PATH; run scripts/host/install-tools.sh")
	}
	if !k.onPath("cast") {
		k.Die("cast is not on PATH; run scripts/host/install-tools.sh")
	}

	k.piris = k.PiriServices()

	k.Say("[1/4] Identities")
	k.adoptSinglePiri()
	for _, service := range k.piris {
		k.generateIdentity(service)
	}
	k.generateIdentity("ingot")

	// --- The Piri delegation to sprue ---------------------------------------

	// Signed by Piri's own key, so central cannot issue it: this is the half
	// of onboarding that has to originate on the node. Onboarding hands it to
	// sprue as the third argument of `provider register`.
	//
	// The audience travels with the proof. A delegation's audience is fixed
	// at issue time, so a node.env change to SPRUE_DID does not reach a proof
	// already sitting in OpenBao; without a recorded audience to compare
	// against, a stale proof would look "already issued" forever while every
	// call it backs is addressed to a DID sprue no longer answers to.
	//
	// So does the issuer. The delegation is issued as the Piri's did:web, the
	// DID sprue knows the provider by, and one issued under another DID
	// authorises nothing for it.
	k.Say("[2/4] Piri delegations to sprue")
	for _, service := range k.piris {
		k.issueSprueProof(service)
	}

	// --- The owner wallets ----------------------------------------------------

	// The EVM account a Piri registers as its owner on-chain. Registration
	// sends 5 FIL (tFIL on Calibration) from it to the provider registry, so
	// each wallet has to be funded before its Piri's first start;
	// docs/RUNBOOK.md step 6 says how much and from where. After registration
	// Piri sends every PDP transaction from it, proofs included, and pays
	// their gas and proof fees from its balance. It is also the identity the
	// registry records, so losing it means re-registering.
	//
	// One wallet per Piri. The registry allows one provider per address, and
	// Piris sending from one address would race each other for nonces.
	k.Say("[3/4] Owner wallets")
	for _, service := range k.piris {
		k.generateOwnerWallet(service)
	}

	// --- Passwords --------------------------------------------------------------

	// Hex, all of them. postgres-init interpolates these into SQL string
	// literals, which is safe exactly because a hex string contains no quote
	// to escape.
	k.Say("[4/4] Passwords")
	k.generatePassword("postgres", "admin_password")
	k.generatePassword("postgres", "piri_password")
	k.generatePassword("postgres", "ingot_password")

	k.RequestOpenbaoSnapshot()
	k.Say("=== keygen complete ===")
}

// makeWorkDir is mktemp -d "$FILONE_SECRETS_DIR/.keygen.XXXXXX" and chmod
// 0700: a directory of this run's own on the secrets tmpfs.
func (k *keygen) makeWorkDir() string {
	const letters = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	for try := 0; try < 100; try++ {
		var b [6]byte
		if _, err := io.ReadFull(rand.Reader, b[:]); err != nil {
			break
		}
		for i := range b {
			b[i] = letters[int(b[i])%len(letters)]
		}
		dir := node.SecretsDir + "/.keygen." + string(b[:])
		if _, err := k.Files.Lstat(dir); err == nil {
			continue
		}
		if err := k.Files.InstallDir(dir, 0o700); err != nil {
			break
		}
		return dir
	}
	k.Warn("mktemp: failed to create directory via template '%s/.keygen.XXXXXX'", node.SecretsDir)
	k.Exit(1)
	return ""
}

// onPath is `command -v tool`: an executable file of that name in a
// directory of PATH.
func (k *keygen) onPath(tool string) bool {
	for _, dir := range strings.Split(k.Getenv("PATH"), ":") {
		if dir == "" {
			dir = "."
		}
		fi, err := k.Files.Stat(dir + "/" + tool)
		if err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return true
		}
	}
	return false
}

// subst is a command substitution inside echo's or test's arguments: a die
// in fn says so on stderr and leaves the value blank, and the command goes on.
func subst(fn func() string) string {
	s := ""
	sys.Catch(func() { s = fn() })
	return s
}

// sprueDID is $SPRUE_DID under set -u: a node.env without it ends the run
// where it is first needed.
func (k *keygen) sprueDID(line int) string {
	v, ok := k.Env.Lookup("SPRUE_DID")
	if !ok {
		k.Warn("keygen.sh: line %d: SPRUE_DID: unbound variable", line)
		k.Exit(1)
	}
	return v
}

// --- Identities ---------------------------------------------------------------

var didKey = regexp.MustCompile(`did:key:z[a-zA-Z0-9]+`)

// generateIdentity mints a service's key unless OpenBao has one.
//
// Both DIDs printed here are did:keys: the DIDs of the keys. Neither service
// is known by one. Piri is the did:web of its public URL (node.PiriDID) and
// Ingot the did:web in node.env; each key is what that DID's document
// publishes, and the other host commands print the pair.
//
// ucantool prints the PEM on stdout and the DID on stderr. The DID goes into
// OpenBao in the same write as the key, and every later run reads it rather
// than deriving it. ucantool v0.1.0 gained `identity inspect`, which prints
// the DID of an existing PEM; switching to it would let the DID be derived on
// demand instead of stored.
func (k *keygen) generateIdentity(name string) {
	if k.BaoHas(name, "identity_pem") {
		if !k.BaoHas(name, "did") {
			k.Die("%s has a key in OpenBao but no DID beside it. Derive it — read the PEM from OpenBao\n       and pipe it to 'ucantool identity inspect' — and write it to %s/%s#did.", name, node.BaoMount, name)
		}
		k.Say("  %s identity already generated (%s)", name, subst(func() string { return k.BaoGet(name, "did") }))
		return
	}

	// The PEM is read from ucantool's output in memory: it never touches a
	// disk.
	r := k.Cmd("ucantool", "identity", "generate")
	if !r.OK() {
		k.Exit(r.Code)
	}
	matches := didKey.FindAllString(string(r.Stderr), -1)
	if len(matches) == 0 {
		k.Die("ucantool identity generate printed no DID")
	}
	did := strings.Join(matches, "\n")

	k.BaoPutIfAbsent(name, "identity_pem", sys.TrimNewlines(string(r.Stdout)), "did", did)
	k.Say("  %s identity: %s", name, did)
}

// adoptSinglePiri carries a node's single Piri over to piri-0. A node moving
// from one Piri to several keeps that Piri as piri-0: same key, same DID, same
// funded wallet, so central needs no new identity for it. Copied rather than
// moved, in one write, so the old path stays readable until someone deletes
// it. Values go through a pipe, never an argument.
func (k *keygen) adoptSinglePiri() {
	if k.piris[0] != "piri-0" {
		return
	}
	if !k.BaoPathExists("piri") {
		return
	}
	if k.BaoPathExists("piri-0") {
		k.Say("  piri-0 already in OpenBao (%s); leaving piri alone", subst(func() string { return k.BaoGet("piri-0", "did") }))
		return
	}
	// bao kv get ... | jq -c '.data.data' | bao kv put ... piri-0 -, under
	// pipefail: each stage runs, and a failure of any of them fails it.
	token := k.BaoToken()
	get := k.bao(token, nil, k.Stderr, "kv", "get", "-mount="+node.BaoMount, "-format=json", "piri")
	data, jqOK := jqDataData(get.Stdout)
	if !jqOK {
		k.Warn("jq: error (at <stdin>:0): Cannot parse the input as JSON")
	}
	put := k.bao(token, data, nil, "kv", "put", "-mount="+node.BaoMount, "piri-0", "-")
	if !get.OK() || !jqOK || !put.OK() {
		k.Die("could not copy %s/piri to %s/piri-0", node.BaoMount, node.BaoMount)
	}
	k.MarkOpenbaoWritten()
	k.Say("  copied piri to piri-0 (%s)", subst(func() string { return k.BaoGet("piri-0", "did") }))
}

// bao runs the bao CLI in the node's OpenBao under token, with stdout
// captured and stderr where the caller says: nil discards it.
func (k *keygen) bao(token string, stdin []byte, stderr io.Writer, args ...string) sys.Result {
	argv := append([]string{"docker", "exec", "-i", "-e", "BAO_ADDR=http://127.0.0.1:8200", "-e", "BAO_TOKEN", node.BaoContainer, "bao"}, args...)
	return k.Exec(sys.Cmd{Argv: argv, Env: k.Env.With("BAO_TOKEN=" + token), Stdin: stdin, Stderr: stderr})
}

// --- The Piri delegation to sprue ---------------------------------------------

// issueSprueProof issues a Piri's delegation to sprue unless OpenBao holds
// one with the audience, commands and issuer this run would give it.
func (k *keygen) issueSprueProof(service string) {
	commands := strings.Join(sprueProofCommands, " ")
	issuer := k.PiriDID(service)

	if k.BaoHas(service, "sprue_proof") && k.BaoHas(service, "sprue_proof_audience") &&
		k.BaoHas(service, "sprue_proof_commands") && k.BaoHas(service, "sprue_proof_issuer") &&
		subst(func() string { return k.BaoGet(service, "sprue_proof_audience") }) == k.sprueDID(138) &&
		subst(func() string { return k.BaoGet(service, "sprue_proof_commands") }) == commands &&
		subst(func() string { return k.BaoGet(service, "sprue_proof_issuer") }) == issuer {
		k.Say("  %s: already issued", service)
		return
	}

	if k.BaoHas(service, "sprue_proof") {
		k.Say("  %s: stored delegation predates SPRUE_DID=%s, commands \"%s\" or issuer %s; reissuing",
			service, k.sprueDID(146), commands, issuer)
	}

	// The trailing newline matters: a PEM whose END line runs into EOF is not
	// reliably decodable, and OpenBao returns the value without one. Written
	// 0600 into this run's directory on the secrets tmpfs, and removed once
	// the delegation is signed.
	pem := k.workDir + "/" + service + "-signing.pem"
	key := k.BaoGet(service, "identity_pem")
	if err := k.Files.WriteAtomic(pem, []byte(key+"\n"), 0o600); err != nil {
		k.Warn("install: cannot create regular file '%s': %v", pem, err)
		k.Exit(1)
	}

	// No expiration: the delegation authorises Piri's ongoing relationship
	// with sprue, and one that expires takes the node's uploads down at a
	// moment nobody chose. Revocation is by removing the provider at sprue.
	argv := []string{"ucantool", "delegate",
		"--issuer-private-key-file=" + k.Files.Path(pem),
		"--issuer-did-web=" + issuer,
		"--audience=" + k.sprueDID(166)}
	for _, cmd := range sprueProofCommands {
		argv = append(argv, "--command="+cmd)
	}
	argv = append(argv, "--container=base64+gzip")
	proof := k.Out(argv...)

	if err := k.Files.Remove(pem); err != nil {
		k.Warn("rm: cannot remove '%s': %v", pem, err)
		k.Exit(1)
	}
	k.BaoReplaceFields(service, "sprue_proof", proof, "sprue_proof_audience", k.sprueDID(170),
		"sprue_proof_commands", commands, "sprue_proof_issuer", issuer)
	k.Say("  %s: issued", service)
}

// --- The owner wallets -----------------------------------------------------------

// generateOwnerWallet mints a Piri's owner wallet unless OpenBao has one.
func (k *keygen) generateOwnerWallet(service string) {
	if k.BaoHas(service, "owner_wallet_key") {
		if !k.BaoHas(service, "owner_wallet_address") {
			k.Die("%s has an owner wallet key in OpenBao but no address beside it. Derive it — read\n       the key from OpenBao and pipe it to 'cast wallet address' — and write it to\n       %s/%s#owner_wallet_address.", service, node.BaoMount, service)
		}
		k.Say("  %s: already generated (%s)", service, subst(func() string { return k.BaoGet(service, "owner_wallet_address") }))
		return
	}

	wallet := k.Out("cast", "wallet", "new")
	address := awkField(wallet, "Address:", 2)
	// Stored as 64 bare hex characters, without cast's 0x. Piri's
	// --wallet-file wants this key wrapped in hex-encoded Filecoin keystore
	// JSON, and the signing service wants it bare; keeping the bare form here
	// means the wrapping happens where it is needed rather than being undone
	// twice.
	var keyLines []string
	for _, l := range sys.Lines(awkField(wallet, "Private key:", 3)) {
		keyLines = append(keyLines, strings.TrimPrefix(l, "0x"))
	}
	privateKey := strings.Join(keyLines, "\n")

	if address == "" || privateKey == "" {
		k.Die("could not parse 'cast wallet new' output")
	}

	k.BaoPutIfAbsent(service, "owner_wallet_key", privateKey, "owner_wallet_address", address)
	k.Say("  %s: generated %s", service, address)
}

// awkField is `printf '%s\n' "$text" | awk '/^<prefix>/ { print $<field> }'`
// with the trailing newlines $(...) strips: the field of each line that
// starts with prefix, split on blanks, one per line.
func awkField(text, prefix string, field int) string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		fields := strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == '\t' })
		v := ""
		if field <= len(fields) {
			v = fields[field-1]
		}
		out = append(out, v)
	}
	return sys.TrimNewlines(strings.Join(out, "\n"))
}

// --- Passwords ---------------------------------------------------------------------

// generatePassword stores 32 random bytes as hex at path#field unless it is
// set. openssl's failure does not stop the run, as a failed command
// substitution in a function's arguments did not.
func (k *keygen) generatePassword(path, field string) {
	if k.BaoHas(path, field) {
		k.Say("  %s#%s already set", path, field)
		return
	}
	r := k.Exec(sys.Cmd{Argv: []string{"openssl", "rand", "-hex", "32"}, Stderr: k.Stderr})
	k.BaoPutIfAbsent(path, field, r.Out())
}

// --- jq -c '.data.data' ----------------------------------------------------------

// jqDataData is `jq -c '.data.data'` on bao's JSON: the KV data object,
// keys in their order, as jq prints it, followed by a newline. Empty input
// gives no output, as jq does; input that is not JSON fails.
func jqDataData(input []byte) ([]byte, bool) {
	dec := json.NewDecoder(bytes.NewReader(input))
	dec.UseNumber()
	var out bytes.Buffer
	for {
		v, err := decodeOrdered(dec)
		if err == io.EOF {
			return out.Bytes(), true
		}
		if err != nil {
			return out.Bytes(), false
		}
		v = field(field(v, "data"), "data")
		writeJQ(&out, v)
		out.WriteByte('\n')
	}
}

// object is a JSON object with its keys in input order, as jq keeps them.
type object struct {
	keys   []string
	values map[string]any
}

func field(v any, name string) any {
	if o, ok := v.(*object); ok {
		return o.values[name]
	}
	return nil
}

func decodeOrdered(dec *json.Decoder) (any, error) {
	t, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch d := t.(type) {
	case json.Delim:
		switch d {
		case '{':
			o := &object{values: map[string]any{}}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, _ := kt.(string)
				v, err := decodeOrdered(dec)
				if err != nil {
					return nil, err
				}
				if _, seen := o.values[key]; !seen {
					o.keys = append(o.keys, key)
				}
				o.values[key] = v
			}
			_, err := dec.Token()
			return o, err
		case '[':
			var a []any
			for dec.More() {
				v, err := decodeOrdered(dec)
				if err != nil {
					return nil, err
				}
				a = append(a, v)
			}
			_, err := dec.Token()
			if a == nil {
				a = []any{}
			}
			return a, err
		}
	}
	return t, nil
}

// writeJQ writes v as jq -c does: no spaces, non-ASCII as UTF-8, control
// characters and DEL escaped.
func writeJQ(b *bytes.Buffer, v any) {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		fmt.Fprint(b, x)
	case json.Number:
		b.WriteString(x.String())
	case string:
		writeJQString(b, x)
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			writeJQ(b, e)
		}
		b.WriteByte(']')
	case *object:
		b.WriteByte('{')
		for i, key := range x.keys {
			if i > 0 {
				b.WriteByte(',')
			}
			writeJQString(b, key)
			b.WriteByte(':')
			writeJQ(b, x.values[key])
		}
		b.WriteByte('}')
	}
}

func writeJQString(b *bytes.Buffer, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(b, `\u%04x`, r)
			} else if r == utf8.RuneError {
				b.WriteString("�")
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}
