package setupvpn

// The port of tests/setup-vpn.testlib.sh: stand-ins for ip, nft, ufw,
// swanctl, systemctl, sysctl, ping, docker, dpkg-query and apt-get that answer
// from a stub state in memory and log every call, a file layer that logs each
// write, rename and removal and can fail one of them, and the helpers the
// cases check with. Each case runs the command in-process against its own
// temporary root.
//
// Nothing here reaches a real gateway: the stubs stand in for strongSwan's SA
// state and the pings through each tunnel.

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

// Documentation addresses (RFC 5737) for anything public, link-local /30s for
// the inside addresses, and private ranges no real configuration uses.
const (
	PUBLIC         = "192.0.2.10"
	TUNNEL1        = "198.51.100.1"
	TUNNEL2        = "198.51.100.2"
	TUNNEL3        = "198.51.100.3"
	TUNNEL4        = "198.51.100.4"
	INSIDE1_LOCAL  = "169.254.200.2/30"
	INSIDE1_REMOTE = "169.254.200.1"
	INSIDE2_LOCAL  = "169.254.200.6/30"
	INSIDE2_REMOTE = "169.254.200.5"
	// The VPC side central's VPN document states, which the script pins.
	VPC        = "10.20.192.0/18"
	OTHER_VPC  = "10.99.0.0/18"
	SITE       = "10.98.0.7"
	CONTAINERS = "172.31.0.0/16"
	// Two keys shaped like AWS's, made up for the test.
	PSK1_VALUE = "test_key.one_K9f2Lq7"
	PSK2_VALUE = "test_key.two_X3m8Rv1"

	SWAN    = "/etc/swanctl/conf.d/filone-vpn.conf"
	SECRETS = "/etc/swanctl/conf.d/filone-vpn-secrets.conf"
	NFT     = "/run/fil-one/vpn-nftables.conf"

	TUNNELS = `{ "filone-tun1", "filone-tun2" }`

	// Anything that would change the host.
	CHANGES = `^(.*apt-get install|install -m|ip (link (add|set|del)|addr (add|flush)|route replace)|nft -f|sysctl -q|ufw-change|systemctl (restart|start|stop|enable|disable|daemon-reload)|rm .*/etc/)`

	deployLock = "/run/fil-one/deploy.lock"
	vpnLock    = "/run/fil-one/vpn.lock"
)

// --- Stub state ------------------------------------------------------------------

type stubLink struct {
	typ, ifID, mtu string
	up             bool
	addrs          []string
	hasAddrs       bool
}

// stub is what the bash test kept in files under $STUB_STATE.
type stub struct {
	mu    sync.Mutex
	root  *sys.Files
	calls []string

	uid          int
	eth0         string
	links        map[string]*stubLink
	routes       []string
	nftLoaded    bool
	nftRefuses   bool
	ufwStatus    string
	ufwRules     []string
	ufwComments  map[string]string
	ufwDelFails  bool
	saUp         map[int]bool
	ping         map[string]bool
	sysctl       map[string]string
	enabled      map[string]bool
	active       map[string]bool
	noStrongswan bool
	restartFails bool
	docker       map[string]string
	bao          map[string]string
	packages     []string
	aptFails     bool
	algs         string
	conns        string
}

func (s *stub) log(line string) { s.calls = append(s.calls, line) }

func res(code int, stdout, stderr string) sys.Result {
	return sys.Result{Code: code, Stdout: []byte(stdout), Stderr: []byte(stderr)}
}

func envOf(env []string, k string) string {
	for _, kv := range env {
		if strings.HasPrefix(kv, k+"=") {
			return kv[len(k)+1:]
		}
	}
	return ""
}

// run answers one command as the bash stubs did.
func (s *stub) run(c sys.Cmd) sys.Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := c.Argv
	if a[0] == "apt-get" {
		s.log("DEBIAN_FRONTEND=" + envOf(c.Env, "DEBIAN_FRONTEND") + " " + strings.Join(a, " "))
	} else if a[0] != "dpkg-query" {
		s.log(strings.Join(a, " "))
	}
	arg := func(i int) string {
		if i < len(a) {
			return a[i]
		}
		return ""
	}
	switch a[0] {
	case "ip":
		return s.ip(a[1:])
	case "nft":
		switch arg(1) {
		case "list":
			if s.nftLoaded {
				return res(0, "", "")
			}
			return res(1, "", "")
		case "delete":
			if s.nftLoaded {
				s.nftLoaded = false
				return res(0, "", "")
			}
			return res(1, "", "")
		case "-f":
			// Like nft, refuses a ruleset file that is not there, and any
			// ruleset while nftRefuses.
			if !s.root.IsFile(arg(2)) || s.nftRefuses {
				return res(1, "", "")
			}
			s.nftLoaded = true
			return res(0, "", "")
		}
		return res(2, "", "")
	case "ufw":
		return s.ufw(a[1:])
	case "swanctl":
		switch arg(1) {
		case "--list-sas":
			name := arg(3)
			n, _ := strconv.Atoi(strings.TrimPrefix(name, "tunnel"))
			if !s.saUp[n] {
				return res(0, "", "")
			}
			return res(0, fmt.Sprintf("%s: #%d, ESTABLISHED, IKEv2, 0123456789abcdef_i* fedcba9876543210_r\n  AES_GCM_16-256/PRF_HMAC_SHA2_384/ECP_384\n  %s: #%d, reqid %d, INSTALLED, TUNNEL, ESP:AES_GCM_16-256/ECP_384\n", name, n, name, n, n), "")
		case "--list-algs":
			return res(0, s.algs, "")
		case "--list-conns":
			var b strings.Builder
			for _, l := range sys.Lines(s.conns) {
				b.WriteString(l + ": IKEv2, no reauthentication\n")
			}
			return res(0, b.String(), "")
		}
		return res(0, "", "")
	case "ping":
		dev := ""
		for i := 1; i < len(a)-1; i++ {
			if a[i] == "-I" {
				dev = a[i+1]
			}
		}
		if s.ping[dev] {
			return res(0, "", "")
		}
		return res(1, "", "")
	case "sysctl":
		switch arg(1) {
		case "-n":
			if v, ok := s.sysctl[arg(2)]; ok {
				return res(0, v+"\n", "")
			}
			return res(0, "1\n", "")
		case "-q":
			k, v, _ := strings.Cut(arg(3), "=")
			s.sysctl[k] = v
		}
		return res(0, "", "")
	case "systemctl":
		return s.systemctl(a[1:])
	case "docker":
		return s.dockerRun(a[1:])
	case "dpkg-query":
		pkg := a[len(a)-1]
		for _, p := range s.packages {
			if p == pkg {
				return res(0, "install ok installed\n", "")
			}
		}
		return res(1, "", "dpkg-query: no packages found matching "+pkg+"\n")
	case "apt-get":
		if arg(1) == "update" {
			return res(0, "", "")
		}
		if s.aptFails {
			return res(100, "", "E: Unable to locate package\n")
		}
		for _, p := range a[1:] {
			if !strings.HasPrefix(p, "-") && p != "install" {
				s.packages = append(s.packages, p)
			}
		}
		return res(0, "", "")
	}
	return res(0, "", "")
}

func (s *stub) linkNames() []string {
	var names []string
	for n := range s.links {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func (s *stub) showLink(name string, details bool) sys.Result {
	l, ok := s.links[name]
	if !ok {
		return res(1, "", "Device \""+name+"\" does not exist.\n")
	}
	flags := "NOARP"
	if l.up {
		flags += ",UP,LOWER_UP"
	}
	line := "7: " + name + ": <" + flags + "> mtu " + l.mtu + " qdisc noqueue state UNKNOWN"
	if details {
		switch l.typ {
		case "xfrm":
			line += ` \    link/none promiscuity 0 \    xfrm if_id 0x` + l.ifID + " addrgenmode none"
		case "dummy":
			line += ` \    link/ether promiscuity 0 \    dummy addrgenmode eui64`
		}
	}
	return res(0, line+"\n", "")
}

func (s *stub) showAddrs(name string) string {
	l, ok := s.links[name]
	if !ok || !l.hasAddrs {
		return ""
	}
	var b strings.Builder
	for _, addr := range l.addrs {
		b.WriteString("7: " + name + "    inet " + addr + " scope global " + name + `\       valid_lft forever` + "\n")
	}
	return b.String()
}

func toInt(addr string) int {
	p := strings.Split(addr, ".")
	n := 0
	for _, x := range p {
		v, _ := strconv.Atoi(x)
		n = n<<8 + v
	}
	return n
}

func (s *stub) ip(a []string) sys.Result {
	details := false
	if len(a) > 0 && a[0] == "-d" {
		details, a = true, a[1:]
	}
	if len(a) > 0 && a[0] == "-4" {
		a = a[1:]
	}
	if len(a) > 0 && a[0] == "-o" {
		a = a[1:]
	}
	arg := func(i int) string {
		if i < len(a) {
			return a[i]
		}
		return ""
	}
	switch arg(0) + " " + arg(1) {
	case "route show":
		if arg(2) == "default" {
			return res(0, "default via 192.0.2.1 dev eth0 proto static \n", "")
		}
		var b strings.Builder
		switch arg(2) {
		case "":
			b.WriteString("default via 192.0.2.1 dev eth0 proto static \n")
			for _, r := range s.routes {
				b.WriteString(r + " \n")
			}
		case "exact":
			for _, r := range s.routes {
				f := strings.Fields(r)
				if len(f) > 0 && (f[0] == arg(3) || len(f) > 1 && f[0] == "unreachable" && f[1] == arg(3)) {
					b.WriteString(r + " \n")
				}
			}
		case "root":
			base := toInt(sys.TrimSuffixShortest(arg(3), "/"))
			bits, _ := strconv.Atoi(sys.TrimPrefixShortest(arg(3), "/"))
			for _, r := range s.routes {
				if r == "" {
					continue
				}
				dest := sys.TrimSuffixLongest(r, " ")
				if dest == "unreachable" {
					dest = sys.TrimSuffixLongest(strings.TrimPrefix(r, "unreachable "), " ")
				}
				if !strings.Contains(dest, "/") {
					dest += "/32"
				}
				db, _ := strconv.Atoi(sys.TrimPrefixShortest(dest, "/"))
				if db < bits {
					continue
				}
				size := 1 << (32 - bits)
				addr := toInt(sys.TrimSuffixShortest(dest, "/"))
				if addr >= base && addr < base+size {
					b.WriteString(r + " \n")
				}
			}
		default:
			return res(2, "", "")
		}
		return res(0, b.String(), "")
	case "route replace":
		var kept []string
		if arg(2) == "unreachable" {
			for _, r := range s.routes {
				if !strings.HasPrefix(r, "unreachable "+arg(3)+" ") {
					kept = append(kept, r)
				}
			}
			kept = append(kept, "unreachable "+arg(3)+" metric "+arg(5))
		} else {
			for _, r := range s.routes {
				if !strings.HasPrefix(r, arg(2)+" dev ") {
					kept = append(kept, r)
				}
			}
			kept = append(kept, arg(2)+" dev "+arg(4)+" scope link src "+arg(6))
		}
		s.routes = kept
	case "route del":
		prefix := arg(2) + " dev " + arg(4) + " "
		if arg(2) == "unreachable" {
			prefix = "unreachable " + arg(3) + " "
		}
		var kept []string
		found := false
		for _, r := range s.routes {
			if strings.HasPrefix(r, prefix) {
				found = true
			} else {
				kept = append(kept, r)
			}
		}
		if !found {
			return res(2, "", "RTNETLINK answers: No such process\n")
		}
		s.routes = kept
	case "link show":
		return s.showLink(arg(3), details)
	case "link add":
		l := &stubLink{mtu: "1500", typ: arg(4)}
		if l.typ == "xfrm" {
			l.ifID = arg(8)
		}
		s.links[arg(2)] = l
	case "link set":
		l := s.links[arg(3)]
		for i := 4; i < len(a); i++ {
			switch a[i] {
			case "mtu":
				l.mtu = arg(i + 1)
				i++
			case "up":
				l.up = true
			}
		}
	case "link del":
		if _, ok := s.links[arg(3)]; !ok {
			return res(1, "", "")
		}
		delete(s.links, arg(3))
	case "addr show":
		if arg(2) == "dev" {
			return res(0, s.showAddrs(arg(3)), "")
		}
		out := "2: eth0    inet " + s.eth0 + " brd + scope global eth0\n"
		for _, n := range s.linkNames() {
			out += s.showAddrs(n)
		}
		return res(0, out, "")
	case "addr flush":
		if l, ok := s.links[arg(3)]; ok {
			l.addrs, l.hasAddrs = nil, true
		}
	case "addr add":
		if l, ok := s.links[arg(4)]; ok {
			l.addrs, l.hasAddrs = append(l.addrs, arg(2)), true
		}
	default:
		return res(2, "", "ip stub: unexpected "+strings.Join(a, " ")+"\n")
	}
	return res(0, "", "")
}

var ufwFromRE = regexp.MustCompile(`^.* from ([^ ]*) .*$`)

func (s *stub) ufw(a []string) sys.Result {
	switch a[0] {
	// The settings, then a line per rule as ufw lists it, its comment after a #.
	case "status":
		out := s.ufwStatus
		for _, rule := range s.ufwRules {
			if rule == "" {
				continue
			}
			from := rule
			if m := ufwFromRE.FindStringSubmatch(rule); m != nil {
				from = m[1]
			}
			line := "Anywhere ALLOW IN " + from
			if c := s.ufwComments[rule]; c != "" {
				line += " # " + c
			}
			out += line + "\n"
		}
		return res(0, out, "")
	case "allow":
		words := strings.Join(a[1:], " ")
		rule := words
		if i := strings.Index(words, " comment "); i >= 0 {
			rule = words[:i]
		}
		for _, r := range s.ufwRules {
			if r == rule {
				return res(0, "Skipping adding existing rule\n", "")
			}
		}
		s.ufwRules = append(s.ufwRules, rule)
		if i := strings.LastIndex(words, " comment "); i >= 0 {
			if _, ok := s.ufwComments[rule]; !ok {
				s.ufwComments[rule] = words[i+len(" comment "):]
			}
		}
		s.log("ufw-change allow " + rule)
		return res(0, "Rule added\n", "")
	case "delete":
		if s.ufwDelFails {
			return res(1, "", "ERROR: problem running iptables\n")
		}
		rule := strings.Join(a[2:], " ")
		var kept []string
		found := false
		for _, r := range s.ufwRules {
			if r == rule {
				found = true
			} else {
				kept = append(kept, r)
			}
		}
		if !found {
			return res(0, "Could not delete non-existent rule\n", "")
		}
		s.ufwRules = kept
		s.log("ufw-change delete " + rule)
		return res(0, "Rule deleted\n", "")
	}
	return res(0, "", "")
}

func (s *stub) systemctl(a []string) sys.Result {
	arg := func(i int) string {
		if i < len(a) {
			return a[i]
		}
		return ""
	}
	switch arg(0) {
	case "show":
		if !s.noStrongswan {
			return res(0, "loaded\n", "")
		}
	case "is-active":
		quiet := false
		if arg(1) == "--quiet" {
			quiet, a = true, a[1:]
		}
		if s.active[arg(1)] {
			if quiet {
				return res(0, "", "")
			}
			return res(0, "active\n", "")
		}
		if quiet {
			return res(3, "", "")
		}
		return res(3, "inactive\n", "")
	case "is-enabled":
		if s.enabled[arg(2)] {
			return res(0, "", "")
		}
		return res(1, "", "")
	case "enable":
		if arg(1) == "--now" {
			s.enabled[arg(2)], s.active[arg(2)] = true, true
		} else {
			s.enabled[arg(1)] = true
		}
	case "disable":
		if arg(1) == "--now" {
			delete(s.enabled, arg(2))
			delete(s.active, arg(2))
		} else {
			delete(s.enabled, arg(1))
		}
	case "stop":
		delete(s.active, arg(1))
	// While restartFails, a restart fails and leaves the unit as it was.
	case "restart":
		if s.restartFails {
			return res(1, "", "")
		}
		s.active[arg(1)] = true
	}
	return res(0, "", "")
}

func (s *stub) dockerRun(a []string) sys.Result {
	if a[0] == "exec" {
		// bao kv get -mount=filone -field=<field> <path>: answers from bao.
		field := ""
		for _, x := range a {
			if strings.HasPrefix(x, "-field=") {
				field = strings.TrimPrefix(x, "-field=")
			}
		}
		v, ok := s.bao[a[len(a)-1]+"-"+field]
		if !ok {
			return res(2, "", "")
		}
		return res(0, v, "")
	}
	// Networks are entries holding the subnets, and a name stands in for its
	// ID. ls -q lists them; inspect with a format that starts with the name
	// prints a line per network, the name then the subnets.
	if len(a) > 1 && a[0]+" "+a[1] == "network ls" {
		var names []string
		for n := range s.docker {
			names = append(names, n)
		}
		sort.Strings(names)
		out := ""
		for _, n := range names {
			out += n + "\n"
		}
		return res(0, out, "")
	}
	if len(a) > 3 && strings.HasPrefix(a[3], "{{.Name}} ") {
		out := ""
		for _, n := range a[4:] {
			sub, ok := s.docker[n]
			if !ok {
				return res(1, out, "")
			}
			out += n + " " + sys.TrimNewlines(sub) + "\n"
		}
		return res(0, out, "")
	}
	sub, ok := s.docker[a[len(a)-1]]
	if !ok {
		return res(1, "", "")
	}
	return res(0, sub, "")
}

// --- Files ------------------------------------------------------------------------

// recFS logs every write, rename and removal the command makes as the bash
// test's install, mv and rm stubs did, fails a write to the path in
// installFails or to that path with a suffix, fails a rename onto mvFails,
// and reports the owner in owners for a file until it is written again.
type recFS struct {
	*sys.Files
	s            *stub
	installFails string
	mvFails      string
	owners       map[string][2]int
}

func (f *recFS) WriteAtomic(p string, data []byte, mode fs.FileMode) error {
	f.s.mu.Lock()
	f.s.log(fmt.Sprintf("install -m %04o %s", mode, p))
	fails := f.installFails != "" && strings.HasPrefix(p, f.installFails)
	f.s.mu.Unlock()
	if fails {
		return &fs.PathError{Op: "open", Path: p, Err: syscall.ENOSPC}
	}
	delete(f.owners, p)
	return f.Files.WriteAtomic(p, data, mode)
}

func (f *recFS) Rename(from, to string) error {
	f.s.mu.Lock()
	f.s.log("mv -f " + from + " " + to)
	fails := f.mvFails != "" && to == f.mvFails
	f.s.mu.Unlock()
	if fails {
		return &fs.PathError{Op: "rename", Path: to, Err: syscall.EIO}
	}
	if err := f.Files.Rename(from, to); err != nil {
		return err
	}
	if o, ok := f.owners[from]; ok {
		f.owners[to] = o
		delete(f.owners, from)
	} else {
		delete(f.owners, to)
	}
	return nil
}

func (f *recFS) Remove(p string) error {
	f.s.mu.Lock()
	f.s.log("rm -f " + p)
	f.s.mu.Unlock()
	delete(f.owners, p)
	return f.Files.Remove(p)
}

type ownedInfo struct {
	fs.FileInfo
	st *syscall.Stat_t
}

func (o ownedInfo) Sys() any { return o.st }

func (f *recFS) Lstat(p string) (fs.FileInfo, error) {
	fi, err := f.Files.Lstat(p)
	if err != nil {
		return fi, err
	}
	if o, ok := f.owners[p]; ok {
		st := *fi.Sys().(*syscall.Stat_t)
		st.Uid, st.Gid = uint32(o[0]), uint32(o[1])
		return ownedInfo{fi, &st}, nil
	}
	return fi, nil
}

// --- A healthy host ------------------------------------------------------------------

type tcase struct {
	t       *testing.T
	current string
	e       *systest.Env
	s       *stub
	fs      *recFS
	inputs  []string
	// Each run's outcome.
	status         int
	stdout, stderr string
	all            strings.Builder
	waitsMark      int
}

func newCase(t *testing.T) *tcase {
	t.Helper()
	e := systest.New(t)
	e.Locks.Held = map[string]bool{}
	s := &stub{
		root:        e.Files,
		eth0:        PUBLIC + "/24",
		links:       map[string]*stubLink{},
		ufwComments: map[string]string{},
		saUp:        map[int]bool{},
		ping:        map[string]bool{},
		sysctl:      map[string]string{},
		enabled:     map[string]bool{},
		active:      map[string]bool{},
		docker: map[string]string{
			"filone": CONTAINERS + " \n",
			// Docker's default bridge, a network the script does not route.
			"bridge": "172.17.0.0/16 \n",
		},
		bao:       map[string]string{},
		ufwStatus: "Status: active\nLogging: on (low)\nDefault: deny (incoming), allow (outgoing), deny (routed)\n",
		algs:      "aead:\n  AES_GCM_16[gcm]\nprf:\n  PRF_HMAC_SHA2_384[openssl]\nke:\n  ECP_384[openssl]\n  ECP_521[openssl]\n",
		conns:     "tunnel1\ntunnel2\n",
		packages:  []string{"charon-systemd", "strongswan-swanctl", "libstrongswan-standard-plugins", "nftables"},
	}
	e.Run.Default = s.run
	c := &tcase{t: t, current: t.Name(), e: e, s: s, fs: &recFS{Files: e.Files, s: s, owners: map[string][2]int{}}}

	// The tools the command looks for on PATH, and a checkout with the VPN's
	// units.
	for _, tool := range []string{"swanctl", "ip", "nft", "ufw", "sysctl", "ping", "docker", "base64"} {
		e.WriteMode("/usr/bin/"+tool, "", 0o755)
	}
	for _, unit := range []string{"filone-vpn.service", "filone-vpn-health.service", "filone-vpn-health.timer"} {
		e.Write("/checkout/systemd/"+unit, "# "+unit+"\n")
	}
	// Every systemd host has it; install, as sync_systemd_units runs it, does
	// not create it.
	e.Mkdir("/etc/systemd/system")
	e.Write("/keys/psk1", PSK1_VALUE+"\n")
	e.Write("/keys/psk2", PSK2_VALUE+"\n")

	c.inputs = []string{
		"VPN_SITE_PUBLIC_ADDRESS=" + PUBLIC,
		"VPN_BEHIND_NAT=false",
		"VPN_SITE_PRIVATE_ADDRESS=" + SITE + "/32",
		"VPN_TUNNEL1_OUTSIDE_ADDRESS=" + TUNNEL1,
		"VPN_TUNNEL1_INSIDE_LOCAL=" + INSIDE1_LOCAL,
		"VPN_TUNNEL1_INSIDE_REMOTE=" + INSIDE1_REMOTE,
		"VPN_TUNNEL2_OUTSIDE_ADDRESS=" + TUNNEL2,
		"VPN_TUNNEL2_INSIDE_LOCAL=" + INSIDE2_LOCAL,
		"VPN_TUNNEL2_INSIDE_REMOTE=" + INSIDE2_REMOTE,
		"VPN_PSK_SOURCE=files",
		"VPN_TUNNEL1_PSK_FILE=" + c.keyPath("psk1"),
		"VPN_TUNNEL2_PSK_FILE=" + c.keyPath("psk2"),
	}
	return c
}

// keyPath is where a key file lives: under the root, named by its real path,
// as the bash test named one outside the moved paths.
func (c *tcase) keyPath(name string) string { return c.e.Root + "/keys/" + name }

// setInput replaces one input, or with no value drops it.
func (c *tcase) setInput(name string, value ...string) {
	var kept []string
	for _, kv := range c.inputs {
		if !strings.HasPrefix(kv, name+"=") {
			kept = append(kept, kv)
		}
	}
	if len(value) > 0 {
		kept = append(kept, name+"="+value[0])
	}
	c.inputs = kept
}

type buf struct{ a, b *bytes.Buffer }

func (w buf) Write(p []byte) (int, error) { w.a.Write(p); return w.b.Write(p) }

// run runs the command with only the inputs, plus any arguments, in a fresh
// environment as `env -i` gave the bash test.
func (c *tcase) run(args ...string) {
	c.t.Helper()
	env := sys.NewEnv(append([]string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "FILONE_CHECKOUT=/checkout"}, c.inputs...)...)
	var out, errb, both bytes.Buffer
	h := &sys.Host{
		Runner: c.e.Run,
		Files:  c.e.Files,
		Env:    env,
		Clock:  c.e.Clock,
		Locks:  c.e.Locks,
		Stdin:  strings.NewReader(""),
		Stdout: buf{&both, &out},
		Stderr: buf{&both, &errb},
		Self:   c.e.Self,
		UID:    c.s.uid,
	}
	c.status = sys.Main(func() { newVPN(h, c.fs).main(args) })
	c.stdout, c.stderr = out.String(), errb.String()
	c.all.WriteString(out.String() + errb.String())
}

// reset forgets the calls so far, as `: >"$STATE/calls"` did.
func (c *tcase) reset() {
	c.s.mu.Lock()
	c.s.calls = nil
	c.s.mu.Unlock()
	c.waitsMark = len(c.e.Locks.Waits)
}

// sub runs the checks of a section that goes on from the state the case
// left, as `current=` did in the bash test, as a subtest of its own.
func (c *tcase) sub(name string, fn func()) {
	parent := c.t
	parent.Run(name, func(t *testing.T) {
		c.t, c.current = t, name
		fn()
	})
	c.t = parent
}

func (c *tcase) check(description string, ok bool) {
	c.t.Helper()
	if !ok {
		c.t.Errorf("%s: %s\nstatus %d\nstdout:\n%s\nstderr:\n%s", c.current, description, c.status, c.stdout, c.stderr)
	}
}

// --- Assertions ------------------------------------------------------------------------

func (c *tcase) calls() []string {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	return append([]string(nil), c.s.calls...)
}

func (c *tcase) called(re string) bool {
	r := regexp.MustCompile(re)
	for _, l := range c.calls() {
		if r.MatchString(l) {
			return true
		}
	}
	return false
}
func (c *tcase) notCalled(re string) bool { return !c.called(re) }
func (c *tcase) failed() bool             { return c.status != 0 }
func (c *tcase) succeeded() bool          { return c.status == 0 }
func (c *tcase) said(s string) bool       { return strings.Contains(c.stderr, s) }
func (c *tcase) printed(s string) bool    { return strings.Contains(c.stdout, s) }
func (c *tcase) notPrinted(s string) bool { return !c.printed(s) }
func (c *tcase) inFile(p, s string) bool {
	b, err := c.e.Files.Read(p)
	return err == nil && strings.Contains(string(b), s)
}
func (c *tcase) notInFile(p, s string) bool { return !c.inFile(p, s) }
func (c *tcase) neverOutput(s string) bool  { return !strings.Contains(c.all.String(), s) }
func (c *tcase) exists(p string) bool {
	_, err := os.Lstat(c.e.Files.Path(p))
	return err == nil
}

// tookLock reports whether the run since the last reset took path with wait.
func (c *tcase) tookLock(path string, wait time.Duration) bool {
	for _, w := range c.e.Locks.Waits[c.waitsMark:] {
		if w.Path == c.e.Files.Path(path) && w.Wait == wait {
			return true
		}
	}
	return false
}

// ufwRulesOnlyForTunnels: every UFW rule added names one of the two tunnel
// addresses.
func (c *tcase) ufwRulesOnlyForTunnels() bool {
	r := regexp.MustCompile(`from (` + TUNNEL1 + `|` + TUNNEL2 + `) `)
	for _, l := range c.calls() {
		if strings.HasPrefix(l, "ufw-change") && !r.MatchString(l) {
			return false
		}
	}
	return true
}

// support is what the test itself puts under the root: the tools on PATH, the
// checkout and the key files.
func support(rel string) bool {
	for _, d := range []string{"usr/", "checkout/", "keys/"} {
		if strings.HasPrefix(rel, d) {
			return true
		}
	}
	return false
}

// rootFiles is every file the command could have written, with its mode and
// content.
func (c *tcase) rootFiles() string {
	var lines []string
	filepath.WalkDir(c.e.Root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(c.e.Root, p)
		if support(rel) {
			return nil
		}
		fi, _ := os.Lstat(p)
		b, _ := os.ReadFile(p)
		lines = append(lines, fmt.Sprintf("%s %o %x", rel, fi.Mode(), b))
		return nil
	})
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// rootEmpty: no file under the moved paths. Directories may exist: the locks'
// directory is created before the checks run.
func (c *tcase) rootEmpty() bool { return c.rootFiles() == "" }

// noTemporaryFile: nothing a write left on its way, beside its destination or
// in the secrets directory.
func (c *tcase) noTemporaryFile() bool {
	clean := true
	filepath.WalkDir(c.e.Root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasPrefix(d.Name(), ".") {
			clean = false
		}
		return nil
	})
	names, _ := c.e.Files.ReadDir("/run/fil-one/secrets")
	return clean && len(names) == 0
}

func (c *tcase) findSuffix(suffixes ...string) bool {
	found := false
	filepath.WalkDir(c.e.Root, func(p string, d fs.DirEntry, err error) error {
		for _, s := range suffixes {
			if err == nil && strings.HasSuffix(d.Name(), s) {
				found = true
			}
		}
		return nil
	})
	return found
}

func (c *tcase) hasRoute(line string) bool {
	for _, r := range c.s.routes {
		if r == line {
			return true
		}
	}
	return false
}

func (c *tcase) routeIs(n int) bool {
	return c.hasRoute(fmt.Sprintf("%s dev filone-tun%d scope link src %s", VPC, n, SITE))
}
func (c *tcase) fallbackPresent() bool {
	return c.hasRoute("unreachable " + VPC + " metric 4294967295")
}

func (c *tcase) routesWithPrefix(prefix string) int {
	n := 0
	for _, r := range c.s.routes {
		if strings.HasPrefix(r, prefix) {
			n++
		}
	}
	return n
}

// nftChain is one chain of the rendered nftables table.
func (c *tcase) nftChain(name string) []string {
	b, _ := c.e.Files.Read(NFT)
	var out []string
	on := false
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) > 1 && f[0] == "chain" && f[1] == name {
			on = true
		}
		if on {
			out = append(out, line)
			if len(f) > 0 && f[0] == "}" {
				break
			}
		}
	}
	return out
}

func (c *tcase) chainHas(name, rule string) bool {
	for _, l := range c.nftChain(name) {
		if l == "    "+rule {
			return true
		}
	}
	return false
}

func (c *tcase) changedNothing() bool { return c.notCalled(CHANGES) && c.rootEmpty() }

// keyNeverShown: neither key, nor its base64, in anything printed or in any
// command's argv.
func (c *tcase) keyNeverShown() bool {
	for _, key := range []string{PSK1_VALUE, PSK2_VALUE, b64(PSK1_VALUE), b64(PSK2_VALUE)} {
		if strings.Contains(c.all.String(), key) {
			return false
		}
		for _, l := range c.calls() {
			if strings.Contains(l, key) {
				return false
			}
		}
	}
	return true
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func (c *tcase) expectInputFailure(check, text string) {
	c.t.Helper()
	c.run()
	c.check("exits non-zero", c.failed())
	c.check("names the check '"+check+"'", c.said("check '"+check+"' failed"))
	c.check("says '"+text+"'", c.said(text))
	c.check("changes nothing", c.changedNothing())
	c.check("never shows a key", c.keyNeverShown())
}

// mode is a file's permission bits under the root.
func (c *tcase) mode(p string) fs.FileMode { return c.e.Mode(p) }

// ownedByRoot: the file belongs to the Files' owner, which stands for root,
// and no other owner is reported for it.
func (c *tcase) ownedByRoot(p string) bool {
	if _, ok := c.fs.owners[p]; ok {
		return false
	}
	uid, gid, err := c.e.Files.Owner(p)
	return err == nil && uid == c.e.Files.UID && gid == c.e.Files.GID
}

func (c *tcase) linkMTU(name string) string {
	if l, ok := c.s.links[name]; ok {
		return l.mtu
	}
	return ""
}

func (c *tcase) linkHasAddr(name, addr string) bool {
	if l, ok := c.s.links[name]; ok {
		for _, a := range l.addrs {
			if a == addr {
				return true
			}
		}
	}
	return false
}

func (c *tcase) copyFile(from, to string) {
	b, err := c.e.Files.Read(from)
	if err != nil {
		c.t.Fatal(err)
	}
	c.e.Write(to, string(b))
}

// newCaseT runs one case of the bash test, new_case and the checks after it,
// as a parallel subtest on a fresh root.
func newCaseT(t *testing.T, name string, fn func(c *tcase)) {
	t.Run(name, func(t *testing.T) {
		t.Parallel()
		c := newCase(t)
		c.current = name
		fn(c)
	})
}
