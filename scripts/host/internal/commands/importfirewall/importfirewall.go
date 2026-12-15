// Package importfirewall is the port of scripts/host/import-firewall.sh: the
// host firewall in front of the import service's port.
//
//	import-firewall           apply the client list in /etc/fil-one/import-clients
//	import-firewall status    say what the loaded table admits, and fail when the
//	                          table is gone or has lost its drop rule, or its client
//	                          set differs from the list
//	import-firewall loaded    succeed when the table is loaded with its drop rule,
//	                          whatever its client set holds
//
// The import service publishes its port through Docker, and UFW does not filter
// a port Docker publishes. So the rule is an nftables table of the node's own,
// filone_import, with one chain on the forward hook ahead of Docker's filter
// chains: it drops every packet of a connection Docker's port publishing
// translated to the service's port, unless the connection comes from an address
// on the list. A drop there is final. An empty list, or no file at all, drops
// them all, and the command says that the port is closed to every address.
//
// The list is a provisioning-time input kept on the host, because this
// repository is public. One entry per line: an IPv4 address, or a network as
// address/prefix with no host bits set. Blank lines and lines starting with #
// are ignored; anything else on a line is refused, as is an entry that overlaps
// another and 0.0.0.0/0, which would admit every address. A refused list
// changes nothing: the table already loaded stays as it is.
//
// The table is replaced whole, in one atomic load, so an address taken off the
// list loses its access, open connections included, in the same step as a new
// one gains it. A run whose list matches the loaded table loads nothing. Docker
// and UFW never flush this table, and nothing here adds to, reorders or reads
// their chains, or any other table. A table that is there but has lost its
// forward chain or its drop rule, as `nft flush table` leaves it, counts as
// gone: it admits every address, so it is loaded again. So does a table whose
// client set no longer holds exactly the list, as `nft flush set` or
// `nft add element` leaves it. The set is compared as the addresses it covers,
// so the order nft lists them in, a network it prints as a range, and how it
// wraps and spaces them do not count as a change.
//
// deploy-import applies the list before it starts the service, on every run.
// A reboot empties the table, and whichever container publishes the port cannot
// start until that deploy has run again: the single process needs the
// certificates it renders into the secrets tmpfs, and the replicas' load
// balancer an empty directory it creates there, both only after this. Once the
// service has a container, or has once come up healthy, reconcile applies the
// list on every pass too, so a table flushed by hand is loaded again within five
// minutes. After editing the list, run this as root, then `status`.
package importfirewall

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name.
const Name = "import-firewall"

const (
	ClientsFile = "/etc/fil-one/import-clients"
	NFTRuleset  = "/run/fil-one/import-nftables.conf"
	NFTTable    = "filone_import"
	// ServicePort is the port the service listens on inside its container,
	// which nodes/<node>/apps/compose.yml publishes. Matched after Docker's
	// translation, so the host port node.env chooses does not matter here.
	ServicePort = 8443

	// script is the name the messages give the command, $(basename "$0") of
	// the bash version, kept so its output stays byte for byte the same.
	script = "import-firewall.sh"
)

// Main runs the command.
func Main(h *sys.Host, args []string) {
	f := &firewall{n: node.New(h)}
	if h.UID != 0 {
		h.Die("must run as root")
	}
	mode := "apply"
	if len(args) > 0 && args[0] != "" {
		mode = args[0]
	}
	switch mode {
	case "apply":
		f.apply()
	case "status":
		if !f.status() {
			h.Exit(1)
		}
	case "loaded":
		if !f.tableLoaded() {
			h.Exit(1)
		}
	default:
		h.Die("usage: %s [status|loaded]", script)
	}
}

type firewall struct {
	n *node.Node
}

// --- Addresses -------------------------------------------------------------
// As in setup-vpn, except that an octet or prefix with a leading zero is
// refused: nft reads an address through inet_aton, which takes 010 as octal 8,
// so the table would admit an address other than the one on the list.

// ipv4ToInt is the address as a number, or false.
func ipv4ToInt(s string) (int64, bool) {
	a, ok := sys.ParseIPv4(s)
	if !ok {
		return 0, false
	}
	return int64(a[0])<<24 | int64(a[1])<<16 | int64(a[2])<<8 | int64(a[3]), true
}

type span struct{ low, high int64 }

func mask(prefix int64) int64 { return (0xFFFFFFFF << (32 - prefix)) & 0xFFFFFFFF }

// entryRange is the first and last address an entry covers. The entry is one
// entryProblem accepts, or one it says would admit every address.
func entryRange(entry string) span {
	prefix := int64(32)
	if strings.Contains(entry, "/") {
		prefix, _ = strconv.ParseInt(sys.TrimPrefixShortest(entry, "/"), 10, 64)
	}
	start, _ := ipv4ToInt(sys.TrimSuffixShortest(entry, "/"))
	m := mask(prefix)
	return span{start & m, (start & m) | (^m & 0xFFFFFFFF)}
}

// entryProblem is why an entry is refused, or "" when it is a valid address
// or network.
func entryProblem(entry string) string {
	address := sys.TrimSuffixShortest(entry, "/")
	prefix := int64(32)
	if strings.Contains(entry, "/") {
		p := sys.TrimPrefixShortest(entry, "/")
		if !isPrefix(p) {
			return "is not an IPv4 address or network"
		}
		prefix, _ = strconv.ParseInt(p, 10, 64)
	}
	start, ok := ipv4ToInt(address)
	if !ok {
		return "is not an IPv4 address or network"
	}
	if prefix <= 0 {
		return "would admit every address"
	}
	if start&mask(prefix) != start {
		return "has host bits set"
	}
	return ""
}

// isPrefix is ^(0|[1-9][0-9]?)$ and at most 32.
func isPrefix(p string) bool {
	switch {
	case p == "0":
		return true
	case len(p) == 1:
		return p[0] >= '1' && p[0] <= '9'
	case len(p) == 2:
		return p[0] >= '1' && p[0] <= '9' && p[1] >= '0' && p[1] <= '9' && (p[0]-'0')*10+(p[1]-'0') <= 32
	}
	return false
}

// --- The list --------------------------------------------------------------

// isSpace is [[:space:]] in the C locale.
func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\v' || c == '\f' || c == '\r'
}

func trimSpace(s string) string {
	i, j := 0, len(s)
	for i < j && isSpace(s[i]) {
		i++
	}
	for j > i && isSpace(s[j-1]) {
		j--
	}
	return s[i:j]
}

// ifsFields splits as `read -ra` does with the default IFS: on spaces, tabs
// and newlines, and nothing else.
func ifsFields(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ' ' || r == '\t' || r == '\n' })
}

// readClients reads and checks the list, in file order. On the first refused
// line it returns the message die gives for it.
func (f *firewall) readClients() ([]string, string) {
	// No file is an empty list, which closes the port.
	data, err := f.n.Files.Read(ClientsFile)
	content := ""
	if err == nil {
		content = sys.TrimNewlines(string(data))
	}
	var entries []string
	var lines []int
	var ranges []span
	for i, line := range strings.Split(content, "\n") {
		number := i + 1
		// Surrounding blanks are not part of the entry.
		entry := trimSpace(line)
		if entry == "" || entry[0] == '#' {
			continue
		}
		if problem := entryProblem(entry); problem != "" {
			return nil, fmt.Sprintf("%s line %d: '%s' %s", ClientsFile, number, entry, problem)
		}
		r := entryRange(entry)
		for k, o := range ranges {
			if r.low <= o.high && o.low <= r.high {
				return nil, fmt.Sprintf("%s line %d: '%s' overlaps '%s' on line %d", ClientsFile, number, entry, entries[k], lines[k])
			}
		}
		entries = append(entries, entry)
		lines = append(lines, number)
		ranges = append(ranges, r)
	}
	return entries, ""
}

// loadClients is readClients, dying on a refused line.
func (f *firewall) loadClients() []string {
	clients, problem := f.readClients()
	if problem != "" {
		f.n.Die("%s", problem)
	}
	return clients
}

// --- The table -------------------------------------------------------------

func ruleset(clients []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `# Written by scripts/host/import-firewall.sh from %s.
# Replaced whole on every change.
table ip %s
delete table ip %s
table ip %s {
  set clients {
    type ipv4_addr
    flags interval
`, ClientsFile, NFTTable, NFTTable, NFTTable)
	if len(clients) > 0 {
		fmt.Fprintf(&b, "    elements = { %s }\n", strings.Join(clients, ", "))
	}
	fmt.Fprintf(&b, `  }

  # Ahead of Docker's filter chains, so a drop here is final. Only connections
  # Docker translated to the service's port, matched in the direction the
  # client opened them, so the service's answers are never dropped.
  chain forward {
    type filter hook forward priority filter - 10; policy accept;
    ct direction original ct status dnat tcp dport %d ip saddr != @clients drop
  }
}
`, ServicePort)
	return b.String()
}

// installIfChanged writes data to path, root-only, unless the path already
// holds exactly that, and reports whether it wrote. A failed write says so
// and reports no write: the bash version died in a pipeline's subshell there,
// which ended only the subshell, and the run went on.
func (f *firewall) installIfChanged(path string, data []byte) bool {
	if f.n.Files.Same(path, data) {
		return false
	}
	if err := f.n.Files.WriteAtomic(path, data, 0o600); err != nil {
		f.n.Warn("ERROR: could not write %s", path)
		return false
	}
	return true
}

// list is `nft list table ip filone_import`, its stderr discarded.
func (f *firewall) list() (string, bool) {
	r := f.n.Cmd("nft", "list", "table", "ip", NFTTable)
	return r.Out(), r.OK()
}

// tableLoaded reports the table loaded with its forward chain and the drop
// rule in it. A flushed table keeps its chain but has no rule, which leaves
// the port open.
func (f *firewall) tableLoaded() bool {
	listing, ok := f.list()
	return ok && strings.Contains(listing, "hook forward") &&
		strings.Contains(listing, "saddr != @clients drop")
}

// loadedElements is the loaded client set's elements as nft lists them,
// space-separated, or false when the table or its client set is not there.
// Read from the clients set's own block, so another set in the table is never
// read in its place. nft may wrap the elements over several lines; an empty
// set has no elements line.
func (f *firewall) loadedElements() (string, bool) {
	listing, ok := f.list()
	if !ok {
		return "", false
	}
	block := clientsBlock(strings.ReplaceAll(listing+"\n", "\n", " "))
	if block == "" {
		return "", false
	}
	return strings.Join(ifsFields(strings.ReplaceAll(elementsOf(block), ",", " ")), " "), true
}

// clientsBlock is what
// sed -n 's/.*[{[:space:]]set[[:space:]][[:space:]]*clients[[:space:]]*{\([^}]*\)}.*/\1/p'
// prints for a one-line listing: up to the set's first closing brace, the end
// of its elements, or of the set itself when it has none, of the last set
// named clients.
func clientsBlock(s string) string {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] != '{' && !isSpace(s[i]) {
			continue
		}
		j := i + 1
		if !strings.HasPrefix(s[j:], "set") {
			continue
		}
		j += 3
		k := j
		for k < len(s) && isSpace(s[k]) {
			k++
		}
		if k == j || !strings.HasPrefix(s[k:], "clients") {
			continue
		}
		k += len("clients")
		for k < len(s) && isSpace(s[k]) {
			k++
		}
		if k >= len(s) || s[k] != '{' {
			continue
		}
		k++
		end := strings.IndexByte(s[k:], '}')
		if end < 0 {
			continue
		}
		return s[k : k+end]
	}
	return ""
}

// elementsOf is what sed -n 's/.*elements[[:space:]]*=[[:space:]]*{\(.*\)$/\1/p'
// prints for a block: everything after the last "elements = {".
func elementsOf(block string) string {
	for i := strings.LastIndex(block, "elements"); i >= 0; i = strings.LastIndex(block[:i], "elements") {
		k := i + len("elements")
		for k < len(block) && isSpace(block[k]) {
			k++
		}
		if k >= len(block) || block[k] != '=' {
			continue
		}
		k++
		for k < len(block) && isSpace(block[k]) {
			k++
		}
		if k >= len(block) || block[k] != '{' {
			continue
		}
		return block[k+1:]
	}
	return ""
}

// elementRanges is the addresses the elements cover, sorted, with adjacent and
// overlapping ranges merged, so the same addresses give the same ranges
// however nft groups them; false on an element it cannot read. An element is
// an address, an address/prefix, or a first-last range.
func elementRanges(elements string) ([]span, bool) {
	var spans []span
	for _, e := range ifsFields(elements) {
		if strings.Contains(e, "-") {
			first, ok1 := ipv4ToInt(sys.TrimSuffixShortest(e, "-"))
			last, ok2 := ipv4ToInt(sys.TrimPrefixShortest(e, "-"))
			if !ok1 || !ok2 || first > last {
				return nil, false
			}
			spans = append(spans, span{first, last})
			continue
		}
		switch entryProblem(e) {
		case "", "would admit every address":
			spans = append(spans, entryRange(e))
		default:
			return nil, false
		}
	}
	sort.Slice(spans, func(i, j int) bool {
		if spans[i].low != spans[j].low {
			return spans[i].low < spans[j].low
		}
		return spans[i].high < spans[j].high
	})
	var out []span
	for _, s := range spans {
		if len(out) > 0 && s.low <= out[len(out)-1].high+1 {
			if s.high > out[len(out)-1].high {
				out[len(out)-1].high = s.high
			}
			continue
		}
		out = append(out, s)
	}
	return out, true
}

// setMatches reports the loaded client set covering exactly the addresses on
// the list.
func (f *firewall) setMatches(clients []string) bool {
	elements, ok := f.loadedElements()
	if !ok {
		return false
	}
	loaded, ok := elementRanges(elements)
	if !ok {
		return false
	}
	want, _ := elementRanges(strings.Join(clients, " "))
	if len(loaded) != len(want) {
		return false
	}
	for i := range loaded {
		if loaded[i] != want[i] {
			return false
		}
	}
	return true
}

func describeClients(clients string) string {
	if clients == "" {
		return "the client list is empty: the import service's port is closed to every address"
	}
	return "admitted to the import service's port: " + clients
}

func (f *firewall) apply() {
	n := f.n
	clients := f.loadClients()
	for _, d := range []string{"/run/fil-one", node.SecretsDir} {
		if err := n.Files.InstallDir(d, 0o700); err != nil {
			n.Warn("install: cannot create directory '%s': %v", d, err)
			n.Exit(1)
		}
	}
	changed := f.installIfChanged(NFTRuleset, []byte(ruleset(clients)))
	if changed || !f.tableLoaded() || !f.setMatches(clients) {
		n.Say("  loading nftables table %s", NFTTable)
		// The file on disk has to match the loaded table, or the next run
		// would find nothing changed and load nothing. Removing it makes that
		// run load.
		if n.Stream("nft", "-f", NFTRuleset) != 0 {
			_ = n.Files.Remove(NFTRuleset)
			n.Die("nft refused the ruleset; the table loaded before stays as it was")
		}
	} else {
		n.Say("  nftables table %s unchanged", NFTTable)
	}
	// On stderr when nothing is admitted, so it shows in the journal as well.
	if len(clients) == 0 {
		n.Warn("%s", describeClients(""))
	} else {
		n.Say("  %s", describeClients(strings.Join(clients, " ")))
	}
}

// status reports what the loaded table admits, read from the table itself.
// The list is then checked against the ruleset file, which apply keeps equal
// to the last load that succeeded, so an edit not yet applied is reported as
// such and not as admitted, and against the loaded set, so a set changed by
// hand is reported.
func (f *firewall) status() bool {
	n := f.n
	if f.tableLoaded() {
		n.Say("nftables table %s loaded", NFTTable)
	} else {
		n.Say("nftables table %s is missing or has lost its drop rule: while the service runs, its port admits every address.", NFTTable)
		n.Say("Run %s as root to load it.", script)
		return false
	}
	loaded, ok := f.loadedElements()
	if ok {
		_, ok = elementRanges(loaded)
	}
	if !ok {
		n.Say("The client set of nftables table %s could not be read.", NFTTable)
		n.Say("Run %s as root to load the list again.", script)
		return false
	}
	n.Say("%s", describeClients(loaded))
	data, err := n.Files.Read(NFTRuleset)
	if err != nil {
		n.Say("%s is missing. Run %s as root to load the list again.", NFTRuleset, script)
		return false
	}
	current := sys.TrimNewlines(string(data))
	clients, problem := f.readClients()
	rendered := ""
	if problem == "" {
		rendered = sys.TrimNewlines(ruleset(clients))
	}
	if rendered != current {
		// Again, for the reason a refused list gives.
		if problem != "" {
			n.Warn("ERROR: %s", problem)
		}
		n.Say("%s has changed and has not been applied. Run %s as root to apply it.", ClientsFile, script)
		return false
	}
	clients = f.loadClients()
	if !f.setMatches(clients) {
		n.Say("The loaded client set differs from %s: it was changed outside this script.", ClientsFile)
		n.Say("Run %s as root to load the list again.", script)
		return false
	}
	return true
}
