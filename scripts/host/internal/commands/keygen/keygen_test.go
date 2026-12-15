package keygen

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/appstest"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

// tools is the fake of ucantool, cast and openssl: each answers with a
// numbered value, so a test can tell the keys apart.
type tools struct {
	*appstest.Node
	identities, wallets, passwords int
	// pems is what the signing key file held, and its mode, at each
	// delegate.
	pems []string
}

func setup(t *testing.T) *tools {
	t.Helper()
	k := &tools{Node: appstest.New(t, appstest.DefaultEnv)}
	k.Env.Env.Set("PATH", "/usr/local/bin:/usr/bin")
	k.WriteMode("/usr/local/bin/ucantool", "", 0o755)
	k.WriteMode("/usr/local/bin/cast", "", 0o755)
	k.Run.OnFunc(func(c sys.Cmd) sys.Result {
		k.identities++
		return sys.Result{
			Stdout: []byte(fmt.Sprintf("-----BEGIN PRIVATE KEY-----\nSECRETKEY%d\n-----END PRIVATE KEY-----\n", k.identities)),
			Stderr: []byte(fmt.Sprintf("# did:key:zGen%d\n", k.identities)),
		}
	}, "ucantool", "identity", "generate")
	k.Run.OnFunc(func(c sys.Cmd) sys.Result {
		file := strings.TrimPrefix(c.Argv[2], "--issuer-private-key-file=")
		data, _ := os.ReadFile(file)
		fi, _ := os.Stat(file)
		k.pems = append(k.pems, fmt.Sprintf("%s %o", data, fi.Mode().Perm()))
		issuer := strings.TrimPrefix(c.Argv[3], "--issuer-did-web=")
		return systest.OK("proof-from-" + issuer + "\n")
	}, "ucantool", "delegate")
	k.Run.OnFunc(func(c sys.Cmd) sys.Result {
		k.wallets++
		return systest.OK(fmt.Sprintf("Successfully created new keypair.\nAddress:     0xADDR%d\nPrivate key: 0xWALLETKEY%d\n", k.wallets, k.wallets))
	}, "cast", "wallet", "new")
	k.Run.OnFunc(func(c sys.Cmd) sys.Result {
		k.passwords++
		return systest.OK(fmt.Sprintf("PASSWORD%d\n", k.passwords))
	}, "openssl", "rand", "-hex", "32")
	return k
}

func (k *tools) keygen() int { return k.Status(func() { Main(k.Host, nil) }) }

// writes are the bao commands that wrote.
func (k *tools) writes() []string {
	var out []string
	for _, l := range k.BaoLines() {
		if strings.HasPrefix(l, "bao kv put") || strings.HasPrefix(l, "bao kv patch") {
			out = append(out, l)
		}
	}
	return out
}

func (k *tools) workDirs() []string {
	names, _ := k.Files.ReadDir(node.SecretsDir)
	return names
}

func TestKeygen(t *testing.T) {
	t.Parallel()

	t.Run("generates every identity, delegation, wallet and password", func(t *testing.T) {
		t.Parallel()
		k := setup(t)
		status := k.keygen()
		k.Check(status == 0, "succeeds, status %d", status)
		want := `=== keygen (test/node) ===
[1/4] Identities
  piri-0#identity_pem,did written
  piri-0 identity: did:key:zGen1
  piri-1#identity_pem,did written
  piri-1 identity: did:key:zGen2
  ingot#identity_pem,did written
  ingot identity: did:key:zGen3
[2/4] Piri delegations to sprue
  piri-0#sprue_proof,sprue_proof_audience,sprue_proof_commands,sprue_proof_issuer written
  piri-0: issued
  piri-1#sprue_proof,sprue_proof_audience,sprue_proof_commands,sprue_proof_issuer written
  piri-1: issued
[3/4] Owner wallets
  piri-0#owner_wallet_key,owner_wallet_address written
  piri-0: generated 0xADDR1
  piri-1#owner_wallet_key,owner_wallet_address written
  piri-1: generated 0xADDR2
[4/4] Passwords
  postgres#admin_password written
  postgres#piri_password written
  postgres#ingot_password written
=== keygen complete ===
`
		k.Check(k.Output.String() == want, "prints each step: got\n%s", k.Output.String())
		pem, _ := k.Get("piri-0", "identity_pem")
		k.Check(pem == "-----BEGIN PRIVATE KEY-----\nSECRETKEY1\n-----END PRIVATE KEY-----", "stores the PEM without its trailing newline: %q", pem)
		did, _ := k.Get("ingot", "did")
		k.Check(did == "did:key:zGen3", "stores the DID ucantool printed beside the key")
		k.Check(k.Bao["piri-1"].Keys[0] == "identity_pem", "writes the key first")
		proof, _ := k.Get("piri-1", "sprue_proof")
		k.Check(proof == "proof-from-did:web:piri-1.piri.example.test", "stores the delegation issued as the Piri's did:web: %q", proof)
		audience, _ := k.Get("piri-1", "sprue_proof_audience")
		k.Check(audience == "did:web:sprue.example.test", "with its audience")
		commands, _ := k.Get("piri-1", "sprue_proof_commands")
		k.Check(commands == "/blob/allocate /blob/accept /blob/release /blob/reject /blob/replica/allocate /pdp/info", "with its commands")
		walletKey, _ := k.Get("piri-0", "owner_wallet_key")
		k.Check(walletKey == "WALLETKEY1", "stores the wallet key without 0x: %q", walletKey)
		address, _ := k.Get("piri-0", "owner_wallet_address")
		k.Check(address == "0xADDR1", "stores the wallet address")
		password, _ := k.Get("postgres", "ingot_password")
		k.Check(password == "PASSWORD3", "stores the passwords")

		var delegate systest.Call
		for _, c := range k.Run.Calls() {
			if systest.HasPrefix(c.Argv, "ucantool", "delegate") {
				delegate = c
			}
		}
		k.Check(strings.HasPrefix(delegate.Line(), "ucantool delegate --issuer-private-key-file="+k.Files.Path(node.SecretsDir+"/.keygen.")) &&
			strings.HasSuffix(delegate.Line(), "/piri-1-signing.pem --issuer-did-web=did:web:piri-1.piri.example.test --audience=did:web:sprue.example.test"+
				" --command=/blob/allocate --command=/blob/accept --command=/blob/release --command=/blob/reject"+
				" --command=/blob/replica/allocate --command=/pdp/info --container=base64+gzip"),
			"signs with the key file on the secrets tmpfs: %s", delegate.Line())
		k.Check(len(k.pems) == 2 && k.pems[0] == "-----BEGIN PRIVATE KEY-----\nSECRETKEY1\n-----END PRIVATE KEY-----\n 600",
			"the key file holds the PEM with a trailing newline, mode 0600: %q", k.pems)
		k.Check(len(k.workDirs()) == 0, "removes its work directory: %v", k.workDirs())

		for _, c := range k.Run.Calls() {
			for _, secret := range []string{"SECRETKEY", "WALLETKEY", "PASSWORD"} {
				k.Check(!strings.Contains(c.Line(), secret), "puts no secret in argv: %s", c.Line())
			}
		}
		k.Check(k.Exists(appstest.StateDir+"/openbao-snapshot-pending"), "marks OpenBao written")
	})

	t.Run("changes nothing on a second run", func(t *testing.T) {
		t.Parallel()
		k := setup(t)
		k.keygen()
		k.Run.Reset()
		status := k.keygen()
		k.Check(status == 0, "succeeds")
		k.Check(len(k.writes()) == 0, "writes nothing: %v", k.writes())
		k.Check(k.identities == 3 && k.wallets == 2 && k.passwords == 3, "generates nothing")
		k.Check(!k.Run.RanPrefix("ucantool delegate"), "issues no delegation")
		k.Check(k.Output.String() == `=== keygen (test/node) ===
[1/4] Identities
  piri-0 identity already generated (did:key:zGen1)
  piri-1 identity already generated (did:key:zGen2)
  ingot identity already generated (did:key:zGen3)
[2/4] Piri delegations to sprue
  piri-0: already issued
  piri-1: already issued
[3/4] Owner wallets
  piri-0: already generated (0xADDR1)
  piri-1: already generated (0xADDR2)
[4/4] Passwords
  postgres#admin_password already set
  postgres#piri_password already set
  postgres#ingot_password already set
=== keygen complete ===
`, "says what it kept: got\n%s", k.Output.String())
	})

	t.Run("reissues a delegation for another audience", func(t *testing.T) {
		t.Parallel()
		k := setup(t)
		k.keygen()
		k.Put("piri-1", "sprue_proof_audience", "did:web:old-sprue.example.test")
		k.Put("piri-0", "sprue_proof_issuer", "did:key:zOld")
		k.Run.Reset()
		status := k.keygen()
		k.Check(status == 0, "succeeds")
		k.Check(k.Said(`  piri-0: stored delegation predates SPRUE_DID=did:web:sprue.example.test, commands "/blob/allocate /blob/accept /blob/release /blob/reject /blob/replica/allocate /pdp/info" or issuer did:web:piri-0.piri.example.test; reissuing
  piri-0#sprue_proof,sprue_proof_audience,sprue_proof_commands,sprue_proof_issuer written
  piri-0: issued
`), "says why it reissues")
		audience, _ := k.Get("piri-1", "sprue_proof_audience")
		k.Check(audience == "did:web:sprue.example.test", "records the new audience")
		k.Check(k.Run.Count("ucantool delegate") == 2, "issues both")
		k.Check(len(k.workDirs()) == 0, "removes its work directory")
	})

	t.Run("copies a single Piri to piri-0", func(t *testing.T) {
		t.Parallel()
		k := setup(t)
		k.Put("piri", "identity_pem", "OLDPEM\nline \"2\"", "did", "did:key:zOld", "owner_wallet_key", "OLDKEY",
			"owner_wallet_address", "0xOLD")
		status := k.keygen()
		k.Check(status == 0, "succeeds, status %d", status)
		k.Check(k.Said("[1/4] Identities\n  copied piri to piri-0 (did:key:zOld)\n  piri-0 identity already generated (did:key:zOld)\n"), "copies it and keeps its identity")
		pem, _ := k.Get("piri-0", "identity_pem")
		k.Check(pem == "OLDPEM\nline \"2\"", "with its key: %q", pem)
		var put systest.Call
		for _, c := range k.Run.Calls() {
			if strings.HasSuffix(c.Line(), "bao kv put -mount=filone piri-0 -") {
				put = c
			}
		}
		k.Check(string(put.Stdin) == `{"identity_pem":"OLDPEM\nline \"2\"","did":"did:key:zOld","owner_wallet_key":"OLDKEY","owner_wallet_address":"0xOLD"}`+"\n",
			"sends the data as jq -c prints it, over stdin: %q", put.Stdin)
		_, kept := k.Get("piri", "did")
		k.Check(kept, "leaves piri where it was")
		walletKey, _ := k.Get("piri-0", "owner_wallet_key")
		k.Check(walletKey == "OLDKEY", "keeps its wallet")
	})

	t.Run("leaves piri alone when piri-0 exists", func(t *testing.T) {
		t.Parallel()
		k := setup(t)
		k.Put("piri", "identity_pem", "OLDPEM", "did", "did:key:zOld")
		k.Put("piri-0", "identity_pem", "NEWPEM", "did", "did:key:zNew")
		k.keygen()
		k.Check(k.Said("  piri-0 already in OpenBao (did:key:zNew); leaving piri alone\n"), "says so")
		pem, _ := k.Get("piri-0", "identity_pem")
		k.Check(pem == "NEWPEM", "keeps piri-0's key")
	})

	t.Run("fails when the copy fails", func(t *testing.T) {
		t.Parallel()
		k := setup(t)
		k.Put("piri", "did", "did:key:zOld")
		k.Run.OnFunc(func(c sys.Cmd) sys.Result {
			if strings.HasSuffix(strings.Join(c.Argv, " "), "kv put -mount=filone piri-0 -") {
				return systest.Fail(2, "permission denied\n")
			}
			return k.Run.Default(c)
		}, "docker", "exec")
		status := k.keygen()
		k.Check(status == 1, "exits 1")
		k.Check(k.Err.String() == "ERROR: could not copy filone/piri to filone/piri-0\n", "says so: %q", k.Err.String())
		k.Check(len(k.workDirs()) == 0, "removes its work directory")
	})

	for _, tc := range []struct {
		name   string
		prep   func(k *tools)
		status int
		stderr string
	}{
		{"refuses a node without ucantool", func(k *tools) { k.Files.Remove("/usr/local/bin/ucantool") }, 1,
			"ERROR: ucantool is not on PATH; run scripts/host/install-tools.sh\n"},
		{"refuses a node without cast", func(k *tools) { k.Files.Chmod("/usr/local/bin/cast", 0o644) }, 1,
			"ERROR: cast is not on PATH; run scripts/host/install-tools.sh\n"},
		{"refuses a key without its DID", func(k *tools) { k.Put("piri-1", "identity_pem", "PEM") }, 1,
			"ERROR: piri-1 has a key in OpenBao but no DID beside it. Derive it — read the PEM from OpenBao\n" +
				"       and pipe it to 'ucantool identity inspect' — and write it to filone/piri-1#did.\n"},
		{"refuses a wallet key without its address", func(k *tools) { k.Put("piri-0", "owner_wallet_key", "K") }, 1,
			"ERROR: piri-0 has an owner wallet key in OpenBao but no address beside it. Derive it — read\n" +
				"       the key from OpenBao and pipe it to 'cast wallet address' — and write it to\n" +
				"       filone/piri-0#owner_wallet_address.\n"},
		{"fails when ucantool prints no DID", func(k *tools) {
			k.Run.On(sys.Result{Stdout: []byte("PEM\n"), Stderr: []byte("warning\n")}, "ucantool", "identity", "generate")
		}, 1, "ERROR: ucantool identity generate printed no DID\n"},
		{"fails as ucantool does", func(k *tools) {
			k.Run.On(systest.Fail(3, ""), "ucantool", "identity", "generate")
		}, 3, ""},
		{"fails as a delegation that cannot be signed does", func(k *tools) {
			k.Run.On(systest.Fail(4, "bad key\n"), "ucantool", "delegate")
		}, 4, "bad key\n"},
		{"fails on output of cast it cannot parse", func(k *tools) {
			k.Run.On(systest.OK("Address: 0xADDR\n"), "cast", "wallet", "new")
		}, 1, "ERROR: could not parse 'cast wallet new' output\n"},
		{"refuses a node.env without SPRUE_DID", func(k *tools) {
			k.Write(appstest.NodeDir+"/node.env", strings.Replace(appstest.DefaultEnv, "SPRUE_DID=did:web:sprue.example.test\n", "", 1))
		}, 1, "keygen.sh: line 166: SPRUE_DID: unbound variable\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			k := setup(t)
			tc.prep(k)
			status := k.keygen()
			k.Check(status == tc.status, "exits %d, got %d", tc.status, status)
			k.Check(k.Err.String() == tc.stderr, "says why: got %q", k.Err.String())
			k.Check(len(k.workDirs()) == 0, "removes its work directory")
		})
	}
}
