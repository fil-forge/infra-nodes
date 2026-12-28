package openbaorole

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
	"github.com/fil-forge/infra-nodes/appliancectl/internal/testcert"
)

// cluster is a node with machines a and b, at documentation addresses (RFC
// 5737), as the commands on one of them see it. Its Docker, its systemd and the
// OpenBao API of each machine change it the way the real ones would. The fields a
// case does not set are a healthy node.
type cluster struct {
	t    *testing.T
	own  string
	root string
	host *node.Host
	out  bytes.Buffer

	mutex sync.Mutex // the APIs answer on goroutines of their own
	calls []string   // every call that changes something, in order

	leader  string          // the machine whose OpenBao is active, or ""
	votes   map[string]bool // by machine; one that is missing is not in the configuration
	address map[string]string
	stray   string // the id of a member no machine has
	running bool   // this machine's OpenBao container
	sealed  bool
	token   string // what OpenBao accepts; "" is any

	// What goes wrong.
	writesFindLeader bool     // a write is answered though this machine does not lead
	staysSealed      bool     // a restart that cannot read peers.json
	keepsConfig      bool     // a restart that ignores what peers.json says
	runsAs           string   // the id OpenBao runs under
	promoteFails     string   // the status and error raft promote fails with, though it applies
	stuck            bool     // autopilot applies no change
	stuckDemote      bool     // autopilot applies no demotion
	unhealthy        bool     // autopilot's word on machine b
	stepDowns        []string // who leads after each step-down; "refused" fails. b by default
	writesHang       bool     // a write waits for a frozen leader
	peerDown         bool     // the other machine's API does not answer
	follows          string   // the leader_address this machine's OpenBao gives
	joinFails        bool
	mountedStore     bool // control/openbao is a mount point
	copyFails        bool
	roleEnforced     bool
	timersOff        bool
	disableFails     bool
	enabled          map[string]bool // timers that are on, where they are off by default
	disabled         map[string]bool // the timers this machine's systemd was told to disable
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
	}
	peer := map[string]string{"a": "b", "b": "a"}[own]
	c.write(c.machineFile(own, "openbao.crt"), "certificate\n")
	ownAPI := httptest.NewServer(http.HandlerFunc(c.bao))
	peerAPI := httptest.NewUnstartedServer(http.HandlerFunc(c.peerBao))
	certificate, pin, err := testcert.New(strings.TrimSuffix(c.address[peer], ":8201"))
	if err != nil {
		t.Fatal(err)
	}
	c.write(c.machineFile(peer, "openbao.crt"), pin)
	peerAPI.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}}
	peerAPI.StartTLS()
	t.Cleanup(ownAPI.Close)
	t.Cleanup(peerAPI.Close)
	for _, name := range []string{"openbao.key", "openbao.crt", "peers.crt"} {
		c.write("control/openbao-tls/"+name, "pem\n")
	}
	c.write("control/openbao/raft/raft.db", "old data")

	h := node.New()
	run := h.Run
	h.Docker, h.Systemd = docker{cluster: c}, systemd{c}
	peerAddress := strings.TrimSuffix(c.address[peer], "8201") + node.OpenBaoAPIPort
	h.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		var api *httptest.Server
		switch {
		case network == "unix" && address == c.path("run/fil-one/bao/api.sock") && c.running:
			api = ownAPI
		case network == "tcp" && address == peerAddress && !c.peerDown:
			api = peerAPI
		default:
			return nil, fmt.Errorf("%s %s does not answer", network, address)
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", api.Listener.Addr().String())
	}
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

func (c *cluster) called(call string) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.calls = append(c.calls, call)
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
	case strings.HasPrefix(line, "docker compose") && strings.HasSuffix(line, " up -d openbao"):
		if _, err := os.Stat(c.path("run/fil-one/gate/openbao")); err != nil {
			return fails(1, "bind source path does not exist")
		}
		c.called("start openbao")
		c.running = true
		return ok("")
	case line == "openbao-firewall.sh loaded":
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

// docker answers what the OpenBao commands ask; a call of another command
// panics.
type docker struct {
	node.Docker
	*cluster
}

func (d docker) IsRunning(string) (bool, error) { return d.running, nil }

func (d docker) MountSources(container string) ([]string, error) {
	d.t.Errorf("asked for the mounts of %s", container)
	return nil, nil
}

func (d docker) Stop(container string) error {
	d.called("docker stop " + container)
	d.running, d.leader = false, strings.Trim(d.leader, d.own)
	return nil
}

func (d docker) Restart(container string) error {
	d.called("docker restart " + container)
	d.restart()
	return nil
}

func (d docker) Remove(container string) error {
	d.t.Errorf("removed %s", container)
	return nil
}

func (d docker) ListProject(project string) ([]string, error) {
	d.t.Errorf("listed %s", project)
	return nil, nil
}

func (d docker) ListRunning() ([]string, error) {
	d.t.Error("listed the running containers")
	return nil, nil
}

type systemd struct{ *cluster }

func (s systemd) change(call string) error {
	s.called("systemctl " + call)
	return nil
}

func (s systemd) Start(unit string) error               { return s.change("start " + unit) }
func (s systemd) StartWithoutWaiting(unit string) error { return s.change("start --no-block " + unit) }
func (s systemd) Stop(units ...string) error {
	return s.change("stop " + strings.Join(units, " "))
}
func (s systemd) DisableNow(unit string) error {
	if s.disableFails {
		return errors.New("access denied")
	}
	if s.disabled == nil {
		s.cluster.disabled = map[string]bool{}
	}
	s.disabled[unit] = true
	return s.change("disable --now " + unit)
}
func (s systemd) EnableNow(unit string) error { return s.change("enable --now " + unit) }
func (s systemd) IsActive(string) bool        { return false }
func (s systemd) ActiveState(unit string) string {
	s.t.Errorf("asked for the state of %s", unit)
	return ""
}
func (s systemd) IsEnabled(unit string) bool {
	return !s.timersOff && !s.disabled[unit] && (unit != "filone-seal-token-renew.timer" || s.enabled[unit])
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
	if c.stray != "" {
		servers = append(servers, map[string]any{"node_id": c.stray, "address": "192.0.2.10:8201", "voter": false})
	}
	content, _ := json.Marshal(map[string]any{"data": map[string]any{"config": map[string]any{"servers": servers}}})
	return string(content)
}

// refuse answers a request with a status and an error, such as "403 denied".
func refuse(w http.ResponseWriter, refusal string) {
	code, message, _ := strings.Cut(refusal, " ")
	status, _ := strconv.Atoi(code)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string][]string{"errors": {message}})
}

const hostToken = "host-token"

// bao is this machine's OpenBao API.
func (c *cluster) bao(w http.ResponseWriter, r *http.Request) {
	call, token := r.Method+" "+r.URL.Path, r.Header.Get("X-Vault-Token")
	switch call {
	case "GET /v1/sys/seal-status":
		fmt.Fprintf(w, `{"sealed":%t}`, c.sealed)
		return
	case "GET /v1/sys/leader":
		address := c.follows
		if host, _, found := strings.Cut(c.address[c.leader], ":"); found && address == "" {
			address = "https://" + host + ":8210"
		}
		fmt.Fprintf(w, `{"is_self":%t,"leader_address":%q}`, c.leader == c.own, address)
		return
	}
	want := c.token
	if want == "" {
		want = hostToken
	}
	if token != want {
		refuse(w, "403 permission denied")
		return
	}
	var body struct {
		ServerID string `json:"server_id"`
	}
	if r.Method == http.MethodPut {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	letter := strings.TrimPrefix(body.ServerID, "filone-staging-test-")
	switch call {
	case "GET /v1/sys/storage/raft/configuration":
		fmt.Fprint(w, c.configuration())
	case "GET /v1/sys/storage/raft/autopilot/state":
		fmt.Fprintf(w, `{"data":{"servers":{%q:{"healthy":%t}}}}`, c.id("b"), !c.unhealthy)
	case "PUT /v1/auth/token/renew-self":
		c.called(renew)
		switch {
		case c.writesHang:
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
				c.t.Error("the write waited for a leader past its limit")
			}
		case c.writesFindLeader:
			fmt.Fprint(w, `{"auth":{}}`)
		default:
			refuse(w, "500 local node not active but active cluster node not found")
		}
	case "PUT /v1/sys/storage/raft/promote":
		c.called("promote " + letter)
		if !c.stuck {
			c.votes[letter] = true
		}
		if c.promoteFails != "" {
			refuse(w, c.promoteFails)
		}
	case "PUT /v1/sys/storage/raft/demote":
		c.called("demote " + letter)
		if !c.votes[letter] {
			refuse(w, "500 server is already a non-voter")
			return
		}
		if !c.stuckDemote {
			c.votes[letter] = false
		}
	case "PUT /v1/sys/step-down":
		c.called("step down")
		next := "b"
		if len(c.stepDowns) > 0 {
			next, c.stepDowns = c.stepDowns[0], c.stepDowns[1:]
		}
		if next == "refused" {
			refuse(w, "500 step-down failed")
			return
		}
		c.leader = next
		w.WriteHeader(http.StatusNoContent)
	default:
		c.t.Errorf("unexpected request: %s", call)
		refuse(w, "404 no handler")
	}
}

// peerBao is the other machine's OpenBao API.
func (c *cluster) peerBao(w http.ResponseWriter, r *http.Request) {
	peer := map[string]string{"a": "b", "b": "a"}[c.own]
	token := r.Header.Get("X-Vault-Token")
	switch r.Method + " " + r.URL.Path {
	case "GET /v1/sys/leader":
		if token != "" {
			c.t.Error("sent a token with a question that needs none")
		}
		fmt.Fprintf(w, `{"is_self":%t}`, c.leader == peer)
	case "GET /v1/sys/storage/raft/configuration":
		if token != hostToken {
			c.t.Error("asked for the configuration without the host token")
		}
		fmt.Fprint(w, c.configuration())
	default:
		c.t.Errorf("unexpected request to the peer: %s %s", r.Method, r.URL.Path)
	}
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
	c.mutex.Lock()
	defer c.mutex.Unlock()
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
	renew      = "renew"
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
		"a host policy that predates promotions": {func(c *cluster) { c.promoteFails = "403 permission denied" },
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
		"a voter in autopilot's record already": {func(c *cluster) { c.promoteFails = "500 server is not a non-voter" },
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

func TestPromoteGivesUpOnALeaderThatHoldsTheWrite(t *testing.T) {
	limit := leaderProbeTimeout
	leaderProbeTimeout = 50 * time.Millisecond
	t.Cleanup(func() { leaderProbeTimeout = limit })
	if limit != 40*time.Second {
		t.Errorf("the limit is %s", limit)
	}
	c := newCluster(t, "b")
	c.writesHang = true
	c.succeeds(c.run(Promote), "none within 50ms", renew, restart, takesPeers, "promote b")
}

// checkedRestart looks at the machine just before a container restarts.
type checkedRestart struct {
	node.Docker
	look func()
}

func (d checkedRestart) Restart(container string) error {
	d.look()
	return d.Docker.Restart(container)
}

func TestPromoteTakesThePermitAwayBeforeTheRestart(t *testing.T) {
	c := newCluster(t, "b")
	c.write("control/openbao-non-voter", "")
	c.host.Docker = checkedRestart{c.host.Docker, func() { c.hasFile(c.permit(), false) }}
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
		"a third member that votes": {func(c *cluster) {
			c.votes["c"], c.address["c"] = true, "192.0.2.30:8201"
			c.write(c.machineFile("c", "machine.env"), "OPENBAO_NODE_ID="+c.id("c")+"\nOPENBAO_ADDRESS=192.0.2.30\n")
		},
			"the Raft voters are 'filone-staging-test-b filone-staging-test-c'", []string{"promote b", "step down", "demote a"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newSwitchover(t)
			test.change(c)
			c.refuses(c.switchover("root-token", "b"), test.message, test.calls...)
		})
	}
}

// unwrap is an error message on one line.
func unwrap(err error) string { return strings.Join(strings.Fields(fmt.Sprint(err)), " ") }

// Two voters need each other for a quorum, so no restart brings a leader back.
func TestSwitchoverNamesPromoteWhenTheOtherVoterDoesNotAnswer(t *testing.T) {
	c := newSwitchover(t)
	c.voters(true, true)
	c.leader, c.peerDown = "", true
	err := c.switchover("root-token", "b")
	c.refuses(err, "neither this machine nor machine b is the active OpenBao")
	for _, want := range []string{"no quorum", "no restart here brings a leader back",
		"Once you know that machine b's OpenBao is stopped and stays stopped, run 'appliancectl openbao promote' on this machine",
		"Machine b then needs a rejoin."} {
		if !strings.Contains(unwrap(err), want) {
			t.Errorf("does not say %q", want)
		}
	}
	if strings.Contains(err.Error(), "docker restart") {
		t.Error("advises a restart, which cannot help")
	}
	if t.Failed() {
		t.Logf("it says:\n%v", err)
	}
}

func TestSwitchoverDoesNotNamePromoteForAMachineThatDoesNotVote(t *testing.T) {
	c := newSwitchover(t)
	c.leader, c.peerDown = "", true
	err := c.switchover("root-token", "b")
	c.refuses(err, "docker restart")
	if strings.Contains(err.Error(), "openbao promote") {
		t.Errorf("names promote: %v", err)
	}
}

// The rare state in which both machines answer: promoting next to one that runs
// gives the node two stores.
func TestSwitchoverDoesNotNamePromoteWhileTheOtherVoterAnswers(t *testing.T) {
	c := newSwitchover(t)
	c.voters(true, true)
	c.leader = ""
	c.refuses(c.switchover("root-token", "b"), "docker restart")
	if err := c.switchover("root-token", "b"); strings.Contains(err.Error(), "openbao promote") {
		t.Errorf("names promote: %v", err)
	}
}

func TestPromoteSaysWhichMachineMustNotStart(t *testing.T) {
	for name, test := range map[string]struct {
		own, other string
		a, b       bool // the votes
	}{
		"a non-voter whose leader is lost":              {"b", "a", true, false},
		"the machine that led, with the other one gone": {"a", "b", true, true},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t, test.own)
			c.voters(test.a, test.b)
			c.peerDown = true
			if err := c.run(Promote); err != nil {
				t.Fatal(err)
			}
			said := strings.Join(strings.Fields(c.out.String()), " ")
			want := fmt.Sprintf("Machine %[1]s must not start OpenBao on its old store. If it led before, it would take leadership back "+
				"and serve what it held when it stopped. 'appliancectl openbao rejoin %[2]s' on machine %[1]s brings it back as a non-voter.",
				test.other, test.own)
			if !strings.Contains(said, want) || strings.Contains(said, "The machine that led before") {
				t.Errorf("does not say %q:\n%s", want, c.out.String())
			}
		})
	}
}

// The machine that led, left as one of two voters with the other one gone.
func TestPromoteRecoversOneOfTwoVoters(t *testing.T) {
	c := newCluster(t, "a")
	c.voters(true, true)
	c.peerDown = true
	c.promoteFails = "500 server is not a non-voter"
	c.succeeds(c.run(Promote), "machine a leads the node's OpenBao as its only voter",
		renew, restart, `take [{"id":"filone-staging-test-a","address":"192.0.2.10:8201","non_voter":false}]`, "promote a")
}

// A voter sends its votes and log entries to the address a member is recorded
// at. At a loopback address they reach itself, and with two voters neither leads.
func TestSwitchoverRefusesAMemberRecordedAtAnotherAddress(t *testing.T) {
	const (
		ownEntry = "lists filone-staging-test-a at 127.0.0.1:8201, and machines/a/machine.env puts it at 192.0.2.10:8201"
		ownFix   = "promote machine b with 'appliancectl openbao promote' unless it leads already, and run 'appliancectl openbao rejoin b' here"
		bEntry   = "lists filone-staging-test-b at 192.0.2.99:8201, and machines/b/machine.env puts it at 192.0.2.20:8201"
		bFix     = "run 'appliancectl openbao rejoin a' there"
	)
	for name, test := range map[string]struct {
		change    func(*cluster)
		says      []string
		saysNever string
	}{
		"this machine at a loopback address": {func(c *cluster) { c.address["a"] = "127.0.0.1:8201" }, []string{ownEntry, ownFix}, bEntry},
		"machine b":                          {func(c *cluster) { c.address["b"] = "192.0.2.99:8201" }, []string{bEntry, bFix}, ownEntry},
		// A promotion of machine b needs its own entry right.
		"both, of which machine b rejoins first": {func(c *cluster) { c.address["a"], c.address["b"] = "127.0.0.1:8201", "192.0.2.99:8201" },
			[]string{bEntry, bFix}, ownFix},
		"a member no machine has the id of": {func(c *cluster) { c.stray = "filone-staging-test" },
			[]string{"lists filone-staging-test at 192.0.2.10:8201, and no machine.env"}, ownEntry},
		"this machine, after a switchover left two voters and no leader": {func(c *cluster) {
			c.voters(true, true)
			c.leader, c.address["a"] = "", "127.0.0.1:8201"
		}, []string{ownEntry, ownFix}, "docker restart"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newSwitchover(t)
			test.change(c)
			err := c.switchover("root-token", "b")
			c.refuses(err, "Nothing was changed")
			for _, want := range test.says {
				if !strings.Contains(unwrap(err), want) {
					t.Errorf("does not say %q:\n%v", want, err)
				}
			}
			if strings.Contains(unwrap(err), test.saysNever) {
				t.Errorf("says %q:\n%v", test.saysNever, err)
			}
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
		"a promote refused as done already": {func(c *cluster) { c.promoteFails = "500 server is not a non-voter" },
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
	"systemctl stop filone-reconcile.service",
	// After the pass in flight, which may enable it.
	"systemctl disable --now filone-openbao-snapshot.timer",
	"systemctl stop filone-openbao-snapshot.service",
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
			c.succeeds(c.rejoin("b"), "Not enabled on this machine: filone-reconcile.timer filone-seal-token-renew.timer.",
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

func TestRejoinStopsAtATimerItCannotDisableAndSaysWhy(t *testing.T) {
	c := newRejoin(t)
	c.disableFails = true
	c.refuses(c.rejoin("b"), "could not disable filone-reconcile.timer: access denied")
	c.hasFile(c.path("control/openbao/raft/raft.db"), true)
}

func TestRejoinNamesATimerThatWasOffBeforeIt(t *testing.T) {
	c := newRejoin(t)
	c.follows = "https://192.0.2.20:8210"
	c.succeeds(c.rejoin("b"), "Not enabled on this machine: filone-seal-token-renew.timer.", "join-openbao.sh b")
	for _, want := range []string{"one may have been off before it", "  systemctl enable --now filone-seal-token-renew.timer\n"} {
		if !strings.Contains(c.out.String(), want) {
			t.Errorf("does not say %q:\n%s", want, c.out.String())
		}
	}
	if strings.Contains(c.out.String(), "filone-reconcile.timer") {
		t.Errorf("names a timer that is enabled:\n%s", c.out.String())
	}
}

// Reconcile keeps the snapshot timer on the machine that leads, so an operator
// told to enable it here would have a standby take a snapshot.
func TestRejoinLeavesTheSnapshotTimerToReconcile(t *testing.T) {
	c := newRejoin(t)
	c.succeeds(c.rejoin("b"), "Reconcile enables filone-openbao-snapshot.timer on the machine that leads; leave it off here.", append(slices.Clone(emptied), "join-openbao.sh b")...)
	if strings.Contains(c.out.String(), "systemctl enable --now filone-openbao-snapshot.timer") {
		t.Errorf("tells the operator to enable the snapshot timer:\n%s", c.out.String())
	}
}

func TestRejoinSaysNothingOfTimersThatAreAllEnabled(t *testing.T) {
	c := newRejoin(t)
	c.follows = "https://192.0.2.20:8210"
	c.enabled = map[string]bool{"filone-seal-token-renew.timer": true}
	c.succeeds(c.rejoin("b"), "Skipped", "join-openbao.sh b")
	if strings.Contains(c.out.String(), "timer") {
		t.Errorf("speaks of timers:\n%s", c.out.String())
	}
}

func TestRejoinAfterAFailedJoinStillNamesTheTimersThatAreDisabled(t *testing.T) {
	const timers = "filone-reconcile.timer filone-seal-token-renew.timer"
	for name, follows := range map[string]string{
		"a machine that joined and follows the leader": "https://192.0.2.20:8210",
		"a machine that did not join":                  "",
	} {
		t.Run(name, func(t *testing.T) {
			c := newRejoin(t)
			c.joinFails = true
			if err := c.rejoin("b"); err == nil {
				t.Fatal("the first run succeeded")
			}
			t.Logf("the first run said:\n%s", c.out.String())
			c.out.Reset()
			c.joinFails, c.running, c.follows = false, true, follows
			if follows == "" {
				c.follows = "https://192.0.2.99:8210"
				os.Rename(c.path("control/"+aside), c.path("control/first-aside"))
			}
			if err := c.rejoin("b"); err != nil {
				t.Fatal(err)
			}
			said := c.out.String()
			if !strings.Contains(said, timers) {
				t.Errorf("the second run does not name %s:\n%s", timers, said)
			}
			if !strings.Contains(said, "systemctl enable --now") {
				t.Error("the second run does not say how to enable them")
			}
		})
	}
}

func TestRejoinOnAnEmptyStoreMovesNothing(t *testing.T) {
	c := newRejoin(t)
	c.running, c.timersOff = false, true
	os.RemoveAll(c.path("control/openbao/raft"))
	c.succeeds(c.rejoin("b"), "the store is empty", "systemctl stop filone-reconcile.service",
		"systemctl stop filone-openbao-snapshot.service", "join-openbao.sh b")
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
