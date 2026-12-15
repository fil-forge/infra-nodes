package storehiltproof

import (
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/appstest"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

func setup(t *testing.T) *appstest.Node {
	t.Helper()
	n := appstest.New(t, appstest.DefaultEnv)
	n.Put("ingot", "identity_pem", "PEM-ingot", "did", "did:key:zingot")
	return n
}

func TestStoreHiltProof(t *testing.T) {
	t.Parallel()

	t.Run("stores a pasted delegation without its whitespace", func(t *testing.T) {
		t.Parallel()
		n := setup(t)
		n.Stdin = strings.NewReader("  mAYIEA \r\n\tdelegation\n\n")
		status := n.Status(func() { Main(n.Host, []string{"-"}) })
		n.Check(status == 0, "succeeds, status %d", status)
		n.Check(n.Out.String() == "=== store hilt proof (test/node) ===\n"+
			"  Ingot: did:web:ingot.example.test (key: did:key:zingot)\n"+
			"  stored. Next: scripts/host/provision-apps.sh\n", "prints the Ingot DID, its key and the next step")
		n.Check(n.Err.String() == "", "prints nothing on stderr: no prompt without a terminal")
		v, _ := n.Get("ingot", "hilt_proof")
		n.Check(v == "mAYIEAdelegation", "stores the proof with every space removed, got %q", v)
		key, _ := n.Get("ingot", "identity_pem")
		n.Check(key == "PEM-ingot", "keeps the Ingot's own key at the path")
		var patch systest.Call
		for _, c := range n.Run.Calls() {
			if systest.Contains(c.Argv, "patch") {
				patch = c
			}
		}
		n.Check(patch.Line() == "docker exec -i -e BAO_ADDR=http://127.0.0.1:8200 -e BAO_TOKEN filone-openbao bao kv patch -mount=filone ingot hilt_proof=-",
			"patches the field with its value on stdin, got %q", patch.Line())
		n.Check(string(patch.Stdin) == "mAYIEAdelegation\n", "sends the value over stdin")
		n.Check(patch.Getenv("BAO_TOKEN") == "host-token", "under the host token")
		n.Check(n.Exists(appstest.StateDir+"/openbao-snapshot-pending"), "marks OpenBao written")
	})

	t.Run("reads the delegation from a file", func(t *testing.T) {
		t.Parallel()
		n := setup(t)
		n.Write("/home/op/ingot-proof.txt", "proof-from-file\n")
		status := n.Status(func() { Main(n.Host, []string{"/home/op/ingot-proof.txt"}) })
		n.Check(status == 0, "succeeds")
		v, _ := n.Get("ingot", "hilt_proof")
		n.Check(v == "proof-from-file", "stores the file's delegation, got %q", v)
	})

	t.Run("starts a snapshot where the node takes backups", func(t *testing.T) {
		t.Parallel()
		n := appstest.New(t, strings.Replace(appstest.DefaultEnv, "FILONE_TAKES_BACKUPS=false", "FILONE_TAKES_BACKUPS=true", 1))
		n.Put("ingot", "did", "did:key:zingot")
		n.Stdin = strings.NewReader("p")
		status := n.Status(func() { Main(n.Host, []string{"-"}) })
		n.Check(status == 0, "succeeds")
		n.Check(n.Run.Ran("systemctl start --no-block filone-openbao-snapshot.service"), "starts the snapshot")
		n.Check(n.Said("  OpenBao changed since its last snapshot; starting one\n  stored."), "before it says it stored the proof")
	})

	t.Run("prints a blank key and goes on when Ingot has no DID", func(t *testing.T) {
		t.Parallel()
		n := appstest.New(t, appstest.DefaultEnv)
		n.Put("ingot", "identity_pem", "PEM-ingot")
		n.Stdin = strings.NewReader("p")
		status := n.Status(func() { Main(n.Host, []string{"-"}) })
		n.Check(status == 0, "succeeds, as the echo around the failed substitution does")
		n.Check(n.Err.String() == "ERROR: OpenBao has no filone/ingot#did\n", "says the DID is missing")
		n.Check(n.Said("  Ingot: did:web:ingot.example.test (key: )\n"), "with a blank key")
		v, _ := n.Get("ingot", "hilt_proof")
		n.Check(v == "p", "stores the proof")
	})

	for _, tc := range []struct {
		name   string
		args   []string
		stdin  string
		prep   func(n *appstest.Node)
		stderr string
	}{
		{name: "refuses no argument", args: nil,
			stderr: "store-hilt-proof.sh: line 17: 1: usage: store-hilt-proof.sh <file>   (- for stdin)\n"},
		{name: "refuses an empty argument", args: []string{""},
			stderr: "store-hilt-proof.sh: line 17: 1: usage: store-hilt-proof.sh <file>   (- for stdin)\n"},
		{name: "refuses a sealed OpenBao", args: []string{"-"}, stdin: "p",
			prep:   func(n *appstest.Node) { n.Sealed = true },
			stderr: "ERROR: OpenBao is sealed; run provision-platform.sh first\n"},
		{name: "refuses a file it cannot read", args: []string{"/home/op/missing.txt"},
			stderr: "ERROR: cannot read /home/op/missing.txt\n"},
		{name: "refuses input that holds only whitespace", args: []string{"-"}, stdin: " \n\t\n",
			stderr: "ERROR: - holds no delegation\n"},
		{name: "refuses an empty file", args: []string{"/home/op/empty.txt"},
			prep:   func(n *appstest.Node) { n.Write("/home/op/empty.txt", "") },
			stderr: "ERROR: /home/op/empty.txt holds no delegation\n"},
		{name: "fails when OpenBao refuses the write", args: []string{"-"}, stdin: "p",
			prep: func(n *appstest.Node) {
				n.Run.OnFunc(func(c sys.Cmd) sys.Result {
					if systest.Contains(c.Argv, "patch") {
						return systest.Fail(2, "permission denied\n")
					}
					return n.Run.Default(c)
				}, "docker", "exec")
			},
			stderr: "permission denied\nERROR: could not write filone/ingot#hilt_proof\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			n := setup(t)
			if tc.prep != nil {
				tc.prep(n)
			}
			n.Stdin = strings.NewReader(tc.stdin)
			status := n.Status(func() { Main(n.Host, tc.args) })
			n.Check(status == 1, "exits 1, got %d", status)
			n.Check(n.Err.String() == tc.stderr, "says why on stderr: got %q", n.Err.String())
			_, stored := n.Get("ingot", "hilt_proof")
			n.Check(!stored, "stores nothing")
			n.Check(!n.Exists(appstest.StateDir+"/openbao-snapshot-pending"), "marks nothing written")
		})
	}
}
