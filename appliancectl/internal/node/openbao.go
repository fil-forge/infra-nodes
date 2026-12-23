package node

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// --- Running OpenBao -------------------------------------------------------

func (h *Host) tokenFile() string { return h.path("/etc/fil-one/bao-token") }

// Bao runs the bao CLI in the OpenBao container, under BaoToken or, when that is
// empty, the host token. The token goes to docker by name, so its value is never
// on a command line. env adds to or replaces the settings of one call.
func (h *Host) Bao(env []string, args ...string) (Result, error) {
	token := h.BaoToken
	if token == "" {
		content, _ := os.ReadFile(h.tokenFile())
		token = strings.TrimRight(string(content), "\n")
	}
	if token == "" {
		return Result{}, fmt.Errorf("no OpenBao token; run provision-platform.sh first")
	}
	// The CLI's own timeout is too short on a node with a peer, where a write can
	// wait out the 15 to 30 seconds a restarted leader takes to win its election.
	settings := []string{"BAO_CLIENT_TIMEOUT=90s"}
	if timeout := os.Getenv("BAO_CLIENT_TIMEOUT"); timeout != "" {
		settings[0] = "BAO_CLIENT_TIMEOUT=" + timeout
	}
	settings = append(append(settings, env...), "BAO_TOKEN="+token)
	return h.run(Command{
		Name: "docker",
		Args: append([]string{"exec", "-i", "-e", "BAO_ADDR=http://127.0.0.1:8200",
			"-e", "BAO_CLIENT_TIMEOUT", "-e", "BAO_MAX_RETRIES", "-e", "BAO_TOKEN",
			BaoContainer, "bao"}, args...),
		Env: settings,
	}), nil
}

// baoAnonymous runs a bao command that needs no token.
func (h *Host) baoAnonymous(args ...string) Result {
	return h.exec("docker", append([]string{"exec", "-i", "-e", "BAO_ADDR=http://127.0.0.1:8200",
		BaoContainer, "bao"}, args...)...)
}

func (h *Host) BaoIsUnsealed() bool { return h.baoAnonymous("status").OK() }

// BaoIsActive reports whether this machine's OpenBao is the leader. Only is_self
// says so: a standby goes on naming the leader it last followed after that
// leader has died.
func (h *Host) BaoIsActive() bool {
	r := h.baoAnonymous("read", "-field=is_self", "sys/leader")
	return strings.TrimSpace(r.Stdout) == "true"
}

// BaoLeaderAddress is the API address of the leader as this machine's OpenBao
// names it, or "" when it names none.
func (h *Host) BaoLeaderAddress() string {
	r := h.baoAnonymous("read", "-field=leader_address", "sys/leader")
	return strings.TrimSpace(r.Stdout)
}

// WaitForBaoLeader waits up to 90 seconds for this machine's OpenBao to lead or
// to name a leader. A leader restarted next to a peer takes 15 to 30 seconds to
// win its election.
func (h *Host) WaitForBaoLeader() bool {
	for range 45 {
		if r := h.baoAnonymous("read", "-field=leader_address", "sys/leader"); r.OK() && strings.TrimSpace(r.Stdout) != "" {
			return true
		}
		h.Pause(2)
	}
	return false
}

// StartOpenBao starts the container with the seal token on disk, and waits up to
// a minute for it to answer.
func (h *Host) StartOpenBao() error {
	if err := h.writeOpenBaoEnv(); err != nil {
		return err
	}
	if err := h.requirePeerLinkReady(); err != nil {
		return err
	}
	args, _, err := h.platformProject()
	if err != nil {
		return err
	}
	args = append(append([]string{"compose"}, args...),
		"--env-file", filepath.Join(h.secretsDir(), "openbao.env"),
		"--env-file", filepath.Join(h.secretsDir(), "platform.env"),
		"up", "-d", "openbao")
	if r := h.run(Command{Name: "docker", Args: args, Stream: true}); !r.OK() {
		return fmt.Errorf("could not start OpenBao; docker compose says why above")
	}
	for range 30 {
		// 0 is unsealed and 2 sealed: it answers either way.
		if code := h.baoAnonymous("status").Code; code == 0 || code == 2 {
			break
		}
		h.Pause(2)
	}
	return nil
}

// writeOpenBaoEnv puts the seal token where compose can interpolate it, and
// makes sure platform.env exists: compose refuses to start without it.
func (h *Host) writeOpenBaoEnv() error {
	seal, err := os.ReadFile(h.path("/etc/fil-one/seal-token"))
	if err != nil {
		return fmt.Errorf("no seal token at %s; run provision-platform.sh", h.path("/etc/fil-one/seal-token"))
	}
	content := "SEAL_TOKEN=" + strings.TrimRight(string(seal), "\n") + "\n"
	if err := WriteDurably(filepath.Join(h.secretsDir(), "openbao.env"), content, 0o400, nil); err != nil {
		return err
	}
	platformEnv := filepath.Join(h.secretsDir(), "platform.env")
	if exists(platformEnv) {
		return nil
	}
	return os.WriteFile(platformEnv, nil, 0o400)
}

// --- The peer link ---------------------------------------------------------

// OnPeerLink reports whether this machine's OpenBao takes part in the node's
// Raft cluster. scripts/host/lib/openbao.sh says how the machines join it.
func (h *Host) OnPeerLink() bool { return h.MachineDir != "" && h.Var("OPENBAO_ADDRESS") != "" }

// OpenBaoNodeID is this machine's id in the Raft configuration.
func (h *Host) OpenBaoNodeID() string { return h.Var("OPENBAO_NODE_ID") }

// requirePeerLinkReady stops before OpenBao starts on a linked machine that
// lacks its key, its certificate or its firewall table. Without the table its
// ports are open to every address.
func (h *Host) requirePeerLinkReady() error {
	if !h.OnPeerLink() {
		return nil
	}
	dir := filepath.Join(h.ControlDir, "openbao-tls")
	for _, name := range []string{"openbao.key", "openbao.crt"} {
		if info, err := os.Stat(filepath.Join(dir, name)); err != nil || info.Size() == 0 {
			return fmt.Errorf(`machines/%s/machine.env puts this machine on the OpenBao peer link, and
       %s holds no key and certificate. Run openbao-peer-cert.sh init.`, h.Machine, dir)
		}
	}
	if !exists(filepath.Join(dir, "peers.crt")) {
		return fmt.Errorf("%s/peers.crt is missing. Run openbao-peer-cert.sh install.", dir)
	}
	firewall := filepath.Join(h.Checkout, "scripts/host/openbao-firewall.sh")
	if r := h.run(Command{Name: firewall, Args: []string{"loaded"}, Stream: true}); !r.OK() {
		return fmt.Errorf(`the nftables table that limits OpenBao's published ports to the peers is not loaded,
       so they would be open to every address. Run openbao-firewall.sh.`)
	}
	return nil
}

// Peer is another machine of the node that runs OpenBao on the peer link.
type Peer struct{ Letter, Address string }

// URL is the peer's API address, which is also what its OpenBao calls itself.
func (p Peer) URL() string { return "https://" + p.Address + ":" + OpenBaoAPIPort }

func (h *Host) Peers() ([]Peer, error) {
	files, err := filepath.Glob(filepath.Join(h.NodeDir, "machines", "*", "machine.env"))
	if err != nil {
		return nil, err
	}
	var peers []Peer
	for _, file := range files {
		letter := filepath.Base(filepath.Dir(file))
		if address := h.MachineSetting(letter, "OPENBAO_ADDRESS"); letter != h.Machine && address != "" {
			peers = append(peers, Peer{letter, address})
		}
	}
	return peers, nil
}

// PeerPin is the certificate a machine committed, the only one its OpenBao is
// trusted on.
func (h *Host) PeerPin(letter string) string {
	return filepath.Join(h.NodeDir, "machines", letter, "openbao.crt")
}

// askPeer reads a path of a peer's API. The token, when there is one, goes to
// curl on stdin, never on its command line.
func (h *Host) askPeer(peer Peer, path, token string, answer any, timeouts ...string) error {
	args := append([]string{"-sS"}, timeouts...)
	args = append(args, "--cacert", h.PeerPin(peer.Letter))
	command := Command{Name: "curl"}
	if token != "" {
		args = append(args, "-H", "@-")
		command.Stdin = strings.NewReader("X-Vault-Token: " + token + "\n")
	}
	command.Args = append(args, peer.URL()+path)
	r := h.run(command)
	if !r.OK() {
		return fmt.Errorf("could not ask machine %s's OpenBao%s", peer.Letter, detail(r))
	}
	return json.Unmarshal([]byte(r.Stdout), answer)
}

type leaderAnswer struct {
	IsSelf *bool `json:"is_self"`
}

// PeerLeads reports whether a peer says that it is the leader.
func (h *Host) PeerLeads(peer Peer) bool {
	var leader leaderAnswer
	err := h.askPeer(peer, "/v1/sys/leader", "", &leader, "--max-time", "10")
	return err == nil && leader.IsSelf != nil && *leader.IsSelf
}

// PeerState is what a peer's own OpenBao says about whether that machine was
// promoted.
type PeerState int

const (
	PeerUnknown PeerState = iota // it gave no answer that tells
	PeerPromoted
	PeerNotPromoted
)

// PeerState asks a peer whether it leads and, when it says no, whether it votes.
// For 15 to 30 seconds after a restart the only voter answers sys/leader just as
// a non-voter whose leader is gone does, and only its vote tells them apart. The
// store is shared, so this machine's host token can read that.
func (h *Host) PeerState(peer Peer) PeerState {
	limits := []string{"--connect-timeout", "2", "--max-time", "5"}
	var leader leaderAnswer
	if err := h.askPeer(peer, "/v1/sys/leader", "", &leader, limits...); err != nil || leader.IsSelf == nil {
		return PeerUnknown
	}
	if *leader.IsSelf {
		return PeerPromoted
	}
	token, err := os.ReadFile(h.tokenFile())
	if err != nil {
		return PeerUnknown
	}
	var configuration RaftConfiguration
	if err := h.askPeer(peer, "/v1/sys/storage/raft/configuration",
		strings.TrimRight(string(token), "\n"), &configuration, limits...); err != nil {
		return PeerUnknown
	}
	server, listed := configuration.Server(h.MachineSetting(peer.Letter, "OPENBAO_NODE_ID"))
	switch {
	case !listed:
		return PeerUnknown
	case server.Voter:
		return PeerPromoted
	}
	return PeerNotPromoted
}

// --- The Raft configuration ------------------------------------------------

// RaftConfiguration is who takes part in the node's OpenBao and who votes.
type RaftConfiguration struct {
	Data struct {
		Config struct {
			Servers []RaftServer
		}
	}
}

type RaftServer struct {
	NodeID  string `json:"node_id"`
	Address string
	Voter   bool
}

func (c RaftConfiguration) Server(id string) (RaftServer, bool) {
	for _, server := range c.Data.Config.Servers {
		if server.NodeID == id {
			return server, true
		}
	}
	return RaftServer{}, false
}

// Voters are the node ids of the voters, separated by spaces.
func (c RaftConfiguration) Voters() string {
	var ids []string
	for _, server := range c.Data.Config.Servers {
		if server.Voter {
			ids = append(ids, server.NodeID)
		}
	}
	return strings.Join(ids, " ")
}

// RaftConfiguration reads the configuration this machine's OpenBao holds. A
// standby answers from its own copy, with or without a leader.
func (h *Host) RaftConfiguration() (RaftConfiguration, error) {
	var configuration RaftConfiguration
	r, err := h.Bao(nil, "read", "-format=json", "sys/storage/raft/configuration")
	if err != nil {
		return configuration, err
	}
	if !r.OK() {
		return configuration, fmt.Errorf("OpenBao refused to show its Raft configuration%s", detail(r))
	}
	if err := json.Unmarshal([]byte(r.Stdout), &configuration); err != nil {
		return configuration, fmt.Errorf("cannot read the Raft configuration OpenBao returned: %w", err)
	}
	if configuration.Data.Config.Servers == nil {
		return configuration, fmt.Errorf("the Raft configuration OpenBao returned lists no servers")
	}
	return configuration, nil
}

// --- When OpenBao may start ------------------------------------------------

// The permit is a file saying that this machine's member is a non-voter, which
// can follow a leader and never become one. On a machine that takes the active
// role at run time, OpenBao starts only with the permit or the role: a leader
// that was replaced would otherwise take the leadership back from its old store.
func (h *Host) permit() string { return filepath.Join(h.ControlDir, "openbao-non-voter") }

func (h *Host) HasPermit() bool { return exists(h.permit()) }

// SyncPermit brings the permit in line with the Raft configuration this
// machine's OpenBao holds. It changes nothing when that cannot be read or does
// not list this machine.
func (h *Host) SyncPermit() error {
	if !h.OnPeerLink() || !h.ContainerRunning(BaoContainer) {
		return nil
	}
	configuration, err := h.RaftConfiguration()
	if err != nil {
		return nil
	}
	server, listed := configuration.Server(h.OpenBaoNodeID())
	switch {
	case !listed:
		return nil
	case server.Voter:
		return h.RemovePermit()
	case h.HasPermit():
		return nil
	}
	note := h.OpenBaoNodeID() + " is a non-voter, so OpenBao may start without the active role.\n"
	if err := WriteDurably(h.permit(), note, 0o644, nil); err != nil {
		return err
	}
	h.Printf("  this machine's OpenBao is a non-voter: it may start without the active role")
	return nil
}

func (h *Host) RemovePermit() error {
	if !h.HasPermit() {
		return nil
	}
	if err := os.Remove(h.permit()); err != nil {
		return err
	}
	// So that a crash cannot bring the permit back.
	if err := syncPath(h.ControlDir); err != nil {
		return err
	}
	h.Printf("  this machine's OpenBao may no longer start without the active role")
	return nil
}

// OpenBaoMayRun reports whether OpenBao may run on this machine now. One that
// runs already may go on: between a promotion and the claim it leads without the
// role.
func (h *Host) OpenBaoMayRun() (bool, error) {
	enforced, err := h.EnforcesActiveRole()
	if err != nil || !enforced || h.HasPermit() {
		return err == nil, err
	}
	active, err := h.IsActive()
	if err != nil || active {
		return active, err
	}
	return h.ContainerRunning(BaoContainer), nil
}

// --- The store -------------------------------------------------------------

// OpenBaoDir holds this machine's OpenBao store.
func (h *Host) OpenBaoDir() string { return filepath.Join(h.ControlDir, "openbao") }

// PauseTimers disables the node's timers and waits for a deploy in flight, so
// that nothing uses the store while it is replaced. It returns the timers it
// disabled. Nothing re-enables them but the operator.
func (h *Host) PauseTimers() ([]string, error) {
	const snapshot = "filone-openbao-snapshot"
	var paused []string
	for _, timer := range []string{"filone-reconcile.timer", snapshot + ".timer", "filone-seal-token-renew.timer"} {
		if h.Systemctl("is-enabled", "--quiet", timer) != nil {
			continue
		}
		if h.Systemctl("disable", "--now", timer) != nil {
			return paused, fmt.Errorf("could not disable %s", timer)
		}
		paused = append(paused, timer)
		h.Printf("  disabled %s", timer)
	}
	// A run in flight outlives its timer. A snapshot only reads, so it is stopped.
	// A reconcile pass may be part-way through a deploy, so this waits for it on
	// the lock, then cancels the retry systemd may have queued.
	_ = h.Systemctl("stop", snapshot+".service")
	if err := h.TakeDeployLock(); err != nil {
		return paused, err
	}
	_ = h.Systemctl("stop", "filone-reconcile.service")
	return paused, nil
}

// MoveStoreAside moves the OpenBao store to destination, which is in the control
// directory and must not exist, and leaves an empty directory with the same
// owner and mode in its place.
//
// The move is a rename, except where the store is a mount point, which Linux
// cannot rename. There it is copied, and emptied only once the copy is complete.
func (h *Host) MoveStoreAside(destination string) error {
	dir := h.OpenBaoDir()
	if h.ContainerRunning(BaoContainer) {
		return fmt.Errorf("%s is running; stop it before moving its store", BaoContainer)
	}
	if exists(destination) {
		return fmt.Errorf("%s exists already", destination)
	}
	var stat syscall.Stat_t
	if err := syscall.Stat(dir, &stat); err != nil {
		return fmt.Errorf("could not read %s: %w", dir, err)
	}
	makeLike := func(path string) error {
		mode := os.FileMode(stat.Mode & 0o777)
		if err := os.Mkdir(path, mode); err != nil {
			return err
		}
		if err := os.Chmod(path, mode); err != nil {
			return err
		}
		return h.Chown(path, int(stat.Uid), int(stat.Gid))
	}
	mounted, err := h.isMountRoot(dir)
	if err != nil {
		return err
	}
	if !mounted {
		if err := os.Rename(dir, destination); err != nil {
			return err
		}
		return makeLike(dir)
	}
	if err := makeLike(destination); err != nil {
		return err
	}
	if r := h.exec("cp", "-a", "--", dir+"/.", destination+"/"); !r.OK() {
		os.RemoveAll(destination)
		return fmt.Errorf("could not copy %[1]s to %[2]s; %[1]s is unchanged%[3]s", dir, destination, detail(r))
	}
	entries, err := os.ReadDir(dir)
	for _, entry := range entries {
		if err == nil {
			err = os.RemoveAll(filepath.Join(dir, entry.Name()))
		}
	}
	if err != nil {
		return fmt.Errorf("copied %[1]s to %[2]s but could not empty %[1]s; the full copy is in %[2]s: %[3]w", dir, destination, err)
	}
	return nil
}

// RestartOpenBao restarts the container, as after its configuration changed.
func (h *Host) RestartOpenBao() Result { return h.exec("docker", "restart", BaoContainer) }

// JoinOpenBao runs join-openbao.sh, which asks the operator for the root token,
// on the terminal.
func (h *Host) JoinOpenBao(leader string) bool {
	return h.run(Command{
		Name: filepath.Join(h.Checkout, "scripts/host/join-openbao.sh"), Args: []string{leader},
		Stdin: h.In, Stream: true,
	}).OK()
}
