// Package setupvpn is the port of scripts/host/setup-vpn.sh: the node's half
// of the site-to-site VPN to the database in central's VPC.
//
// Central's half, and what it asks of the site, are in fil-forge/infra-central:
// docs/pandora-vpn.md and docs/decisions/2026-10-compat-server-database.md.
// This follows them: strongSwan with IKEv2, both tunnels up, route-based with
// one xfrm interface per tunnel, only the VPC's CIDR routed into them, the
// site's private /32 on a dummy interface with the database traffic
// source-NATed to it, a clamped TCP MSS, loose reverse-path filtering on the
// tunnels, and a health check that moves the route between them.
//
// Provisioning runs as root, by hand, and again whenever a value changes. It
// installs strongSwan's packages when they are missing. Every site-specific
// value is a provisioning-time input, read from the environment, because this
// repository is public; usage below lists them.
//
// With openbao, the keys are read from the node's OpenBao at
// filone/vpn#tunnel1_psk and #tunnel2_psk. With no VPN_PSK_SOURCE, they are
// read back from the secrets file a previous run wrote, and only while its
// tunnel addresses are still the ones given. The keys are never taken from an
// argument, never printed, and written only into the root-only (0600) file
// strongSwan reads them from, /etc/swanctl/conf.d/filone-vpn-secrets.conf.
//
// Provisioning and down hold the deploy lock, so a reconcile pass cannot reset
// the checkout under them, and the VPN lock, which the health check also takes,
// so a check that read the previous vpn.conf cannot put back a route the run
// removes. A health check that finds the VPN lock held skips its turn.
//
// Section 1 checks every input and the host and changes nothing, apart from
// installing strongSwan's packages once the inputs pass; a failed check stops
// the run and names itself. A second run with the same inputs changes
// nothing. A changed configuration restarts strongSwan, which takes both
// tunnels down for a few seconds; a change to only a file's mode or owner
// rewrites the file without the restart. strongSwan's files are written only
// after the firewall and the host network, next to vpn.conf, and a run that
// changes them first leaves a marker under /run/fil-one that only a restart and
// passing algorithm and connection checks clear, so a re-run after a run that
// stopped on the way always restarts strongSwan.
//
// The firewall: UFW admits UDP 500 and 4500 and ESP from the two tunnel
// addresses and nothing else. The rules for addresses a previous run admitted
// and this one does not are removed. No other rule is touched.
//
// Container traffic. The nftables table filone_vpn lets forwarded traffic into
// the tunnels only from the subnets of VPN_DOCKER_NETWORKS and only to the VPC,
// and source-NATs it to the site's /32 in a NAT chain that runs before Docker's
// masquerade, so a connection that matched it is not masqueraded again. The
// table is the node's own: Docker and UFW never flush it, and nothing is added
// to or reordered in their chains. Host processes use the /32 through the
// route's source address.
//
// Files go through a fileSys, the Host's Files in production, so a test can
// fail one write or rename. The two locks go through the Host's Locks.
package setupvpn

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name, the script's without .sh.
const Name = "setup-vpn"

const (
	vpnConf        = "/etc/fil-one/vpn.conf"
	swanctlConf    = "/etc/swanctl/conf.d/filone-vpn.conf"
	swanctlSecrets = "/etc/swanctl/conf.d/filone-vpn-secrets.conf"
	charonConf     = "/etc/strongswan.d/zz-filone-vpn.conf"
	nftRuleset     = "/run/fil-one/vpn-nftables.conf"
	// Set while strongSwan has yet to be restarted onto a changed
	// configuration. A reboot clears it, and strongSwan then loads the files
	// as they stand.
	restartPending = "/run/fil-one/vpn-restart-pending"
	nftTable       = "filone_vpn"
	strongswanUnit = "strongswan.service"
	bootUnit       = "filone-vpn.service"
	healthTimer    = "filone-vpn-health.timer"
	healthUnit     = "filone-vpn-health.service"
	defaultLock    = "/run/fil-one/vpn.lock"
	// How long provisioning waits for a health check to finish; the check's
	// unit gives it 30 seconds at most.
	vpnLockWait = 60 * time.Second
	siteLink    = "filone-site"
	// A route that loses to the tunnel's and remains when the tunnel's is
	// gone, so database traffic is refused rather than sent out the default
	// route in clear.
	fallbackMetric = "4294967295"

	// The VPC's side of the tunnel, as central's docs/pandora-vpn.md states it.
	statedVPCCIDR = "10.20.192.0/18"

	// The proposals central pins on both tunnels.
	ikeProposals = "aes256gcm16-prfsha384-ecp384-ecp521"
	espProposals = "aes256gcm16-ecp384-ecp521"
)

var (
	strongswanFiles = []string{charonConf, swanctlConf, swanctlSecrets}
	// The files a provisioning run writes as one set, vpn.conf last.
	stagedFiles = []string{charonConf, swanctlConf, swanctlSecrets, vpnConf}
	// The keys the configuration file holds, in the order it is written.
	confKeys = []string{
		"VPN_SITE_PUBLIC_ADDRESS", "VPN_BEHIND_NAT", "VPN_SITE_PRIVATE_ADDRESS", "VPN_VPC_CIDR",
		"VPN_TUNNEL1_OUTSIDE_ADDRESS", "VPN_TUNNEL1_INSIDE_LOCAL", "VPN_TUNNEL1_INSIDE_REMOTE",
		"VPN_TUNNEL2_OUTSIDE_ADDRESS", "VPN_TUNNEL2_INSIDE_LOCAL", "VPN_TUNNEL2_INSIDE_REMOTE",
		"VPN_TUNNEL_MTU", "VPN_CLIENT_SOURCES", "VPN_HEALTH_PING",
	}
	// strongSwan's packages. On Debian 12 and Ubuntu 24.04 the openssl and
	// gcm plugins, which provide the AES-GCM and DH groups 20 and 21 central
	// pins, are in libstrongswan-standard-plugins, a recommended package that
	// an install without recommends leaves out, so it is named.
	strongswanPackages = []string{"charon-systemd", "strongswan-swanctl", "libstrongswan-standard-plugins"}
)

// usage is lines 2 to 22 of setup-vpn.sh with their "# " taken off, which -h
// prints.
const usage = `The node's half of the site-to-site VPN to the database in central's VPC.

Central's half, and what it asks of the site, are in fil-forge/infra-central:
docs/pandora-vpn.md and docs/decisions/2026-10-compat-server-database.md.
This follows them: strongSwan with IKEv2, both tunnels up, route-based with
one xfrm interface per tunnel, only the VPC's CIDR routed into them, the
site's private /32 on a dummy interface with the database traffic
source-NATed to it, a clamped TCP MSS, loose reverse-path filtering on the
tunnels, and a health check that moves the route between them.

  setup-vpn.sh            provision: check, write the configuration, apply it
  setup-vpn.sh up         recreate the interfaces, addresses, route and
                          nftables table from /etc/fil-one/vpn.conf; run at
                          boot by filone-vpn.service
  setup-vpn.sh health     probe both tunnels and move the route off one that
                          is down; run by filone-vpn-health.timer
  setup-vpn.sh status     print the tunnels' state for an operator
  setup-vpn.sh down       take the VPN off the node: stop and disable its
                          units and strongSwan, and remove the interfaces,
                          routes, nftables table, UFW rules and files that
                          provisioning made
`

// fileSys is every file operation the command makes on the node. The Host's
// Files is one; a test wraps it to fail one write or rename, or to give a file
// another owner.
type fileSys interface {
	Read(p string) ([]byte, error)
	Lstat(p string) (fs.FileInfo, error)
	WriteAtomic(p string, data []byte, mode fs.FileMode) error
	Rename(from, to string) error
	Remove(p string) error
	InstallDir(p string, mode fs.FileMode) error
}

type vpn struct {
	*node.Node
	fs fileSys

	lockFile  string
	unlockVPN func()

	// vals holds what the script sets in its own variables: vpn.conf's
	// values and the inputs it normalises. A name it never set reads from
	// the environment, as bash's ${!name} does.
	vals map[string]string
	psk  [3]string
}

// Main runs setup-vpn with args.
func Main(h *sys.Host, args []string) { newVPN(h, h.Files).main(args) }

func newVPN(h *sys.Host, files fileSys) *vpn {
	return &vpn{
		Node:     node.New(h),
		fs:       files,
		lockFile: h.Env.Default("VPN_LOCK_FILE", defaultLock),
		vals:     map[string]string{},
	}
}

func (v *vpn) get(k string) string {
	if val, ok := v.vals[k]; ok {
		return val
	}
	return v.Env.Get(k)
}

func (v *vpn) set(k, val string) { v.vals[k] = val }

func (v *vpn) say(s string)  { fmt.Fprintln(v.Stdout, s) }
func (v *vpn) warn(s string) { fmt.Fprintln(v.Stderr, s) }
func (v *vpn) die(s string)  { v.Die("%s", s) }

func (v *vpn) fail(check, msg string) { v.die("check '" + check + "' failed: " + msg) }

func (v *vpn) main(args []string) {
	defer v.releaseVPNLock()
	defer v.ReleaseDeployLock()

	cmd := ""
	if len(args) > 0 {
		cmd = args[0]
	}
	switch cmd {
	case "up", "health", "status", "down":
		if v.UID != 0 {
			v.die("must run as root")
		}
		switch cmd {
		case "up":
			v.takeVPNLock(false)
			v.loadConf()
			v.bringUp()
		case "health":
			if !v.takeVPNLock(true) {
				v.say("a provisioning run holds " + v.lockFile + "; skipping this check")
				v.Exit(0)
			}
			v.loadConf()
			if !v.health() {
				v.Exit(1)
			}
		case "status":
			v.loadConf()
			if !v.status() {
				v.Exit(1)
			}
		case "down":
			v.TakeDeployLock()
			v.takeVPNLock(false)
			v.down()
		}
		v.Exit(0)
	case "":
	case "-h", "--help":
		io.WriteString(v.Stdout, usage)
		v.Exit(0)
	default:
		v.die("unknown command '" + cmd + "'; expected up, health, status, down or nothing")
	}
	v.provision()
}

// --- Locks -------------------------------------------------------------------

// takeVPNLock is taken before vpn.conf is read and held until the routes match
// it. With skip, it reports false at once when the lock is held; without, it
// gives up after vpnLockWait.
func (v *vpn) takeVPNLock(skip bool) bool {
	v.installDir("/run/fil-one", 0o700)
	wait := vpnLockWait
	if skip {
		wait = 0
	}
	unlock, err := v.Locks.Lock(v.Files.Path(v.lockFile), wait)
	if err != nil {
		if skip {
			return false
		}
		if errors.Is(err, sys.ErrLocked) {
			v.die(fmt.Sprintf("something has held %s for %ds; 'fuser -v %s' names it", v.lockFile, int(vpnLockWait/time.Second), v.lockFile))
		}
		v.die(fmt.Sprintf("could not open %s: %v", v.lockFile, err))
	}
	v.unlockVPN = unlock
	return true
}

func (v *vpn) releaseVPNLock() {
	if v.unlockVPN != nil {
		v.unlockVPN()
		v.unlockVPN = nil
	}
}

func tunnelLink(n int) string { return "filone-tun" + strconv.Itoa(n) }

// --- Addresses -----------------------------------------------------------------
// As in bootstrap-prod-us-east-2.sh, except that an octet or prefix with a
// leading zero is refused: nft and strongSwan read an address through
// inet_aton, which takes 010 as octal 8.

func ipv4ToInt(s string) (uint64, bool) {
	b, ok := sys.ParseIPv4(s)
	if !ok {
		return 0, false
	}
	return uint64(b[0])<<24 | uint64(b[1])<<16 | uint64(b[2])<<8 | uint64(b[3]), true
}

var prefixRE = regexp.MustCompile(`^(0|[1-9][0-9]?)$`)

func prefixBits(p string) (uint, bool) {
	if !prefixRE.MatchString(p) {
		return 0, false
	}
	n, _ := strconv.Atoi(p)
	return uint(n), n <= 32
}

func mask(prefix uint) uint64 { return (0xFFFFFFFF << (32 - prefix)) & 0xFFFFFFFF }

// isCIDR is an address/prefix whose host bits may be set.
func isCIDR(s string) bool {
	prefix := sys.TrimPrefixShortest(s, "/")
	if s == prefix {
		return false
	}
	if _, ok := prefixBits(prefix); !ok {
		return false
	}
	_, ok := ipv4ToInt(sys.TrimSuffixShortest(s, "/"))
	return ok
}

// inNetwork reports whether an address lies in an address[/prefix].
func inNetwork(address, network string) bool {
	a, ok := ipv4ToInt(address)
	if !ok {
		return false
	}
	prefix := "32"
	if strings.Contains(network, "/") {
		prefix = sys.TrimPrefixShortest(network, "/")
	}
	bits, ok := prefixBits(prefix)
	if !ok {
		return false
	}
	n, ok := ipv4ToInt(sys.TrimSuffixShortest(network, "/"))
	if !ok {
		return false
	}
	m := mask(bits)
	return a&m == n&m
}

// overlaps: two prefixes are either nested or apart, so they overlap when
// either one's address lies in the other. Host bits in either are harmless.
func overlaps(a, b string) bool {
	return inNetwork(sys.TrimSuffixShortest(a, "/"), b) || inNetwork(sys.TrimSuffixShortest(b, "/"), a)
}

// isNetwork is an address/prefix with no host bits set.
func isNetwork(s string) bool {
	if !isCIDR(s) {
		return false
	}
	a, _ := ipv4ToInt(sys.TrimSuffixShortest(s, "/"))
	bits, _ := prefixBits(sys.TrimPrefixShortest(s, "/"))
	return a&mask(bits) == a
}

// isPrivate is RFC 1918.
func isPrivate(a string) bool {
	return inNetwork(a, "10.0.0.0/8") || inNetwork(a, "172.16.0.0/12") || inNetwork(a, "192.168.0.0/16")
}

// --- Running tools ---------------------------------------------------------------

// out is $(argv) with stderr passed through: stdout with trailing newlines
// stripped, and whether it exited zero.
func (v *vpn) out(argv ...string) (string, bool) { return v.OutOK(argv...) }

// outQuiet is $(argv 2>/dev/null).
func (v *vpn) outQuiet(argv ...string) (string, bool) {
	r := v.Exec(sys.Cmd{Argv: argv})
	return r.Out(), r.OK()
}

// noStdout is argv >/dev/null, stderr passed through.
func (v *vpn) noStdout(argv ...string) bool {
	return v.Exec(sys.Cmd{Argv: argv, Stderr: v.Stderr}).OK()
}

// noStderr is argv 2>/dev/null, stdout passed through.
func (v *vpn) noStderr(argv ...string) bool {
	return v.Exec(sys.Cmd{Argv: argv, Stdout: v.Stdout}).OK()
}

// orExit is set -e for a command whose failure ends the run with its status.
func (v *vpn) orExit(r sys.Result) sys.Result {
	if r.Code != 0 {
		v.Exit(r.Code)
	}
	return r
}

// awkFields splits a line as awk's default field separator does: on runs of
// spaces and tabs, with leading and trailing ones ignored.
func awkFields(line string) []string {
	return strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == '\t' })
}

// readFields splits a line as `read -r a b` does with the default IFS: the
// first word, and the rest with the whitespace around it trimmed.
func readFields(line string) (string, string) {
	line = strings.Trim(line, " \t\n")
	i := strings.IndexAny(line, " \t\n")
	if i < 0 {
		return line, ""
	}
	return line[:i], strings.Trim(line[i:], " \t\n")
}

// cmdSubst is what $(...) leaves of a command's output: NUL bytes dropped and
// trailing newlines stripped.
func cmdSubst(s string) string {
	return sys.TrimNewlines(strings.ReplaceAll(s, "\x00", ""))
}

// --- Files -------------------------------------------------------------------

type fileState int

const (
	stateSame fileState = iota
	stateMode           // the contents match but the mode or owner does not
	stateContent
)

// stateOf compares data with a path that should hold it at a mode, owned by
// root (the Files' owner). Nothing is written.
func (v *vpn) stateOf(p string, data []byte, mode fs.FileMode) fileState {
	b, err := v.fs.Read(p)
	if err != nil || !bytes.Equal(b, data) {
		return stateContent
	}
	fi, err := v.fs.Lstat(p)
	if err != nil {
		return stateMode
	}
	if statMode(fi) != mode.Perm() {
		return stateMode
	}
	if v.Files.UID >= 0 {
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || int(st.Uid) != v.Files.UID || int(st.Gid) != v.Files.GID {
			return stateMode
		}
	}
	return stateSame
}

// statMode is a file's mode as stat -c %a prints it, the setuid, setgid and
// sticky bits included.
func statMode(fi fs.FileInfo) fs.FileMode {
	m := fi.Mode()
	out := m.Perm()
	if m&fs.ModeSetuid != 0 {
		out |= 0o4000
	}
	if m&fs.ModeSetgid != 0 {
		out |= 0o2000
	}
	if m&fs.ModeSticky != 0 {
		out |= 0o1000
	}
	return out
}

// readable is `cat file >/dev/null 2>&1`.
func (v *vpn) readable(p string) bool {
	_, err := v.fs.Read(p)
	return err == nil
}

// write installs data at p, at mode and owned by root, or reports why not on
// stderr as install does.
func (v *vpn) write(p string, data []byte, mode fs.FileMode) bool {
	if err := v.fs.WriteAtomic(p, data, mode); err != nil {
		v.warn(fmt.Sprintf("install: cannot create regular file '%s': %v", p, rootErr(err)))
		return false
	}
	return true
}

// installIfChanged writes data at p unless p already holds exactly that, with
// that mode and owned by root, and says so when it writes. It reports whether
// it wrote.
func (v *vpn) installIfChanged(p string, data []byte, mode fs.FileMode) bool {
	if v.stateOf(p, data, mode) == stateSame {
		return false
	}
	if !v.write(p, data, mode) {
		v.die("could not write " + p)
	}
	v.say("  wrote " + p)
	return true
}

// remove is rm -f, saying why on stderr when it fails.
func (v *vpn) remove(p string) bool {
	if err := v.fs.Remove(p); err != nil {
		v.warn(fmt.Sprintf("rm: cannot remove '%s': %v", p, rootErr(err)))
		return false
	}
	return true
}

// removeOrExit is rm -f under set -e.
func (v *vpn) removeOrExit(paths ...string) {
	ok := true
	for _, p := range paths {
		ok = v.remove(p) && ok
	}
	if !ok {
		v.Exit(1)
	}
}

func (v *vpn) rename(from, to string) bool {
	if err := v.fs.Rename(from, to); err != nil {
		v.warn(fmt.Sprintf("mv: cannot move '%s' to '%s': %v", from, to, rootErr(err)))
		return false
	}
	return true
}

func (v *vpn) installDir(p string, mode fs.FileMode) {
	if err := v.fs.InstallDir(p, mode); err != nil {
		v.warn(fmt.Sprintf("install: cannot create directory '%s': %v", p, rootErr(err)))
		v.Exit(1)
	}
}

// rootErr is the reason inside a path error, which names the path under a
// test root rather than the node's.
func rootErr(err error) error {
	if pe, ok := err.(*fs.PathError); ok {
		return pe.Err
	}
	return err
}

// loadConf reads /etc/fil-one/vpn.conf into the script's values. Parsed, not
// sourced: only the keys above, and only values made of address characters.
func (v *vpn) loadConf() {
	data, err := v.fs.Read(vpnConf)
	if err != nil {
		v.die("no " + vpnConf + "; this node has no VPN, or scripts/host/setup-vpn.sh has not run")
	}
	for _, line := range strings.Split(cmdSubst(string(data)), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key := sys.TrimSuffixLongest(line, "=")
		value := sys.TrimPrefixShortest(line, "=")
		if !isConfKey(key) {
			v.die(vpnConf + ": unknown key '" + key + "'")
		}
		for i := 0; i < len(value); i++ {
			c := value[i]
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c == '.' || c == '/' || c == ' ') {
				v.die(vpnConf + ": unexpected value for " + key)
			}
		}
		v.set(key, value)
	}
	for _, key := range confKeys {
		if v.get(key) == "" {
			v.die(vpnConf + " has no " + key + "; run scripts/host/setup-vpn.sh again")
		}
	}
}

func isConfKey(k string) bool {
	for _, c := range confKeys {
		if c == k {
			return true
		}
	}
	return false
}

// --- Network state -----------------------------------------------------------

var tunLinkRE = regexp.MustCompile(`^filone-tun[12]$`)

// routeTunnel is which tunnel the VPC route points at: "1", "2", or "". A
// failure of ip ends the run with its status, as set -e does.
func (v *vpn) routeTunnel() string {
	r := v.orExit(v.Exec(sys.Cmd{Argv: []string{"ip", "-4", "route", "show", "exact", v.get("VPN_VPC_CIDR")}, Stderr: v.Stderr}))
	return v.routeTunnelOf(string(r.Stdout))
}

func (v *vpn) routeTunnelOf(out string) string {
	site := v.get("VPN_SITE_PRIVATE_ADDRESS")
	for _, line := range sys.Lines(out) {
		f := awkFields(line)
		if len(f) > 0 && f[0] == "unreachable" {
			continue
		}
		dev, src := "", ""
		for i := 0; i < len(f)-1; i++ {
			if f[i] == "dev" {
				dev = f[i+1]
			}
			if f[i] == "src" {
				src = f[i+1]
			}
		}
		if src == site && tunLinkRE.MatchString(dev) {
			return dev[len(dev)-1:]
		}
	}
	return ""
}

// ensureFallbackRoute keeps the route that loses to the tunnel's and refuses
// VPC traffic when the tunnel's is gone.
func (v *vpn) ensureFallbackRoute() {
	cidr := v.get("VPN_VPC_CIDR")
	r := v.Exec(sys.Cmd{Argv: []string{"ip", "-4", "route", "show", "exact", cidr}, Stderr: v.Stderr})
	for _, line := range sys.Lines(string(r.Stdout)) {
		if strings.HasPrefix(line, "unreachable ") && strings.Contains(line[len("unreachable "):], " metric "+fallbackMetric) {
			return
		}
	}
	v.say("  restoring the fallback route for " + cidr)
	if v.Stream("ip", "route", "replace", "unreachable", cidr, "metric", fallbackMetric) != 0 {
		v.die("could not add the fallback route for " + cidr)
	}
}

func (v *vpn) moveRoute(n int) {
	cidr := v.get("VPN_VPC_CIDR")
	if v.Stream("ip", "route", "replace", cidr, "dev", tunnelLink(n), "src", v.get("VPN_SITE_PRIVATE_ADDRESS")) != 0 {
		v.die(fmt.Sprintf("could not route %s into tunnel %d", cidr, n))
	}
}

// saUp is whether tunnel n's IKE SA is established with its CHILD_SA
// installed.
func (v *vpn) saUp(n int) bool {
	name := "tunnel" + strconv.Itoa(n)
	sas, ok := v.outQuiet("swanctl", "--list-sas", "--ike", name)
	if !ok {
		return false
	}
	return hasLineWith(sas, name+": ", "ESTABLISHED") && hasLineWith(sas, "  "+name+": ", "INSTALLED")
}

// hasLineWith is grep -q "^<prefix>.*<word>".
func hasLineWith(text, prefix, word string) bool {
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, prefix) && strings.Contains(line[len(prefix):], word) {
			return true
		}
	}
	return false
}

// probeAnswers is whether AWS's inside address answers through tunnel n:
// three pings, of which one reply is enough. The inside /30 is the xfrm
// interface's own connected route, so this tests that tunnel whichever one the
// VPC route points at.
func (v *vpn) probeAnswers(n int) bool {
	return v.Quiet("ping", "-n", "-q", "-c", "3", "-W", "2", "-I", tunnelLink(n), v.get(fmt.Sprintf("VPN_TUNNEL%d_INSIDE_REMOTE", n)))
}

func (v *vpn) tunnelHealthy(n int) bool {
	if !v.saUp(n) {
		return false
	}
	return v.get("VPN_HEALTH_PING") == "false" || v.probeAnswers(n)
}

// --- up: the host network, from vpn.conf -------------------------------------

// mtu is VPN_TUNNEL_MTU as a number, as $((...)) reads it.
func (v *vpn) mtu() int {
	s := v.get("VPN_TUNNEL_MTU")
	n, err := strconv.Atoi(s)
	if err != nil {
		v.die("VPN_TUNNEL_MTU is '" + s + "', not a number")
	}
	return n
}

func (v *vpn) nftRuleset() string {
	mss := strconv.Itoa(v.mtu() - 40)
	tunnels := `{ "` + tunnelLink(1) + `", "` + tunnelLink(2) + `" }`
	cidr := v.get("VPN_VPC_CIDR")
	site := v.get("VPN_SITE_PRIVATE_ADDRESS")
	clients := strings.ReplaceAll(v.get("VPN_CLIENT_SOURCES"), " ", ", ")
	return `# Written by scripts/host/setup-vpn.sh. Replaced whole on every change.
table ip ` + nftTable + `
delete table ip ` + nftTable + `
table ip ` + nftTable + ` {
  set clients {
    type ipv4_addr
    flags interval
    elements = { ` + clients + ` }
  }

  # Ahead of Docker's and UFW's filter chains. A drop here is final; an accept
  # still passes through theirs.
  chain forward {
    type filter hook forward priority filter - 10; policy accept;
    iifname ` + tunnels + ` tcp flags syn / syn,rst tcp option maxseg size > ` + mss + ` tcp option maxseg size set ` + mss + `
    oifname ` + tunnels + ` tcp flags syn / syn,rst tcp option maxseg size > ` + mss + ` tcp option maxseg size set ` + mss + `
    iifname ` + tunnels + ` ct state established,related accept
    iifname ` + tunnels + ` drop
    oifname ` + tunnels + ` ip daddr != ` + cidr + ` drop
    oifname ` + tunnels + ` ip saddr != @clients drop
  }

  # Nothing in the VPC opens a connection to the node.
  chain input {
    type filter hook input priority filter - 10; policy accept;
    iifname ` + tunnels + ` ct state established,related accept
    iifname ` + tunnels + ` drop
  }

  # Before Docker's masquerade at srcnat. The first NAT chain that maps a
  # connection decides its source; later ones leave it alone.
  chain postrouting {
    type nat hook postrouting priority srcnat - 10; policy accept;
    oifname ` + tunnels + ` ip daddr ` + cidr + ` ip saddr != ` + site + ` snat to ` + site + `
  }
}
`
}

var (
	upFlagRE      = regexp.MustCompile(`[<,]UP[,>]`)
	ownFallbackRE = regexp.MustCompile(`^unreachable [^ ]* metric ` + fallbackMetric + ` *$`)
	tunRouteRE    = regexp.MustCompile(` dev filone-tun[12] `)
)

func (v *vpn) ensureXfrmLink(n int, uplink string) {
	link := tunnelLink(n)
	mtu := v.get("VPN_TUNNEL_MTU")
	details, _ := v.outQuiet("ip", "-d", "-o", "link", "show", "dev", link)
	if details != "" && !strings.Contains(details+" ", fmt.Sprintf("xfrm if_id 0x%d ", n)) {
		v.say(fmt.Sprintf("  replacing %s, which is not the xfrm interface for if_id %d", link, n))
		if v.Stream("ip", "link", "del", "dev", link) != 0 {
			v.die("could not remove " + link)
		}
		details = ""
	}
	if details == "" {
		v.say("  creating " + link)
		if v.Stream("ip", "link", "add", link, "type", "xfrm", "dev", uplink, "if_id", strconv.Itoa(n)) != 0 {
			v.die("could not create " + link)
		}
		details = v.Out("ip", "-d", "-o", "link", "show", "dev", link)
	}
	if !strings.Contains(details, " mtu "+mtu+" ") || !upFlagRE.MatchString(details) {
		v.say("  setting " + link + " mtu " + mtu + ", up")
		if v.Stream("ip", "link", "set", "dev", link, "mtu", mtu, "up") != 0 {
			v.die("could not bring up " + link)
		}
	}
	v.ensureAddress(link, v.get(fmt.Sprintf("VPN_TUNNEL%d_INSIDE_LOCAL", n)))
	key := "net.ipv4.conf." + link + ".rp_filter"
	if cur, _ := v.out("sysctl", "-n", key); cur != "2" {
		// Loose: AWS answers on whichever tunnel it prefers, which need not
		// be the one the route points at.
		if !v.noStdout("sysctl", "-q", "-w", key+"=2") {
			v.die("could not set rp_filter on " + link)
		}
	}
}

func (v *vpn) ensureAddress(link, address string) {
	r := v.orExit(v.Exec(sys.Cmd{Argv: []string{"ip", "-4", "-o", "addr", "show", "dev", link}, Stderr: v.Stderr}))
	var fourth []string
	for _, line := range sys.Lines(string(r.Stdout)) {
		f := awkFields(line)
		if len(f) >= 4 {
			fourth = append(fourth, f[3])
		} else {
			fourth = append(fourth, "")
		}
	}
	addresses := sys.TrimNewlines(strings.Join(fourth, "\n"))
	if addresses == address {
		return
	}
	v.say("  setting " + address + " on " + link)
	if addresses != "" && v.Stream("ip", "addr", "flush", "dev", link) != 0 {
		v.die("could not clear the addresses on " + link)
	}
	if v.Stream("ip", "addr", "add", address, "dev", link) != 0 {
		v.die("could not put " + address + " on " + link)
	}
}

func (v *vpn) bringUp() {
	r := v.orExit(v.Exec(sys.Cmd{Argv: []string{"ip", "-4", "route", "show", "default"}, Stderr: v.Stderr}))
	uplink := ""
lines:
	for _, line := range sys.Lines(string(r.Stdout)) {
		f := awkFields(line)
		for i := 0; i < len(f)-1; i++ {
			if f[i] == "dev" {
				uplink = f[i+1]
				break lines
			}
		}
	}
	if uplink == "" {
		v.die("no default route, so no uplink for the xfrm interfaces")
	}

	for n := 1; n <= 2; n++ {
		v.ensureXfrmLink(n, uplink)
	}

	details, _ := v.outQuiet("ip", "-d", "-o", "link", "show", "dev", siteLink)
	if !strings.Contains(details, " dummy ") {
		v.noStderr("ip", "link", "del", "dev", siteLink)
		v.say("  creating " + siteLink)
		if v.Stream("ip", "link", "add", siteLink, "type", "dummy") != 0 {
			v.die("could not create " + siteLink)
		}
	}
	if show, _ := v.out("ip", "-o", "link", "show", "dev", siteLink); !upFlagRE.MatchString(show) {
		if v.Stream("ip", "link", "set", "dev", siteLink, "up") != 0 {
			v.die("could not bring up " + siteLink)
		}
	}
	v.ensureAddress(siteLink, v.get("VPN_SITE_PRIVATE_ADDRESS")+"/32")

	// At boot nothing else may have created the secrets directory yet.
	v.installDir("/run/fil-one", 0o700)
	v.installDir(node.SecretsDir, 0o700)
	changed := v.installIfChanged(nftRuleset, []byte(v.nftRuleset()), 0o600)
	present := v.Quiet("nft", "list", "table", "ip", nftTable)
	if changed || !present {
		v.say("  loading nftables table " + nftTable)
		if v.Stream("nft", "-f", nftRuleset) != 0 {
			// Gone, so the next run loads its ruleset again rather than
			// taking the refused one for the table already loaded.
			v.removeOrExit(nftRuleset)
			v.die("nft refused the ruleset; the table loaded before stays as it was")
		}
	}

	v.ensureFallbackRoute()
	// A route already in a tunnel stays where the health check put it.
	r = v.Exec(sys.Cmd{Argv: []string{"ip", "-4", "route", "show", "exact", v.get("VPN_VPC_CIDR")}, Stderr: v.Stderr})
	if v.routeTunnelOf(string(r.Stdout)) == "" {
		v.say("  routing " + v.get("VPN_VPC_CIDR") + " into tunnel 1")
		v.moveRoute(1)
	}
}

// removeVPNRoutes removes the routes this script made for any CIDR but keep,
// or for every CIDR when keep is empty: into a tunnel, other than the inside
// /30s the kernel adds, or unreachable at the fallback metric.
func (v *vpn) removeVPNRoutes(keep string) {
	r := v.Exec(sys.Cmd{Argv: []string{"ip", "-4", "route", "show"}, Stderr: v.Stderr})
	type route struct{ destination, device string }
	var routes []route
	for _, line := range sys.Lines(string(r.Stdout)) {
		f := awkFields(line)
		first := ""
		if len(f) > 0 {
			first = f[0]
		}
		if first == "unreachable" {
			nf := len(f)
			second := ""
			if nf > 1 {
				second = f[1]
			}
			if second != keep && nf >= 2 && f[nf-1] == fallbackMetric && f[nf-2] == "metric" {
				routes = append(routes, route{second, "unreachable"})
			}
			continue
		}
		if first == keep || strings.Contains(line, " proto kernel ") {
			continue
		}
		for i := 1; i < len(f)-1; i++ {
			if f[i] == "dev" && tunLinkRE.MatchString(f[i+1]) {
				routes = append(routes, route{first, f[i+1]})
				break
			}
		}
	}
	for _, rt := range routes {
		if rt.destination == "" {
			continue
		}
		v.say("  removing the route to " + rt.destination)
		var code int
		if rt.device == "unreachable" {
			code = v.Stream("ip", "route", "del", "unreachable", rt.destination, "metric", fallbackMetric)
		} else {
			code = v.Stream("ip", "route", "del", rt.destination, "dev", rt.device)
		}
		if code != 0 {
			v.die("could not remove the route to " + rt.destination)
		}
	}
}

// removeStagedCopies removes the <file>.new and <file>.old copies a run that
// stopped while writing the set left behind. One may hold the keys.
func (v *vpn) removeStagedCopies() {
	for _, file := range stagedFiles {
		for _, copy := range []string{file + ".new", file + ".old"} {
			if !v.readable(copy) {
				continue
			}
			if !v.remove(copy) {
				v.die("could not remove " + copy)
			}
			v.say("  removed " + copy)
		}
	}
}

var (
	outsideLineRE = regexp.MustCompile(`^VPN_TUNNEL[12]_OUTSIDE_ADDRESS=`)
	dottedRE      = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$`)
)

// admittedAddresses is the tunnel addresses vpn.conf names, and any other
// address whose UFW rules carry this script's comment, sorted and unique. Not
// every word is an address; callers check. It fails when ufw status does.
func (v *vpn) admittedAddresses() ([]string, bool) {
	var lines []string
	if data, err := v.fs.Read(vpnConf); err == nil {
		for _, line := range sys.Lines(string(data)) {
			if loc := outsideLineRE.FindStringIndex(line); loc != nil {
				lines = append(lines, line[loc[1]:])
			}
		}
	}
	r := v.Exec(sys.Cmd{Argv: []string{"ufw", "status"}, Stderr: v.Stderr})
	for _, line := range sys.Lines(string(r.Stdout)) {
		if !strings.Contains(line, "# filone-vpn") {
			continue
		}
		for _, f := range awkFields(line) {
			if dottedRE.MatchString(f) {
				lines = append(lines, f)
				break
			}
		}
	}
	// sort -u, in the C locale's byte order.
	sort.Strings(lines)
	var words []string
	prev := "\x00"
	for _, l := range lines {
		if l == prev {
			continue
		}
		prev = l
		words = append(words, sys.Fields(l)...)
	}
	return words, r.OK()
}

// ufwAllow adds a rule; ufw skips a rule it already has, and says so.
func (v *vpn) ufwAllow(rule ...string) {
	words := strings.Join(rule, " ")
	out, ok := v.out(append([]string{"ufw", "allow"}, rule...)...)
	if !ok {
		v.die("ufw refused: allow " + words)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "Skipping") {
			return
		}
	}
	v.say("  ufw allow " + words)
}

// ufwDelete removes a rule. A delete of a rule that is already gone is fine;
// any other failure stops the run.
func (v *vpn) ufwDelete(rule ...string) {
	words := strings.Join(rule, " ")
	var buf bytes.Buffer
	r := v.Exec(sys.Cmd{Argv: append([]string{"ufw", "delete", "allow"}, rule...), Stdout: &buf, Stderr: &buf})
	out := sys.TrimNewlines(buf.String())
	gone := strings.Contains(out, "non-existent")
	if r.Code != 0 && !gone {
		v.die("ufw refused: delete allow " + words + ": " + strings.ReplaceAll(out+"\n", "\n", " "))
	}
	if !gone {
		v.say("  ufw delete allow " + words)
	}
}

// --- health and status ---------------------------------------------------------

func (v *vpn) health() bool {
	v.ensureFallbackRoute()
	active := v.routeTunnel()
	if active == "" {
		v.moveRoute(1)
		active = "1"
		v.say("the VPC route was missing; put it in tunnel 1")
	}
	a, _ := strconv.Atoi(active)
	other := 3 - a
	if v.tunnelHealthy(a) {
		return true
	}
	if v.tunnelHealthy(other) {
		v.moveRoute(other)
		v.say(fmt.Sprintf("tunnel %d is down; moved the database route to tunnel %d", a, other))
		return true
	}
	v.warn(fmt.Sprintf("both tunnels are down; the database route stays in tunnel %d", a))
	return false
}

// status prints one line per tunnel, with the outside address and the two
// inside addresses it was given together, so a pair set against the wrong
// tunnel shows next to AWS's own listing.
func (v *vpn) status() bool {
	ok := true
	active := v.routeTunnel()
	cidr := v.get("VPN_VPC_CIDR")
	v.say("VPN to " + cidr + " from " + v.get("VPN_SITE_PRIVATE_ADDRESS") + " (identity " + v.get("VPN_SITE_PUBLIC_ADDRESS") + ")")
	for n := 1; n <= 2; n++ {
		sa := "down"
		if v.saUp(n) {
			sa = "established"
		}
		var probe string
		switch {
		case v.get("VPN_HEALTH_PING") == "false":
			probe = "not probed"
		case v.probeAnswers(n):
			probe = "inside address answers"
		default:
			probe = "inside address does not answer"
		}
		carries := ""
		if active == strconv.Itoa(n) {
			carries = ", carries the route"
		}
		fmt.Fprintf(v.Stdout, "  tunnel %d  outside %s  inside %s to %s  %s: %s, %s%s\n", n,
			v.get(fmt.Sprintf("VPN_TUNNEL%d_OUTSIDE_ADDRESS", n)),
			v.get(fmt.Sprintf("VPN_TUNNEL%d_INSIDE_LOCAL", n)),
			v.get(fmt.Sprintf("VPN_TUNNEL%d_INSIDE_REMOTE", n)),
			tunnelLink(n), sa, probe, carries)
	}
	if active == "" {
		v.say("  no tunnel carries the route to " + cidr)
		ok = false
	} else if a, _ := strconv.Atoi(active); !v.tunnelHealthy(a) {
		v.say("  the tunnel carrying the route is down")
		ok = false
	}
	if v.Quiet("nft", "list", "table", "ip", nftTable) {
		v.say("  nftables table " + nftTable + " loaded; clients: " + v.get("VPN_CLIENT_SOURCES"))
	} else {
		v.say("  nftables table " + nftTable + " is missing: no source NAT, no MSS clamp")
		ok = false
	}
	timer, _ := v.outQuiet("systemctl", "is-active", healthTimer)
	v.say("  health check: " + timer)
	return ok
}

// --- down ----------------------------------------------------------------------

// down undoes what provisioning did, from whatever is left of it, so a second
// run and a run after a provisioning that stopped half-way both work. vpn.conf
// goes last: a down that stops on the way still finds the tunnel addresses in
// it. The packages stay installed, and so do the unit files, which every
// node's checkout installs and which do nothing without vpn.conf.
func (v *vpn) down() {
	// The health timer first, so nothing puts a route back.
	for _, unit := range []string{healthTimer, healthUnit, bootUnit, strongswanUnit} {
		if v.noStderr("systemctl", "is-enabled", "--quiet", unit) {
			v.say("  disabling and stopping " + unit)
			if !v.Quiet("systemctl", "disable", "--now", unit) {
				v.die("could not disable " + unit)
			}
		} else if v.Stream("systemctl", "is-active", "--quiet", unit) == 0 {
			v.say("  stopping " + unit)
			if v.Stream("systemctl", "stop", unit) != 0 {
				v.die("could not stop " + unit)
			}
		}
	}

	if v.Quiet("nft", "list", "table", "ip", nftTable) {
		v.say("  deleting nftables table " + nftTable)
		if v.Stream("nft", "delete", "table", "ip", nftTable) != 0 {
			v.die("could not delete nftables table " + nftTable)
		}
	}
	v.removeVPNRoutes("")
	for _, link := range []string{tunnelLink(1), tunnelLink(2), siteLink} {
		if !v.Quiet("ip", "link", "show", "dev", link) {
			continue
		}
		v.say("  removing " + link)
		if v.Stream("ip", "link", "del", "dev", link) != 0 {
			v.die("could not remove " + link)
		}
	}

	addresses, ok := v.admittedAddresses()
	if !ok {
		v.die("could not read ufw status")
	}
	for _, address := range addresses {
		if _, ok := ipv4ToInt(address); !ok {
			continue
		}
		v.ufwDelete("proto", "udp", "from", address, "to", "any", "port", "500,4500")
		v.ufwDelete("proto", "esp", "from", address, "to", "any")
	}

	v.removeStagedCopies()
	for _, file := range append(append([]string{}, strongswanFiles...), nftRuleset, restartPending, vpnConf) {
		if !v.readable(file) {
			continue
		}
		if !v.remove(file) {
			v.die("could not remove " + file)
		}
		v.say("  removed " + file)
	}
	v.say("VPN removed. strongSwan's packages stay installed.")
}

// --- Provisioning ----------------------------------------------------------------

// checkout is the node's checkout, whose systemd units provisioning installs.
// The bash script took the checkout it ran from; a binary takes the one the
// node is configured with: FILONE_CHECKOUT from the environment, as systemd
// passes it, or else from /etc/fil-one/node.conf.
func (v *vpn) checkout() string {
	if c := v.Getenv("FILONE_CHECKOUT"); c != "" {
		return c
	}
	if data, err := v.Files.Read(node.NodeConf); err == nil {
		if kv, err := sys.ParseEnvFile(string(data)); err == nil {
			c := ""
			for _, p := range kv {
				if p[0] == "FILONE_CHECKOUT" {
					c = p[1]
				}
			}
			if c != "" {
				return c
			}
		}
	}
	v.die("no checkout: set FILONE_CHECKOUT, or write it into " + node.NodeConf)
	return ""
}

func (v *vpn) requireAddress(name string) {
	val := v.get(name)
	if val == "" {
		v.fail("inputs", "set "+name)
	}
	if _, ok := ipv4ToInt(val); !ok {
		v.fail("inputs", name+" is '"+val+"', not an IPv4 address")
	}
}

func (v *vpn) provision() {
	// --- 1. Verify, changing nothing ---------------------------------------
	if v.UID != 0 {
		v.fail("root", "must run as root")
	}
	checkout := v.checkout()

	// Before anything else is read: the checkout, and vpn.conf, which the
	// health check reads under the VPN lock.
	v.TakeDeployLock()
	v.takeVPNLock(false)

	for _, name := range []string{"VPN_SITE_PUBLIC_ADDRESS", "VPN_SITE_PRIVATE_ADDRESS", "VPN_TUNNEL1_OUTSIDE_ADDRESS",
		"VPN_TUNNEL2_OUTSIDE_ADDRESS", "VPN_TUNNEL1_INSIDE_REMOTE", "VPN_TUNNEL2_INSIDE_REMOTE"} {
		// The site's private address may come as central lists it, with its /32.
		if name == "VPN_SITE_PRIVATE_ADDRESS" {
			v.set(name, strings.TrimSuffix(v.get(name), "/32"))
		}
		v.requireAddress(name)
	}
	if v.get("VPN_VPC_CIDR") == "" {
		v.set("VPN_VPC_CIDR", statedVPCCIDR)
	}
	for _, name := range []string{"VPN_VPC_CIDR", "VPN_TUNNEL1_INSIDE_LOCAL", "VPN_TUNNEL2_INSIDE_LOCAL"} {
		val := v.get(name)
		if val == "" {
			v.fail("inputs", "set "+name)
		}
		if !isCIDR(val) {
			v.fail("inputs", name+" is '"+val+"', not an IPv4 address with a prefix")
		}
	}
	// AWS gives each tunnel a /30; any other prefix would route more than the
	// tunnel's two inside addresses into it, the default route at /0.
	for _, name := range []string{"VPN_TUNNEL1_INSIDE_LOCAL", "VPN_TUNNEL2_INSIDE_LOCAL"} {
		if val := v.get(name); sys.TrimPrefixShortest(val, "/") != "30" {
			v.fail("inputs", name+" is '"+val+"', not an IPv4 address with the prefix /30")
		}
	}

	switch nat := v.get("VPN_BEHIND_NAT"); nat {
	case "true", "false":
	case "":
		v.fail("inputs", "set VPN_BEHIND_NAT to true when the public address is translated in front of this host, false when it is on the host")
	default:
		v.fail("inputs", "VPN_BEHIND_NAT is '"+nat+"'; it must be true or false")
	}
	if v.get("VPN_HEALTH_PING") == "" {
		v.set("VPN_HEALTH_PING", "true")
	}
	switch ping := v.get("VPN_HEALTH_PING"); ping {
	case "true", "false":
	default:
		v.fail("inputs", "VPN_HEALTH_PING is '"+ping+"'; it must be true or false")
	}
	if v.get("VPN_TUNNEL_MTU") == "" {
		mtu := "1446"
		if v.get("VPN_BEHIND_NAT") != "false" {
			mtu = "1438"
		}
		v.set("VPN_TUNNEL_MTU", mtu)
	}
	if mtu := v.get("VPN_TUNNEL_MTU"); !mtuOK(mtu) {
		v.fail("inputs", "VPN_TUNNEL_MTU is '"+mtu+"'; it must be between 1280 and 1446")
	}

	cidr := v.get("VPN_VPC_CIDR")
	if bits, _ := prefixBits(sys.TrimPrefixShortest(cidr, "/")); bits < 8 {
		v.fail("inputs", "VPN_VPC_CIDR "+cidr+" is wider than a /8")
	}
	if !(isNetwork(cidr) && isPrivate(sys.TrimSuffixShortest(cidr, "/"))) {
		v.fail("inputs", "VPN_VPC_CIDR "+cidr+" is not a private network address with its host bits clear")
	}
	if cidr != statedVPCCIDR && v.get("VPN_VPC_CIDR_OVERRIDE") != "true" {
		v.fail("inputs", "VPN_VPC_CIDR is "+cidr+", but central's VPN document states "+statedVPCCIDR+".\n"+
			"       Leave VPN_VPC_CIDR unset, or set VPN_VPC_CIDR_OVERRIDE=true to route another CIDR")
	}
	site := v.get("VPN_SITE_PRIVATE_ADDRESS")
	if !isPrivate(site) {
		v.fail("inputs", "VPN_SITE_PRIVATE_ADDRESS "+site+" is not a private address")
	}
	if inNetwork(site, cidr) {
		v.fail("inputs", "VPN_SITE_PRIVATE_ADDRESS "+site+" is inside VPN_VPC_CIDR "+cidr)
	}
	public := v.get("VPN_SITE_PUBLIC_ADDRESS")
	outside := [3]string{"", v.get("VPN_TUNNEL1_OUTSIDE_ADDRESS"), v.get("VPN_TUNNEL2_OUTSIDE_ADDRESS")}
	if outside[1] == outside[2] {
		v.fail("inputs", "the two tunnel outside addresses are the same")
	}
	inside := [3]string{"", v.get("VPN_TUNNEL1_INSIDE_LOCAL"), v.get("VPN_TUNNEL2_INSIDE_LOCAL")}
	for n := 1; n <= 2; n++ {
		remoteVar := fmt.Sprintf("VPN_TUNNEL%d_INSIDE_REMOTE", n)
		localVar := fmt.Sprintf("VPN_TUNNEL%d_INSIDE_LOCAL", n)
		remote := v.get(remoteVar)
		if !(inNetwork(remote, inside[n]) && remote != sys.TrimSuffixShortest(inside[n], "/")) {
			v.fail("inputs", remoteVar+" "+remote+" is not another address in "+localVar+" "+inside[n])
		}
	}
	// Each tunnel needs a /30 of its own: on a shared one, both interfaces
	// would claim the same connected route.
	if overlaps(inside[1], inside[2]) {
		v.fail("inputs", "VPN_TUNNEL1_INSIDE_LOCAL "+inside[1]+" and VPN_TUNNEL2_INSIDE_LOCAL "+inside[2]+" overlap")
	}

	v.readKeys(public, outside)

	// strongSwan's packages, once the inputs pass, and only the missing ones.
	var missing []string
	for _, pkg := range strongswanPackages {
		st, _ := v.outQuiet("dpkg-query", "-W", "-f=${Status}", pkg)
		if !strings.Contains(st, "install ok installed") {
			missing = append(missing, pkg)
		}
	}
	if len(missing) > 0 {
		list := strings.Join(missing, " ")
		v.say("  installing " + list)
		env := v.Env.With("DEBIAN_FRONTEND=noninteractive")
		if v.Exec(sys.Cmd{Argv: []string{"apt-get", "update", "-q"}, Env: env, Stderr: v.Stderr}).Code != 0 ||
			v.Exec(sys.Cmd{Argv: append([]string{"apt-get", "install", "-y", "-q", "--no-install-recommends"}, missing...), Env: env, Stderr: v.Stderr}).Code != 0 {
			v.fail("packages", "could not install "+list)
		}
	}

	for _, tool := range []string{"swanctl", "ip", "nft", "ufw", "sysctl", "ping", "docker", "base64"} {
		if !v.onPath(tool) {
			v.fail("tools", tool+" is not installed")
		}
	}
	if st, _ := v.outQuiet("systemctl", "show", "-p", "LoadState", "--value", strongswanUnit); st != "loaded" {
		v.fail("strongswan", strongswanUnit+" is not installed, though "+strings.Join(strongswanPackages, " ")+" are")
	}
	if v.Stream("systemctl", "is-active", "--quiet", "strongswan-starter.service") == 0 {
		v.fail("strongswan", "strongswan-starter.service, the legacy ipsec.conf daemon, is running and would\n"+
			"       compete for the tunnels. Stop and disable it")
	}

	ufwStatus, ok := v.out("ufw", "status", "verbose")
	if !ok {
		v.fail("ufw", "could not read ufw status")
	}
	active, outgoing := false, false
	for _, line := range strings.Split(ufwStatus, "\n") {
		if line == "Status: active" {
			active = true
		}
		if strings.HasPrefix(line, "Default: ") && strings.Contains(line[len("Default: "):], "allow (outgoing)") {
			outgoing = true
		}
	}
	if !active {
		v.fail("ufw", "ufw is not active")
	}
	if !outgoing {
		v.fail("ufw", "ufw does not allow outgoing traffic by default, and this script adds only inbound rules")
	}

	if fwd, _ := v.out("sysctl", "-n", "net.ipv4.ip_forward"); fwd != "1" {
		v.fail("forwarding", "net.ipv4.ip_forward is off, so no container can reach the tunnel. Docker turns it on when it starts")
	}

	// One line per address: the link, then the address with its prefix.
	r := v.orExit(v.Exec(sys.Cmd{Argv: []string{"ip", "-4", "-o", "addr", "show"}, Stderr: v.Stderr}))
	var hostLinks [][2]string
	for _, line := range sys.Lines(string(r.Stdout)) {
		f := awkFields(line)
		var l [2]string
		if len(f) > 1 {
			l[0] = f[1]
		}
		if len(f) > 3 {
			l[1] = f[3]
		}
		hostLinks = append(hostLinks, l)
	}
	onHost := false
	for _, l := range hostLinks {
		if strings.HasPrefix(l[1], public+"/") {
			onHost = true
		}
	}
	nat := v.get("VPN_BEHIND_NAT")
	if nat == "false" && !onHost {
		v.fail("public address", "VPN_BEHIND_NAT is false but "+public+" is not on this host")
	} else if nat == "true" && onHost {
		v.fail("public address", "VPN_BEHIND_NAT is true but "+public+" is on this host")
	}

	// Nothing else may route the VPC or any part of it, and no address on the
	// host may sit inside it. 'root' lists the VPC's own prefix and every
	// longer one in it. This script's own unreachable routes, at the fallback
	// metric, are exempt. ip ends each route line with a space, so the pattern
	// allows trailing spaces.
	r = v.Exec(sys.Cmd{Argv: []string{"ip", "-4", "route", "show", "root", cidr}, Stderr: v.Stderr})
	var others []string
	for _, line := range sys.Lines(string(r.Stdout)) {
		if ownFallbackRE.MatchString(line) || tunRouteRE.MatchString(line) {
			continue
		}
		others = append(others, line)
	}
	if existing := sys.TrimNewlines(strings.Join(others, "\n")); existing != "" {
		v.fail("routes", "something else routes "+cidr+": "+existing)
	}
	for _, l := range hostLinks {
		address := strings.Trim(l[1], " \t")
		if address == "" || address == site+"/32" {
			continue
		}
		if inNetwork(sys.TrimSuffixShortest(address, "/"), cidr) {
			v.fail("routes", address+" on this host is inside "+cidr)
		}
	}

	// No address on the host may overlap a tunnel's inside /30, either way
	// round: the /30's connected route on the tunnel interface would take the
	// host's own traffic to the addresses it covers. That covers the host's
	// networks and every Docker bridge, whose gateway address is on the host.
	// The tunnel interfaces hold their own /30s after a first run, so they are
	// exempt.
	for _, l := range hostLinks {
		link, address := readFields(l[0] + " " + l[1])
		if address == "" {
			continue
		}
		link = sys.TrimSuffixShortest(link, "@")
		if link == tunnelLink(1) || link == tunnelLink(2) {
			continue
		}
		for _, in := range inside[1:] {
			if overlaps(address, in) {
				v.fail("host addresses", address+" on "+link+" overlaps the tunnel inside network "+in)
			}
		}
	}

	// The container subnets allowed into the tunnel, from Docker.
	networks := v.get("VPN_DOCKER_NETWORKS")
	if networks == "" {
		networks = "filone"
	}
	var sources []string
	for _, network := range sys.Fields(networks) {
		subnets, ok := v.outQuiet("docker", "network", "inspect", "-f", "{{range .IPAM.Config}}{{.Subnet}} {{end}}", network)
		if !ok {
			v.fail("docker networks", "there is no Docker network '"+network+"'")
		}
		for _, subnet := range sys.Fields(subnets) {
			if !isCIDR(subnet) {
				continue // an IPv6 subnet
			}
			// Either way round: a subnet wider than the VPC holds it whole,
			// and the tunnel's more specific route would take its
			// containers' own addresses.
			if inNetwork(sys.TrimSuffixShortest(subnet, "/"), cidr) || inNetwork(sys.TrimSuffixShortest(cidr, "/"), subnet) {
				v.fail("docker networks", "network '"+network+"' uses "+subnet+", which overlaps "+cidr)
			}
			sources = append(sources, subnet)
		}
	}
	if len(sources) == 0 {
		v.fail("docker networks", "no IPv4 subnet on "+networks)
	}
	v.set("VPN_CLIENT_SOURCES", strings.Join(sources, " "))

	// Every Docker network's subnets, listed in VPN_DOCKER_NETWORKS or not,
	// against each tunnel's inside /30, either way round: the /30's connected
	// route would take the containers' addresses it covers. A bridge's gateway
	// is on the host and was checked above; this also covers drivers with no
	// host address.
	all, ok := v.out("docker", "network", "ls", "-q")
	if !ok {
		v.fail("docker networks", "could not list Docker's networks")
	}
	networkSubnets := ""
	if all != "" {
		networkSubnets, ok = v.out(append([]string{"docker", "network", "inspect", "-f", "{{.Name}} {{range .IPAM.Config}}{{.Subnet}} {{end}}"}, sys.Fields(all)...)...)
		if !ok {
			v.fail("docker networks", "could not read the subnets of Docker's networks")
		}
	}
	for _, line := range strings.Split(networkSubnets, "\n") {
		network, subnets := readFields(line)
		for _, subnet := range sys.Fields(subnets) {
			if !isCIDR(subnet) {
				continue // an IPv6 subnet
			}
			for _, in := range inside[1:] {
				if overlaps(subnet, in) {
					v.fail("docker networks", "network '"+network+"' uses "+subnet+", which overlaps the tunnel inside network "+in)
				}
			}
		}
	}

	// The outside addresses a previous run admitted, whose rules go if they
	// changed: those vpn.conf names and any other whose rules carry this
	// script's comment, so an address a stopped run admitted goes too though
	// vpn.conf never recorded it.
	previousOutside, ok := v.admittedAddresses()
	if !ok {
		v.die("could not read ufw status")
	}

	// --- 2. strongSwan's configuration, rendered -----------------------------
	// Compared with what is installed here, and written only in section 4,
	// once the firewall and the host network are applied.

	v.installDir("/etc/fil-one", 0o755)
	v.installDir("/etc/swanctl/conf.d", 0o755)
	v.installDir("/etc/strongswan.d", 0o755)
	v.installDir("/run/fil-one", 0o700)
	v.installDir("/run/fil-one/secrets", 0o700)
	v.removeStagedCopies()

	// A changed file means a restart. The marker records it before anything on
	// the host changes, so a run that stops on the way leaves the restart to
	// the next.
	for _, file := range strongswanFiles {
		if v.stateOf(file, v.render(file), fileMode(file)) == stateContent {
			if !v.write(restartPending, nil, 0o600) {
				v.die("could not write " + restartPending)
			}
			break
		}
	}

	// --- 3. Firewall --------------------------------------------------------
	for _, old := range previousOutside {
		if _, ok := ipv4ToInt(old); !ok {
			continue
		}
		if old == outside[1] || old == outside[2] {
			continue
		}
		v.ufwDelete("proto", "udp", "from", old, "to", "any", "port", "500,4500")
		v.ufwDelete("proto", "esp", "from", old, "to", "any")
	}
	for n := 1; n <= 2; n++ {
		comment := fmt.Sprintf("filone-vpn tunnel %d", n)
		v.ufwAllow("proto", "udp", "from", outside[n], "to", "any", "port", "500,4500", "comment", comment)
		v.ufwAllow("proto", "esp", "from", outside[n], "to", "any", "comment", comment)
	}

	// --- 4. Host network ----------------------------------------------------
	v.bringUp()
	v.writeSet()
	v.psk = [3]string{}

	// The routes boot and the health check no longer own.
	v.removeVPNRoutes(cidr)

	// --- 5. Units and strongSwan --------------------------------------------
	v.Checkout = checkout
	v.SyncSystemdUnits()

	if v.readable(restartPending) || v.Stream("systemctl", "is-active", "--quiet", strongswanUnit) != 0 {
		v.say("  restarting " + strongswanUnit)
		if v.Stream("systemctl", "is-enabled", "--quiet", strongswanUnit) != 0 {
			v.orExit(v.Exec(sys.Cmd{Argv: []string{"systemctl", "enable", strongswanUnit}, Stderr: v.Stderr}))
		}
		if v.Stream("systemctl", "restart", strongswanUnit) != 0 {
			v.die(strongswanUnit + " did not start")
		}
	}

	// charon answers on its vici socket once it is up; then it must offer
	// what central pins, which only the openssl and gcm plugins provide.
	algorithms := ""
	for i := 0; i < 20; i++ {
		var ok bool
		algorithms, ok = v.outQuiet("swanctl", "--list-algs")
		if ok {
			break
		}
		v.Sleep(500 * time.Millisecond)
	}
	if algorithms == "" {
		v.die("charon did not answer on its vici socket")
	}
	for _, alg := range []string{"AES_GCM_16", "PRF_HMAC_SHA2_384", "ECP_384", "ECP_521"} {
		if !strings.Contains(algorithms, alg+"[") {
			v.die("charon offers no " + alg + ". Install libstrongswan-standard-plugins (Debian 12, Ubuntu 24.04)")
		}
	}
	connections, ok := v.out("swanctl", "--list-conns")
	if !ok {
		v.die("could not list charon's connections")
	}
	for n := 1; n <= 2; n++ {
		if !hasLineWith(connections, fmt.Sprintf("tunnel%d: ", n), "") {
			v.die("charon did not load both tunnels from " + swanctlConf + "; 'journalctl -u " + strongswanUnit + "' says why")
		}
	}
	// charon runs the configuration on disk, so the marker goes. Any failed
	// check above has already stopped the run with the marker in place.
	if v.readable(restartPending) {
		v.removeOrExit(restartPending)
	}

	// The boot unit's 'up' takes the VPN lock, and the enable below starts it.
	v.releaseVPNLock()

	for _, unit := range []string{bootUnit, healthTimer} {
		if v.Stream("systemctl", "is-enabled", "--quiet", unit) != 0 {
			v.say("  enabling " + unit)
			if !v.noStdout("systemctl", "enable", "--now", unit) {
				v.die("could not enable " + unit)
			}
		}
	}

	v.say("VPN provisioned. The tunnels come up as AWS answers; check them with:")
	v.say("  scripts/host/setup-vpn.sh status")
}

func mtuOK(s string) bool {
	if len(s) < 3 || len(s) > 4 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	n, _ := strconv.Atoi(s)
	return n >= 1280 && n <= 1446
}

// onPath is `command -v tool`: an executable file of that name in a
// directory of PATH.
func (v *vpn) onPath(tool string) bool {
	for _, dir := range strings.Split(v.Getenv("PATH"), ":") {
		if dir == "" {
			dir = "."
		}
		fi, err := v.Files.Stat(dir + "/" + tool)
		if err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return true
		}
	}
	return false
}

// readKeys reads the two pre-shared keys into this run only, and checks them
// without printing them: a message names the file or path, never the value.
func (v *vpn) readKeys(public string, outside [3]string) {
	switch source := v.get("VPN_PSK_SOURCE"); source {
	case "files":
		for n := 1; n <= 2; n++ {
			fileVar := fmt.Sprintf("VPN_TUNNEL%d_PSK_FILE", n)
			file := v.get(fileVar)
			if file == "" {
				v.fail("pre-shared keys", fmt.Sprintf("set %s to the file holding tunnel %d's key", fileVar, n))
			}
			data, err := v.fs.Read(file)
			if err != nil {
				v.fail("pre-shared keys", "cannot read "+file)
			}
			v.psk[n] = cmdSubst(string(data))
		}
	case "openbao":
		// bao_get needs only the OpenBao container and the host token, not
		// the node's checkout configuration.
		for n := 1; n <= 2; n++ {
			field := fmt.Sprintf("tunnel%d_psk", n)
			var value string
			if sys.Catch(func() { value = v.BaoGet("vpn", field) }) != 0 {
				v.fail("pre-shared keys", "cannot read "+node.BaoMount+"/vpn#"+field)
			}
			v.psk[n] = cmdSubst(value)
		}
	case "":
		for n := 1; n <= 2; n++ {
			fileVar := fmt.Sprintf("VPN_TUNNEL%d_PSK_FILE", n)
			if v.get(fileVar) != "" {
				v.fail("inputs", fileVar+" is set but VPN_PSK_SOURCE is not; set VPN_PSK_SOURCE=files to install new keys")
			}
		}
		// The keys a previous run installed, while they still belong to the
		// same two tunnel addresses.
		data, err := v.fs.Read(swanctlSecrets)
		if err != nil {
			v.fail("inputs", "set VPN_PSK_SOURCE to files or openbao; this node has no installed keys to keep")
		}
		installed := cmdSubst(string(data))
		for n := 1; n <= 2; n++ {
			block := secretsBlock(installed, fmt.Sprintf("ike-tunnel%d", n))
			id1 := thirdFieldOf(block, "id-1")
			id2 := thirdFieldOf(block, "id-2")
			if !(id1 == public && id2 == outside[n]) {
				v.fail("pre-shared keys", fmt.Sprintf("tunnel %d's installed key belongs to %s from %s,\n       not %s from %s. Give the new keys with VPN_PSK_SOURCE=files",
					n, orElse(id2, "no address"), orElse(id1, "no address"), outside[n], public))
			}
			value := strings.TrimPrefix(thirdFieldOf(block, "secret"), "0s")
			key, ok := gnuBase64Decode(value + "\n")
			if !ok {
				v.fail("pre-shared keys", fmt.Sprintf("tunnel %d's installed key in %s does not decode", n, swanctlSecrets))
			}
			v.psk[n] = cmdSubst(string(key))
		}
	default:
		v.fail("inputs", "VPN_PSK_SOURCE is '"+source+"'; it must be files or openbao")
	}
	for n := 1; n <= 2; n++ {
		if v.psk[n] == "" {
			v.fail("pre-shared keys", fmt.Sprintf("tunnel %d's key is empty", n))
		}
		if !sys.AllGraph(v.psk[n]) {
			v.fail("pre-shared keys", fmt.Sprintf("tunnel %d's key holds whitespace or control characters", n))
		}
	}
	if v.psk[1] == v.psk[2] {
		v.fail("pre-shared keys", "the two tunnels have the same key")
	}
}

func orElse(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// secretsBlock is the lines between `<name> {` and the first `}` after it,
// as the bash script's awk program picks them.
func secretsBlock(text, name string) string {
	var out []string
	on := false
	for _, line := range sys.Lines(text + "\n") {
		f := awkFields(line)
		if len(f) >= 2 && f[0] == name && f[1] == "{" {
			on = true
			continue
		}
		if on && len(f) > 0 && f[0] == "}" {
			break
		}
		if on {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// thirdFieldOf is $(awk '$1 == "<key>" { print $3 }'): the third field of
// every line whose first is key, one per line.
func thirdFieldOf(text, key string) string {
	var out []string
	for _, line := range sys.Lines(text + "\n") {
		f := awkFields(line)
		if len(f) > 0 && f[0] == key {
			if len(f) > 2 {
				out = append(out, f[2])
			} else {
				out = append(out, "")
			}
		}
	}
	return sys.TrimNewlines(strings.Join(out, "\n"))
}

// gnuBase64Decode decodes as GNU base64 -d does: newlines ignored, and the
// input read as padded groups of four, one after another.
func gnuBase64Decode(s string) ([]byte, bool) {
	s = strings.ReplaceAll(s, "\n", "")
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '/' || c == '=') {
			return nil, false
		}
	}
	if len(s)%4 != 0 {
		return nil, false
	}
	var out []byte
	for i := 0; i < len(s); i += 4 {
		b, err := base64.StdEncoding.DecodeString(s[i : i+4])
		if err != nil {
			return nil, false
		}
		out = append(out, b...)
	}
	return out, true
}

// --- strongSwan's files ----------------------------------------------------------

// charonConf: routes come from this script, not from charon: with 0.0.0.0/0
// traffic selectors, charon's own route would take every packet on the host.
const charonConfText = `# Written by scripts/host/setup-vpn.sh.
charon {
  install_routes = no
}
`

func (v *vpn) swanctlConnections() string {
	public := v.get("VPN_SITE_PUBLIC_ADDRESS")
	// On the host the address can be pinned; behind NAT the host's own
	// address is a private one strongSwan finds itself.
	localAddrs := ""
	if v.get("VPN_BEHIND_NAT") != "true" {
		localAddrs = "    local_addrs = " + public
	}
	var b strings.Builder
	b.WriteString("# Written by scripts/host/setup-vpn.sh.\nconnections {\n")
	for n := 1; n <= 2; n++ {
		outside := v.get(fmt.Sprintf("VPN_TUNNEL%d_OUTSIDE_ADDRESS", n))
		fmt.Fprintf(&b, `  tunnel%[1]d {
    version = 2
%[2]s
    remote_addrs = %[3]s
    proposals = %[4]s
    keyingtries = 0
    mobike = no
    dpd_delay = 10s
    local {
      auth = psk
      id = %[5]s
    }
    remote {
      auth = psk
      id = %[3]s
    }
    children {
      tunnel%[1]d {
        local_ts = 0.0.0.0/0
        remote_ts = 0.0.0.0/0
        esp_proposals = %[6]s
        if_id_in = %[1]d
        if_id_out = %[1]d
        start_action = start
        dpd_action = restart
        close_action = start
      }
    }
  }
`, n, localAddrs, outside, ikeProposals, public, espProposals)
	}
	b.WriteString("}\n")
	return b.String()
}

func (v *vpn) swanctlSecrets() string {
	public := v.get("VPN_SITE_PUBLIC_ADDRESS")
	var b strings.Builder
	b.WriteString("# Written by scripts/host/setup-vpn.sh.\nsecrets {\n")
	for n := 1; n <= 2; n++ {
		b.WriteString(fmt.Sprintf("  ike-tunnel%d {\n", n))
		b.WriteString("    id-1 = " + public + "\n")
		b.WriteString("    id-2 = " + v.get(fmt.Sprintf("VPN_TUNNEL%d_OUTSIDE_ADDRESS", n)) + "\n")
		b.WriteString("    secret = 0s" + base64.StdEncoding.EncodeToString([]byte(v.psk[n])) + "\n")
		b.WriteString("  }\n")
	}
	b.WriteString("}\n")
	return b.String()
}

func fileMode(file string) fs.FileMode {
	if file == charonConf {
		return 0o644
	}
	return 0o600
}

func (v *vpn) render(file string) []byte {
	switch file {
	case charonConf:
		return []byte(charonConfText)
	case swanctlConf:
		return []byte(v.swanctlConnections())
	case swanctlSecrets:
		return []byte(v.swanctlSecrets())
	case vpnConf:
		var b strings.Builder
		for _, key := range confKeys {
			b.WriteString(key + "=" + v.get(key) + "\n")
		}
		return []byte(b.String())
	}
	return nil
}

// writeSet writes strongSwan's files and vpn.conf, which boot and the health
// check apply from now on, as one set, so that a reboot after a failed run
// finds either all new or all old. Each changed file is written beside itself
// as <file>.new, which no include pattern matches, and only once all are
// written are they renamed into place, so a failed write leaves every one as
// it was. Each one being replaced is first copied beside itself as
// <file>.old, so a failed rename, which within one filesystem is close to
// impossible, puts back the files renamed before it, removes those it
// created, and leaves the set as it was. The restart marker cannot cover that
// case, since a reboot clears it and strongSwan then loads the files as they
// stand. A file whose mode or owner alone drifted is written again without a
// restart.
func (v *vpn) writeSet() {
	var staged []string
	for _, file := range stagedFiles {
		mode := fileMode(file)
		data := v.render(file)
		if v.stateOf(file, data, mode) == stateSame {
			continue
		}
		ok := v.write(file+".new", data, mode)
		if ok {
			if current, err := v.fs.Read(file); err == nil {
				ok = v.write(file+".old", current, mode)
			}
		}
		if !ok {
			v.removeOrExit(file+".new", file+".old")
			for _, s := range staged {
				v.removeOrExit(s+".new", s+".old")
			}
			v.die("could not write " + file)
		}
		staged = append(staged, file)
	}
	// A copy rm cannot remove is left for the next run's
	// removeStagedCopies; the error that matters is the rename.
	var renamed []string
	unmoved := ""
	for _, file := range staged {
		switch {
		case unmoved != "":
			v.remove(file + ".new")
			v.remove(file + ".old")
		case v.rename(file+".new", file):
			renamed = append(renamed, file)
		default:
			unmoved = file
			v.remove(file + ".new")
			v.remove(file + ".old")
		}
	}
	if unmoved != "" {
		var unrestored []string
		for _, file := range renamed {
			var ok bool
			if v.readable(file + ".old") {
				ok = v.rename(file+".old", file)
			} else {
				ok = v.remove(file)
			}
			if !ok {
				unrestored = append(unrestored, file)
			}
		}
		if len(unrestored) > 0 {
			v.die("could not move " + unmoved + ".new into place, nor put back " + strings.Join(unrestored, " ") + "; re-run before a reboot")
		}
		v.die("could not move " + unmoved + ".new into place; every file is as it was")
	}
	for _, file := range renamed {
		v.remove(file + ".old")
		v.say("  wrote " + file)
	}
}
