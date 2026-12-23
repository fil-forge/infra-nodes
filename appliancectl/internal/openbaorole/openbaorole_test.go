package openbaorole

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

// cluster is a node with machines a and b, at documentation addresses (RFC
// 5737), as the commands on one of them see it. Its docker, curl and systemctl
// change it the way the real ones would. The fields a case does not set are a
// healthy node.
type cluster struct {
	t    *testing.T
	own  string
	root string
	host *node.Host
	out  bytes.Buffer

	calls []string // every call that changes something, in order

	leader  string          // the machine whose OpenBao is active, or ""
	votes   map[string]bool // by machine; one that is missing is not in the configuration
	address map[string]string
	running bool // this machine's OpenBao container
	sealed  bool
	token   string // what OpenBao accepts; "" is any

	// What goes wrong.
	writesFindLeader bool     // a write is answered though this machine does not lead
	staysSealed      bool     // a restart that cannot read peers.json
	keepsConfig      bool     // a restart that ignores what peers.json says
	runsAs           string   // the id OpenBao runs under
	promoteFails     string   // what raft promote fails with, though it applies
	stuck            bool     // autopilot applies no change
	stuckDemote      bool     // autopilot applies no demotion
	unhealthy        bool     // autopilot's word on machine b
	stepDowns        []string // who leads after each step-down; "refused" fails. b by default
	peerDown         bool     // the other machine's API does not answer
	follows          string   // the leader_address this machine's OpenBao gives
	joinFails        bool
	mountedStore     bool // control/openbao is a mount point
	copyFails        bool
	roleEnforced     bool
	timersOff        bool
}

const aside = "openbao-before-rejoin-20261218T120000Z"

func newCluster(t *testing.T, own string) *cluster {
	c := &cluster{t: t, own: own, root: t.TempDir(), running: true,
		votes:   map[string]bool{"a": true, "b": false},
		address: map[string]string{"a": "192.0.2.10:8201", "b": "192.0.2.20:8201"},
	}
	c.runsAs = c.id(own)
	c.write("etc/fil-one/bao-token", "host-token\n")
	c.write("etc/fil-one/seal-token", "seal-token\n")
	c.write("checkout/nodes/staging/test/node.env", "FILONE_NODE=staging/test\n")
	for letter, address := range map[string]string{"a": "192.0.2.10", "b": "192.0.2.20"} {
		c.write(c.machineFile(letter, "machine.env"), fmt.Sprintf(
			"FILONE_CONTROL_DIR=%s\nOPENBAO_NODE_ID=%s\nOPENBAO_ADDRESS=%s\n", c.path("control"), c.id(letter), address))
		c.write(c.machineFile(letter, "openbao.crt"), "certificate\n")
	}
	for _, name := range []string{"openbao.key", "openbao.crt", "peers.crt"} {
		c.write("control/openbao-tls/"+name, "pem\n")
	}
	c.write("control/openbao/raft/raft.db", "old data")

	h := node.New()
	run := h.Run
	h.Root, h.BaoToken, h.Out, h.Err = c.root, "", &c.out, &c.out
	h.Euid = func() int { return 0 }
	h.Chown = func(string, int, int) error { return nil }
	h.Sleep = func(time.Duration) {}
	h.Now = func() time.Time { return time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC) }
	h.Device = func(path string) (uint64, error) {
		switch {
		case path == "/":
			return 1, nil
		case c.mountedStore && path == c.path("control/openbao"):
			return 3, nil
		}
		return 2, nil
	}
	h.Run = func(command node.Command) node.Result {
		if command.Name == "bash" {
			return run(command) // reads the configuration
		}
		return c.answer(command)
	}
	c.host = h
	return c
}

func (c *cluster) id(letter string) string { return "filone-staging-test-" + letter }
func (c *cluster) path(name string) string { return filepath.Join(c.root, name) }
func (c *cluster) permit() string          { return c.path("control/openbao-non-voter") }
func (c *cluster) called(call string)      { c.calls = append(c.calls, call) }
func (c *cluster) machineFile(letter, name string) string {
	return "checkout/nodes/staging/test/machines/" + letter + "/" + name
}

func (c *cluster) write(name, content string) {
	c.t.Helper()
	path := c.path(name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		c.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		c.t.Fatal(err)
	}
}

// offLink takes a machine off the peer link.
func (c *cluster) offLink(letter string) {
	c.write(c.machineFile(letter, "machine.env"), "FILONE_CONTROL_DIR="+c.path("control")+"\n")
}

// voters lists machines a and b with these votes.
func (c *cluster) voters(a, b bool) { c.votes = map[string]bool{"a": a, "b": b} }

func ok(output string) node.Result { return node.Result{Stdout: output} }

func fails(code int, message string) node.Result { return node.Result{Code: code, Stderr: message} }

func (c *cluster) answer(command node.Command) node.Result {
	line := strings.Join(append([]string{filepath.Base(command.Name)}, command.Args...), " ")
	switch {
	case strings.HasPrefix(line, "docker exec "):
		_, bao, _ := strings.Cut(line, node.BaoContainer+" bao ")
		return c.bao(bao, command.Env)
	case strings.HasPrefix(line, "docker inspect -f {{.State.Running}}"):
		return ok(fmt.Sprintln(c.running))
	case line == "docker stop "+node.BaoContainer:
		c.called(line)
		c.running, c.leader = false, strings.Trim(c.leader, c.own)
		return ok("")
	case line == "docker restart "+node.BaoContainer:
		c.called(line)
		c.restart()
		return ok("")
	case strings.HasPrefix(line, "docker compose") && strings.HasSuffix(line, " up -d openbao"):
		if _, err := os.Stat(c.path("run/fil-one/gate/openbao")); err != nil {
			return fails(1, "bind source path does not exist")
		}
		c.called("start openbao")
		c.running = true
		return ok("")
	case line == "openbao-firewall.sh loaded":
		return ok("")
	case strings.HasPrefix(line, "curl "):
		return c.askPeer(line, command)
	case strings.HasPrefix(line, "systemctl is-enabled"):
		if c.timersOff || strings.HasSuffix(line, "seal-token-renew.timer") {
			return fails(1, "")
		}
		return ok("")
	case strings.HasPrefix(line, "systemctl is-active"):
		return fails(3, "")
	case strings.HasPrefix(line, "systemctl "):
		c.called(line)
		return ok("")
	case strings.HasPrefix(line, "cp -a -- "):
		c.called("copy store")
		if c.copyFails {
			return fails(1, "no space left on device")
		}
		if err := os.CopyFS(command.Args[3], os.DirFS(command.Args[2])); err != nil {
			c.t.Fatal(err)
		}
		return ok("")
	case strings.HasPrefix(line, "join-openbao.sh "):
		c.called(line)
		if c.joinFails {
			return fails(1, "")
		}
		return ok("")
	}
	c.t.Errorf("unexpected command: %s", line)
	return fails(127, "")
}

// restart is what OpenBao does with peers.json at its start: it takes the
// configuration from the file and deletes it.
func (c *cluster) restart() {
	path := c.path("control/openbao/raft/peers.json")
	content, err := os.ReadFile(path)
	if err != nil || c.staysSealed {
		return
	}
	c.called("take " + strings.TrimSpace(string(content)))
	os.Remove(path)
	if c.keepsConfig {
		c.leader = c.own
		return
	}
	var peers []struct{ ID string }
	if err := json.Unmarshal(content, &peers); err != nil {
		c.t.Error(err)
		return
	}
	c.votes = map[string]bool{c.own: true}
	if peers[0].ID == c.runsAs {
		c.leader = c.own
	}
}

func (c *cluster) configuration() string {
	var servers []map[string]any
	for _, letter := range []string{"a", "b", "c"} {
		if votes, listed := c.votes[letter]; listed {
			servers = append(servers, map[string]any{"node_id": c.id(letter), "address": c.address[letter], "voter": votes})
		}
	}
	content, _ := json.Marshal(map[string]any{"data": map[string]any{"config": map[string]any{"servers": servers}}})
	return string(content)
}

func (c *cluster) bao(args string, env []string) node.Result {
	// The calls that need no token come without one.
	switch args {
	case "status":
		if c.sealed {
			return fails(2, "")
		}
		return ok("")
	case "read -field=is_self sys/leader":
		return ok(fmt.Sprintln(c.running && c.leader == c.own))
	case "read -field=leader_address sys/leader":
		if c.follows != "" {
			return ok(c.follows)
		}
		if address, _, found := strings.Cut(c.address[c.leader], ":"); found && c.running {
			return ok("https://" + address + ":8210")
		}
		return ok("")
	}
	want := c.token
	if want == "" {
		want = "host-token"
	}
	if !slices.Contains(env, "BAO_TOKEN="+want) {
		return fails(2, "Code: 403. Errors: * permission denied")
	}
	verb, id, _ := strings.Cut(strings.TrimPrefix(args, "operator raft "), " ")
	letter := strings.TrimPrefix(id, "filone-staging-test-")
	switch {
	case args == "read -format=json sys/storage/raft/configuration":
		return ok(c.configuration())
	case args == "read -format=json sys/storage/raft/autopilot/state":
		return ok(fmt.Sprintf(`{"data":{"servers":{%q:{"healthy":%t}}}}`, c.id("b"), !c.unhealthy))
	case args == "token renew":
		c.called("renew " + strings.Join(env[1:len(env)-1], " "))
		if c.writesFindLeader {
			return ok("")
		}
		return fails(2, "local node not active")
	case verb == "promote":
		c.called("promote " + letter)
		if !c.stuck {
			c.votes[letter] = true
		}
		if c.promoteFails != "" {
			return fails(2, c.promoteFails)
		}
		return ok("")
	case verb == "demote":
		c.called("demote " + letter)
		if !c.votes[letter] {
			return fails(2, "Code: 500. Errors: * server is already a non-voter")
		}
		if !c.stuckDemote {
			c.votes[letter] = false
		}
		return ok("")
	case args == "operator step-down":
		c.called("step down")
		next := "b"
		if len(c.stepDowns) > 0 {
			next, c.stepDowns = c.stepDowns[0], c.stepDowns[1:]
		}
		if next == "refused" {
			return fails(2, "Code: 500. Errors: * step-down failed")
		}
		c.leader = next
		return ok("")
	}
	c.t.Errorf("unexpected bao %s", args)
	return fails(1, "")
}

// askPeer answers as the other machine's API, to a call that trusts only the
// certificate that machine committed.
func (c *cluster) askPeer(line string, command node.Command) node.Result {
	peer := map[string]string{"a": "b", "b": "a"}[c.own]
	address, _, _ := strings.Cut(c.address[peer], ":")
	if !strings.Contains(line, "--cacert "+c.path(c.machineFile(peer, "openbao.crt"))+" ") ||
		!strings.Contains(line, "https://"+address+":8210/v1/") {
		c.t.Errorf("asked without the peer's pin or address: %s", line)
	}
	if strings.Contains(line, "host-token") {
		c.t.Errorf("the host token is on a command line: %s", line)
	}
	switch {
	case c.peerDown:
		return fails(28, "curl: (28) Connection timed out")
	case strings.HasSuffix(line, "/sys/leader"):
		return ok(fmt.Sprintf(`{"is_self":%t}`, c.leader == peer))
	}
	header := new(bytes.Buffer)
	header.ReadFrom(command.Stdin)
	if header.String() != "X-Vault-Token: host-token\n" {
		c.t.Errorf("asked for the configuration with the header %q", header)
	}
	return ok(c.configuration())
}

func (c *cluster) run(command func(*node.Host) error) error {
	c.t.Helper()
	conf := fmt.Sprintf("FILONE_NODE=staging/test\nFILONE_CHECKOUT=%s\nFILONE_MACHINE=%s\nFILONE_ACTIVE_ROLE=%t\n",
		c.path("checkout"), c.own, c.roleEnforced)
	c.write("etc/fil-one/node.conf", conf)
	return command(c.host)
}

// refuses checks that a command failed with this in its message, after these
// calls and no other.
func (c *cluster) refuses(err error, message string, calls ...string) {
	c.t.Helper()
	if err == nil {
		c.t.Fatalf("succeeded, and should have failed with %q\n%s", message, c.out.String())
	}
	if !strings.Contains(err.Error(), message) {
		c.t.Errorf("failed with %q, not %q", err, message)
	}
	c.made(calls...)
}

func (c *cluster) succeeds(err error, message string, calls ...string) {
	c.t.Helper()
	if err != nil {
		c.t.Fatalf("failed: %v\n%s", err, c.out.String())
	}
	if !strings.Contains(c.out.String(), message) {
		c.t.Errorf("did not say %q:\n%s", message, c.out.String())
	}
	c.made(calls...)
}

func (c *cluster) made(calls ...string) {
	c.t.Helper()
	if !slices.Equal(c.calls, calls) {
		c.t.Errorf("made the calls\n  %s\nnot\n  %s", strings.Join(c.calls, "\n  "), strings.Join(calls, "\n  "))
	}
}

func (c *cluster) hasFile(path string, want bool) {
	c.t.Helper()
	if _, err := os.Stat(path); (err == nil) != want {
		c.t.Errorf("%s exists: %t, and should be %t", path, err == nil, want)
	}
}

// --- promote -----------------------------------------------------------------

const (
	renew      = "renew BAO_CLIENT_TIMEOUT=40s BAO_MAX_RETRIES=0"
	restart    = "docker restart filone-openbao"
	takesPeers = `take [{"id":"filone-staging-test-b","address":"192.0.2.20:8201","non_voter":false}]`
)

func TestPromoteRefuses(t *testing.T) {
	for name, test := range map[string]struct {
		change  func(*cluster)
		message string
		calls   []string
	}{
		"a machine off the peer link": {func(c *cluster) { c.offLink("b") }, "this machine is not on the OpenBao peer link", nil},
		"a sealed OpenBao":            {func(c *cluster) { c.sealed = true }, "OpenBao is not running unsealed", nil},
		"a machine the configuration does not list": {func(c *cluster) { delete(c.votes, "b") },
			"does not list filone-staging-test-b", nil},
		"a machine listed at another address": {func(c *cluster) { c.address["b"] = "192.0.2.99:8201" },
			"at 192.0.2.99:8201, and", nil},
		"a leader that answers a write": {func(c *cluster) { c.writesFindLeader = true },
			"run 'appliancectl openbao switchover' there", []string{renew}},
		"a lapsed host token": {func(c *cluster) { c.token = "another" }, "A token that lapsed", nil},
		"a machine that was replaced": {func(c *cluster) { c.roleEnforced, c.running, c.leader = true, false, "a" },
			"appliancectl openbao rejoin a", nil},
		"a replaced machine whose peer votes and has yet to lead": {func(c *cluster) { c.roleEnforced, c.running = true, false },
			"appliancectl openbao rejoin a", nil},
		"an OpenBao that cannot read peers.json": {func(c *cluster) { c.staysSealed = true },
			"OpenBao has not taken", []string{renew, restart}},
		"an OpenBao that runs under another id": {func(c *cluster) { c.runsAs = "other" },
			"does not lead as the only voter", []string{renew, restart, takesPeers}},
		"an OpenBao that leads with another voter listed": {func(c *cluster) { c.keepsConfig = true },
			"does not lead as the only voter", []string{renew, restart, takesPeers}},
		"a host policy that predates promotions": {func(c *cluster) { c.promoteFails = "Code: 403. Errors: * permission denied" },
			"provision-host-token.sh", []string{renew, restart, takesPeers, "promote b"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t, "b")
			test.change(c)
			c.refuses(c.run(Promote), test.message, test.calls...)
		})
	}
}

func TestPromote(t *testing.T) {
	const leads = "machine b leads the node's OpenBao as its only voter"
	all := []string{renew, restart, takesPeers, "promote b"}
	for name, test := range map[string]struct {
		change func(*cluster)
		says   string
		calls  []string
	}{
		"a standby whose leader is lost":                  {func(*cluster) {}, leads, all},
		"a voter left part-way through a switchover":      {func(c *cluster) { c.voters(true, true) }, leads, all},
		"the only voter, which does not lead":             {func(c *cluster) { c.voters(false, true) }, leads, all},
		"a machine that leads already skips to autopilot": {func(c *cluster) { c.voters(false, true); c.leader = "b" }, "[2/5] to [4/5] Skipped", []string{"promote b"}},
		"a voter in autopilot's record already": {func(c *cluster) { c.promoteFails = "Code: 500. Errors: * server is not a non-voter" },
			"it is one already", all},
		"a promotion a reboot cut short": {func(c *cluster) { c.roleEnforced, c.running, c.peerDown = true, false, true },
			"starting it", append([]string{"start openbao"}, all...)},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t, "b")
			test.change(c)
			c.succeeds(c.run(Promote), test.says, test.calls...)
		})
	}
}

func TestPromoteIgnoresAnotherTokenInTheEnvironment(t *testing.T) {
	c := newCluster(t, "b")
	c.host.BaoToken = "root-token"
	c.succeeds(c.run(Promote), "machine b leads", renew, restart, takesPeers, "promote b")
}

func TestPromoteTakesThePermitAwayBeforeTheRestart(t *testing.T) {
	c := newCluster(t, "b")
	c.write("control/openbao-non-voter", "")
	run := c.host.Run
	c.host.Run = func(command node.Command) node.Result {
		if command.Args[0] == "restart" {
			c.hasFile(c.permit(), false)
		}
		return run(command)
	}
	c.succeeds(c.run(Promote), "may no longer start without the active role", renew, restart, takesPeers, "promote b")
	c.hasFile(c.permit(), false)
}

func TestPromoteGivesPeersFileTheRaftDirectorysOwnerAndNobodyElse(t *testing.T) {
	c := newCluster(t, "b")
	c.staysSealed = true // leaves the file
	var owned []string
	c.host.Chown = func(path string, uid, gid int) error {
		if uid == os.Getuid() && strings.Contains(path, "peers.json") {
			owned = append(owned, path)
		}
		return nil
	}
	_ = c.run(Promote)
	info, err := os.Stat(c.path("control/openbao/raft/peers.json"))
	if err != nil || info.Mode().Perm() != 0o600 || len(owned) != 1 {
		t.Errorf("stat: %v %v, set the owner of %q", info, err, owned)
	}
}

// --- switchover --------------------------------------------------------------

func (c *cluster) switchover(token string, args ...string) error {
	return c.run(func(h *node.Host) error {
		return Switchover(h, args, func() (string, error) { return token, nil })
	})
}

func newSwitchover(t *testing.T) *cluster {
	c := newCluster(t, "a")
	c.leader, c.token = "a", "root-token"
	return c
}

func TestSwitchoverRefusesItsArguments(t *testing.T) {
	for message, args := range map[string][]string{
		"pass the letter of the machine to hand over to":  {},
		"pass the letter of the machine to hand over to,": {"b", "b"},
		"the machine to hand over to is 'B'":              {"B"},
		"the machine to hand over to is 'bc'":             {"bc"},
		"this is machine a":                               {"a"},
	} {
		t.Run(message, func(t *testing.T) {
			c := newSwitchover(t)
			c.refuses(c.switchover("root-token", args...), message)
		})
	}
}

func TestSwitchoverRefuses(t *testing.T) {
	for name, test := range map[string]struct {
		change  func(*cluster)
		message string
		calls   []string
	}{
		"this machine off the peer link":     {func(c *cluster) { c.offLink("a") }, "this machine is not on the OpenBao peer link", nil},
		"machine b off the peer link":        {func(c *cluster) { c.offLink("b") }, "machine b is not on the peer link", nil},
		"a token OpenBao refuses":            {func(c *cluster) { c.token = "another" }, "could not read the Raft configuration with that token", nil},
		"machine b not in the configuration": {func(c *cluster) { delete(c.votes, "b") }, "join-openbao.sh on machine b", nil},
		"neither machine active":             {func(c *cluster) { c.leader = "" }, "neither this machine nor machine b is the active OpenBao", nil},
		"machine b not healthy":              {func(c *cluster) { c.unhealthy = true }, "does not report filone-staging-test-b as healthy", nil},
		"a promote that never applies":       {func(c *cluster) { c.stuck = true }, "machine b is still a non-voter", []string{"promote b"}},
		"a leadership taken back every time": {func(c *cluster) { c.stepDowns = []string{"a", "a", "a", "a"} },
			"Machine b is a\n       non-voter again", []string{"promote b", "step down", "step down", "step down", "demote b"}},
		"a leadership taken back, and a machine b that stays a voter": {func(c *cluster) { c.stepDowns, c.stuckDemote = []string{"a", "a", "a"}, true },
			"bao operator raft demote filone-staging-test-b", []string{"promote b", "step down", "step down", "step down", "demote b"}},
		"a step-down OpenBao refuses": {func(c *cluster) { c.stepDowns = []string{"refused"} },
			"the node has two voters. Run this again", []string{"promote b", "step down"}},
		"no machine active after the step-down": {func(c *cluster) { c.stepDowns = []string{""} },
			"no machine became active after the step-down", []string{"promote b", "step down"}},
		"a demote of this machine that never applies": {func(c *cluster) { c.stuckDemote = true },
			"this machine is still a voter, so the node has two voters", []string{"promote b", "step down", "demote a"}},
		"a third member that votes": {func(c *cluster) { c.votes["c"] = true },
			"the Raft voters are 'filone-staging-test-b filone-staging-test-c'", []string{"promote b", "step down", "demote a"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newSwitchover(t)
			test.change(c)
			c.refuses(c.switchover("root-token", "b"), test.message, test.calls...)
		})
	}
}

func TestSwitchoverRefusesAnEmptyToken(t *testing.T) {
	c := newSwitchover(t)
	c.refuses(c.switchover("", "b"), "no root token given")
}

func TestSwitchover(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*cluster)
		calls  []string
	}{
		"a switchover": {func(*cluster) {}, []string{"promote b", "step down", "demote a"}},
		"a promote refused as done already": {func(c *cluster) { c.promoteFails = "Code: 500. Errors: * server is not a non-voter" },
			[]string{"promote b", "step down", "demote a"}},
		"machine b a voter already":     {func(c *cluster) { c.voters(true, true) }, []string{"step down", "demote a"}},
		"machine b active already":      {func(c *cluster) { c.voters(true, true); c.leader = "b" }, []string{"demote a"}},
		"a switchover that is complete": {func(c *cluster) { c.voters(false, true); c.leader = "b" }, nil},
		"a leadership taken back once": {func(c *cluster) { c.stepDowns = []string{"a"} },
			[]string{"promote b", "step down", "step down", "demote a"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newSwitchover(t)
			test.change(c)
			c.succeeds(c.switchover("root-token", "b"), "machine b leads the node's OpenBao as its only voter", test.calls...)
			c.hasFile(c.permit(), true)
			if c.votes["a"] || !c.votes["b"] {
				t.Errorf("the votes are %v", c.votes)
			}
		})
	}
}

// --- rejoin ------------------------------------------------------------------

func (c *cluster) rejoin(args ...string) error {
	return c.run(func(h *node.Host) error { return Rejoin(h, args) })
}

// newRejoin is the machine that led before: its OpenBao runs on its old store
// and does not lead, and machine b leads.
func newRejoin(t *testing.T) *cluster {
	c := newCluster(t, "a")
	c.leader, c.follows = "b", "https://192.0.2.99:8210"
	return c
}

var emptied = []string{
	"systemctl disable --now filone-reconcile.timer",
	"systemctl disable --now filone-openbao-snapshot.timer",
	"systemctl stop filone-openbao-snapshot.service",
	"systemctl stop filone-reconcile.service",
	"docker stop filone-openbao",
}

func TestRejoinRefusesAndChangesNothing(t *testing.T) {
	for name, test := range map[string]struct {
		args    []string
		change  func(*cluster)
		message string
	}{
		"no letter":                   {nil, nil, "pass the letter of the machine to join"},
		"an upper-case letter":        {[]string{"B"}, nil, "pass its letter"},
		"two letters":                 {[]string{"bb"}, nil, "pass its letter"},
		"this machine":                {[]string{"a"}, nil, "this is machine a"},
		"a machine off the peer link": {[]string{"b"}, func(c *cluster) { c.offLink("a") }, "this machine is not on the OpenBao peer link"},
		"a node id without the letter": {[]string{"b"}, func(c *cluster) {
			c.write(c.machineFile("a", "machine.env"), "FILONE_CONTROL_DIR="+c.path("control")+
				"\nOPENBAO_NODE_ID=filone-staging-test\nOPENBAO_ADDRESS=192.0.2.10\n")
		}, "in machines/a/machine.env"},
		"an OpenBao that leads here":     {[]string{"b"}, func(c *cluster) { c.leader = "a" }, "docker stop filone-openbao"},
		"a machine to join off the link": {[]string{"b"}, func(c *cluster) { c.offLink("b") }, "machine b is not on the peer link"},
		"a machine to join without a pin": {[]string{"b"}, func(c *cluster) {
			os.Remove(c.path(c.machineFile("b", "openbao.crt")))
		}, "machine b has no committed certificate"},
		"a machine to join that does not lead":   {[]string{"b"}, func(c *cluster) { c.leader = "" }, "does not answer as the leader"},
		"a machine to join that does not answer": {[]string{"b"}, func(c *cluster) { c.peerDown = true }, "does not answer as the leader"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newRejoin(t)
			if test.change != nil {
				test.change(c)
			}
			c.refuses(c.rejoin(test.args...), test.message)
			c.hasFile(c.path("control/openbao/raft/raft.db"), true)
		})
	}
}

func TestRejoinMovesTheStoreAsideAndJoins(t *testing.T) {
	for name, mounted := range map[string]bool{"a plain directory": false, "a mount point": true} {
		t.Run(name, func(t *testing.T) {
			c := newRejoin(t)
			c.mountedStore = mounted
			c.write("control/openbao-non-voter", "")
			calls := slices.Clone(emptied)
			if mounted {
				calls = append(calls, "copy store")
			}
			c.succeeds(c.rejoin("b"), "Still disabled: filone-reconcile.timer filone-openbao-snapshot.timer.",
				append(calls, "join-openbao.sh b")...)
			c.hasFile(c.path("control/"+aside+"/raft/raft.db"), true)
			c.hasFile(c.path("control/openbao"), true)
			c.hasFile(c.path("control/openbao/raft"), false)
			c.hasFile(c.permit(), false)
			if !strings.Contains(c.out.String(), "The old store is in "+c.path("control/"+aside)) {
				t.Errorf("did not say where the old store is:\n%s", c.out.String())
			}
		})
	}
}

func TestRejoinKeepsAStoreItCannotCopy(t *testing.T) {
	c := newRejoin(t)
	c.mountedStore, c.copyFails = true, true
	c.refuses(c.rejoin("b"), "no space left", append(slices.Clone(emptied), "copy store")...)
	c.hasFile(c.path("control/openbao/raft/raft.db"), true)
	c.hasFile(c.path("control/"+aside), false)
}

func TestRejoinOnAnEmptyStoreMovesNothing(t *testing.T) {
	c := newRejoin(t)
	c.running, c.timersOff = false, true
	os.RemoveAll(c.path("control/openbao/raft"))
	c.succeeds(c.rejoin("b"), "the store is empty", "systemctl stop filone-openbao-snapshot.service",
		"systemctl stop filone-reconcile.service", "join-openbao.sh b")
	c.hasFile(c.path("control/"+aside), false)
}

func TestRejoinOfAMachineThatFollowsTheLeaderOnlyJoinsAgain(t *testing.T) {
	c := newRejoin(t)
	c.follows = "https://192.0.2.20:8210"
	c.succeeds(c.rejoin("b"), "Skipped", "join-openbao.sh b")
	c.hasFile(c.path("control/openbao/raft/raft.db"), true)
}

func TestRejoinSaysWhereTheOldStoreIsWhenTheJoinFails(t *testing.T) {
	c := newRejoin(t)
	c.joinFails = true
	c.refuses(c.rejoin("b"), "The old store is in "+c.path("control/"+aside), append(slices.Clone(emptied), "join-openbao.sh b")...)
	c.hasFile(c.path("control/"+aside+"/raft/raft.db"), true)
}
