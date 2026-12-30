package node

import (
	"context"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/hashicorp/go-secure-stdlib/parseutil"
	"github.com/openbao/openbao/api/v2"
)

// --- Running OpenBao -------------------------------------------------------

func (h *Host) tokenFile() string { return h.path("/etc/fil-one/bao-token") }

// baoSocket is the unix socket OpenBao listens on. Only root and OpenBao's own
// user can connect to it.
func (h *Host) baoSocket() string { return h.path("/run/fil-one/bao/api.sock") }

// baoLimits is how long calls to OpenBao may take.
type baoLimits struct {
	anonymous time.Duration
	// withToken covers a write on a node with a peer, which can wait out the 15 to
	// 30 seconds a restarted leader takes to win its election.
	withToken   time.Duration
	peerLeads   time.Duration
	peerConnect time.Duration
	peerState   time.Duration
}

var defaultBaoLimits = baoLimits{
	anonymous:   60 * time.Second,
	withToken:   90 * time.Second,
	peerLeads:   10 * time.Second,
	peerConnect: 2 * time.Second,
	peerState:   5 * time.Second,
}

// newBaoConfig is the configuration of a client that takes nothing from the
// environment and retries nothing, and the transport it connects with.
func newBaoConfig(address string, limit time.Duration) (*api.Config, *http.Transport, error) {
	config := api.NewConfig()
	if config.Error != nil {
		return nil, nil, config.Error
	}
	config.Address, config.Timeout, config.MaxRetries = address, limit, 0
	transport := config.HttpClient.Transport.(*http.Transport)
	transport.Proxy = nil
	transport.DisableKeepAlives = true
	return config, transport, nil
}

// baoAnonymous is a client of this machine's OpenBao for calls that need no
// token.
func (h *Host) baoAnonymous() (*api.Client, error) {
	config, transport, err := newBaoConfig("http://localhost", h.limits.anonymous)
	if err != nil {
		return nil, err
	}
	transport.DialContext = func(ctx context.Context, _, address string) (net.Conn, error) {
		// A standby that cannot forward a write redirects it to the leader. That is
		// no answer of this machine's.
		if address != "localhost:80" {
			return nil, fmt.Errorf("OpenBao could not reach the leader and named %s", address)
		}
		return h.Dial(ctx, "unix", h.baoSocket())
	}
	return api.NewClient(config)
}

// Bao is a client of this machine's OpenBao under BaoToken or, when that is
// empty, the host token. BAO_CLIENT_TIMEOUT in the environment replaces its time
// limit.
func (h *Host) Bao() (*api.Client, error) {
	token := h.BaoToken
	if token == "" {
		content, _ := os.ReadFile(h.tokenFile())
		token = strings.TrimRight(string(content), "\n")
	}
	if token == "" {
		return nil, fmt.Errorf("no OpenBao token; run provision-platform.sh first")
	}
	client, err := h.baoAnonymous()
	if err != nil {
		return nil, err
	}
	client.SetToken(token)
	client.SetClientTimeout(h.limits.withToken)
	if value := os.Getenv("BAO_CLIENT_TIMEOUT"); value != "" {
		limit, err := parseutil.ParseDurationSecond(value)
		if err != nil || limit <= 0 {
			return nil, fmt.Errorf("BAO_CLIENT_TIMEOUT is '%s', not a duration such as 90s", value)
		}
		client.SetClientTimeout(limit)
	}
	return client, nil
}

// readBao reads a path of the API into answer.
func readBao(client *api.Client, path string, answer any) error {
	ctx, cancel := context.WithTimeout(context.Background(), client.ClientTimeout())
	defer cancel()
	response, err := client.Logical().ReadRawWithContext(ctx, path)
	if response != nil {
		defer response.Body.Close()
	}
	if err != nil {
		return err
	}
	return response.DecodeJSON(answer)
}

// baoAnswers reports whether this machine's OpenBao answers, and whether it is
// sealed.
func (h *Host) baoAnswers() (answers, sealed bool) {
	client, err := h.baoAnonymous()
	if err != nil {
		return false, false
	}
	status, err := client.Sys().SealStatus()
	if err != nil {
		return false, false
	}
	return true, status.Sealed
}

func (h *Host) BaoIsUnsealed() bool {
	answers, sealed := h.baoAnswers()
	return answers && !sealed
}

// baoLeader is what this machine's OpenBao says about the leader, which is
// nothing when it does not answer.
func (h *Host) baoLeader() api.LeaderResponse {
	client, err := h.baoAnonymous()
	if err != nil {
		return api.LeaderResponse{}
	}
	leader, err := client.Sys().Leader()
	if err != nil {
		return api.LeaderResponse{}
	}
	return *leader
}

// BaoIsActive reports whether this machine's OpenBao is the leader. Only is_self
// says so: a standby goes on naming the leader it last followed after that
// leader has died.
func (h *Host) BaoIsActive() bool { return h.baoLeader().IsSelf }

// BaoLeaderAddress is the API address of the leader as this machine's OpenBao
// names it, or "" when it names none.
func (h *Host) BaoLeaderAddress() string { return h.baoLeader().LeaderAddress }

// WaitForBaoLeader waits up to 90 seconds for this machine's OpenBao to lead or
// to name a leader. A leader restarted next to a peer takes 15 to 30 seconds to
// win its election.
func (h *Host) WaitForBaoLeader() bool {
	for range 45 {
		if h.BaoLeaderAddress() != "" {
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
	if err := h.platformCompose("up", "-d", "openbao"); err != nil {
		return fmt.Errorf("could not start OpenBao: %w", err)
	}
	for range 30 {
		if answers, _ := h.baoAnswers(); answers {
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

// peerBao is a client of a peer's OpenBao. It trusts only the certificate that
// peer committed.
func (h *Host) peerBao(peer Peer, connect, total time.Duration) (*api.Client, error) {
	config, transport, err := newBaoConfig(peer.URL(), total)
	if err != nil {
		return nil, err
	}
	pin, err := os.ReadFile(h.PeerPin(peer.Letter))
	if err != nil {
		return nil, err
	}
	// Not through config.ConfigureTLS, which trusts the system's CAs as well.
	transport.TLSClientConfig.RootCAs = x509.NewCertPool()
	if !transport.TLSClientConfig.RootCAs.AppendCertsFromPEM(pin) {
		return nil, fmt.Errorf("%s holds no certificate", h.PeerPin(peer.Letter))
	}
	// An answer counts only as the peer's own.
	config.DisableRedirects = true
	transport.TLSHandshakeTimeout = connect
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, connect)
		defer cancel()
		return h.Dial(ctx, network, address)
	}
	return api.NewClient(config)
}

type leaderAnswer struct {
	IsSelf *bool `json:"is_self"`
}

// PeerLeads reports whether a peer says that it is the leader.
func (h *Host) PeerLeads(peer Peer) bool {
	client, err := h.peerBao(peer, h.limits.peerLeads, h.limits.peerLeads)
	if err != nil {
		return false
	}
	var leader leaderAnswer
	err = readBao(client, "sys/leader", &leader)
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
	client, err := h.peerBao(peer, h.limits.peerConnect, h.limits.peerState)
	if err != nil {
		return PeerUnknown
	}
	var leader leaderAnswer
	if err := readBao(client, "sys/leader", &leader); err != nil || leader.IsSelf == nil {
		return PeerUnknown
	}
	if *leader.IsSelf {
		return PeerPromoted
	}
	token, err := os.ReadFile(h.tokenFile())
	if err != nil {
		return PeerUnknown
	}
	client.SetToken(strings.TrimRight(string(token), "\n"))
	var configuration RaftConfiguration
	if err := readBao(client, raftConfigurationPath, &configuration); err != nil {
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

const raftConfigurationPath = "sys/storage/raft/configuration"

// RaftPromotePath makes a non-voter a voter, which a promotion ends with.
const RaftPromotePath = "sys/storage/raft/promote"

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
	client, err := h.Bao()
	if err != nil {
		return configuration, err
	}
	if err := readBao(client, raftConfigurationPath, &configuration); err != nil {
		return configuration, fmt.Errorf("OpenBao refused to show its Raft configuration: %w", err)
	}
	if configuration.Data.Config.Servers == nil {
		return configuration, fmt.Errorf("the Raft configuration OpenBao returned lists no servers")
	}
	return configuration, nil
}

// Misrecorded is a member the Raft configuration lists at another address than
// its machine's. Machine is the zero Peer when no machine has the member's id.
type Misrecorded struct {
	RaftServer
	Machine Peer
}

func (m Misrecorded) String() string {
	if m.Machine.Letter == "" {
		return fmt.Sprintf(`the Raft configuration lists %s at %s, and no
       machine.env gives that id`, m.NodeID, m.Address)
	}
	return fmt.Sprintf(`the Raft configuration lists %s at %s, and
       machines/%s/machine.env puts it at %s:%s`, m.NodeID, m.Address, m.Machine.Letter, m.Machine.Address, OpenBaoClusterPort)
}

// FindMisrecorded finds the members that are not at their machine's address,
// this machine's last. A restart does not correct an entry, and members reach
// each other at these addresses.
func (h *Host) FindMisrecorded(configuration RaftConfiguration) ([]Misrecorded, error) {
	peers, err := h.Peers()
	if err != nil {
		return nil, err
	}
	machines := map[string]Peer{h.OpenBaoNodeID(): {h.Machine, h.Var("OPENBAO_ADDRESS")}}
	for _, peer := range peers {
		machines[h.MachineSetting(peer.Letter, "OPENBAO_NODE_ID")] = peer
	}
	var others, own []Misrecorded
	for _, server := range configuration.Data.Config.Servers {
		machine := machines[server.NodeID]
		switch {
		case machine.Letter != "" && server.Address == machine.Address+":"+OpenBaoClusterPort:
		case machine.Letter == h.Machine:
			own = append(own, Misrecorded{server, machine})
		default:
			others = append(others, Misrecorded{server, machine})
		}
	}
	return append(others, own...), nil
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

// SnapshotTimer is the daily snapshot's timer. Reconcile keeps it on the machine
// whose OpenBao leads.
const SnapshotTimer = "filone-openbao-snapshot.timer"

const (
	reconcileTimer = "filone-reconcile.timer"
	sealTokenTimer = "filone-seal-token-renew.timer"
)

// ListDisabledTimers returns the timers an operator enables that are not enabled
// now, whoever disabled them.
func (h *Host) ListDisabledTimers() []string {
	return slices.DeleteFunc([]string{reconcileTimer, sealTokenTimer}, h.Systemd.IsEnabled)
}

// PauseTimers disables the node's timers and waits for a deploy in flight, so
// that nothing uses the store while it is replaced. It returns the timers it
// disabled. Nothing re-enables them but the operator.
func (h *Host) PauseTimers() ([]string, error) {
	var paused []string
	pause := func(timer string) error {
		if !h.Systemd.IsEnabled(timer) {
			return nil
		}
		if err := h.Systemd.DisableNow(timer); err != nil {
			return fmt.Errorf("could not disable %s: %w", timer, err)
		}
		paused = append(paused, timer)
		h.Printf("  disabled %s", timer)
		return nil
	}
	if err := pause(reconcileTimer); err != nil {
		return paused, err
	}
	// A run in flight outlives its timer. A reconcile pass may be part-way through
	// a deploy, so this waits for it on the lock, then cancels the retry systemd may
	// have queued. Before the snapshot timer is disabled, because that pass may
	// still enable it.
	if err := h.TakeDeployLock(); err != nil {
		return paused, err
	}
	_ = h.Systemd.Stop("filone-reconcile.service")
	for _, timer := range []string{SnapshotTimer, sealTokenTimer} {
		if err := pause(timer); err != nil {
			return paused, err
		}
	}
	// A snapshot only reads, so it is stopped.
	_ = h.Systemd.Stop("filone-openbao-snapshot.service")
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
func (h *Host) RestartOpenBao() error { return h.Docker.Restart(BaoContainer) }

// JoinOpenBao runs join-openbao.sh, which asks the operator for the root token,
// on the terminal.
func (h *Host) JoinOpenBao(leader string) bool {
	return h.run(Command{
		Name: filepath.Join(h.Checkout, "scripts/host/join-openbao.sh"), Args: []string{leader},
		Stdin: h.In, Stream: true,
	}).OK()
}
