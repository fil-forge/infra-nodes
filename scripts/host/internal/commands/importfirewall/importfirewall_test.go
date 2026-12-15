package importfirewall

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

// Documentation addresses (RFC 5737).
const (
	client1 = "192.0.2.21"
	client2 = "198.51.100.0/28"
	client3 = "203.0.113.9"

	drop = "    ct direction original ct status dnat tcp dport 8443 ip saddr != @clients drop"
)

// fw is one case: a Host on its own root and a fake nft whose loaded table is
// a copy of the last file `nft -f` read, which `nft list table` prints.
type fw struct {
	*systest.Env
	mu      sync.Mutex
	loaded  *string
	refuses bool // every load fails, as nft does on a ruleset it cannot parse
	status  int
}

func newCase(t *testing.T) *fw {
	t.Helper()
	f := &fw{Env: systest.New(t)}
	f.Mkdir("/etc/fil-one")
	f.Mkdir("/run/fil-one/secrets")
	f.Run.Default = func(c sys.Cmd) sys.Result { return sys.Result{Code: 2} }
	f.Run.OnFunc(func(c sys.Cmd) sys.Result {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case c.Argv[1] == "list":
			if strings.Join(c.Argv, " ") != "nft list table ip filone_import" {
				return sys.Result{Code: 2}
			}
			if f.loaded == nil {
				return systest.Fail(1, "Error: No such file or directory\n")
			}
			return systest.OK(*f.loaded)
		case c.Argv[1] == "-f":
			if f.refuses {
				return systest.Fail(1, "Error: syntax error\n")
			}
			if len(c.Argv) < 3 || !f.Files.IsFile(c.Argv[2]) {
				return sys.Result{Code: 1}
			}
			data, _ := f.Files.Read(c.Argv[2])
			s := string(data)
			f.loaded = &s
			return sys.Result{}
		}
		return sys.Result{Code: 2}
	}, "nft")
	return f
}

// clients writes the host-local client list, one line each.
func (f *fw) clients(lines ...string) {
	f.Write(ClientsFile, strings.Join(lines, "\n")+"\n")
}

func (f *fw) run(args ...string) {
	f.Output.Reset()
	f.Out.Reset()
	f.Err.Reset()
	f.status = f.Main(func() { Main(f.Host, args) })
}

func (f *fw) succeeded() bool { return f.status == 0 }
func (f *fw) failed() bool    { return f.status != 0 }
func (f *fw) said(s string) bool {
	return strings.Contains(f.Err.String(), s)
}
func (f *fw) printed(s string) bool { return strings.Contains(f.Out.String(), s) }
func (f *fw) notPrintedLine(s string) bool {
	return !hasLine(f.Out.String(), s)
}
func (f *fw) loads() int { return f.Run.Count("nft -f ") }

func (f *fw) loadedText() (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.loaded == nil {
		return "", false
	}
	return *f.loaded, true
}

func (f *fw) setLoaded(s *string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loaded = s
}

func (f *fw) loadedHas(line string) bool {
	s, ok := f.loadedText()
	return ok && hasLine(s, line)
}

func (f *fw) loadedLacks(s string) bool {
	text, _ := f.loadedText()
	return !strings.Contains(text, s)
}

func (f *fw) rulesetHas(line string) bool {
	s := f.Read(NFTRuleset)
	return hasLine(s, line)
}

func (f *fw) noRuleset() bool     { return !f.Exists(NFTRuleset) }
func (f *fw) nothingLoaded() bool { _, ok := f.loadedText(); return !ok }

func hasLine(text, line string) bool {
	for _, l := range sys.Lines(text) {
		if l == line {
			return true
		}
	}
	return false
}

// onlyOwnTable: every table the ruleset names is the command's own, and it
// runs nothing but nft listing and loading that table.
func (f *fw) onlyOwnTable() bool {
	table := regexp.MustCompile(`^ *table ip filone_import( \{)?$`)
	for _, l := range sys.Lines(f.Read(NFTRuleset)) {
		if regexp.MustCompile(`^ *table `).MatchString(l) && !table.MatchString(l) {
			return false
		}
		if (strings.Contains(l, "delete") || strings.Contains(l, "flush")) && l != "delete table ip filone_import" {
			return false
		}
	}
	for _, l := range f.Run.Lines() {
		if l != "nft list table ip filone_import" && l != "nft -f /run/fil-one/import-nftables.conf" {
			return false
		}
	}
	return true
}

// tmpEmpty: no temporary file left beside the ruleset or in the secrets
// directory, where the bash version made its own.
func (f *fw) tmpEmpty() bool {
	for _, d := range []string{"/run/fil-one", "/run/fil-one/secrets"} {
		names, _ := f.Files.ReadDir(d)
		for _, n := range names {
			if strings.HasPrefix(n, ".") {
				return false
			}
		}
	}
	return true
}

// flushTable leaves what `nft flush table` leaves: the table, its set and its
// chain, with no rule.
func (f *fw) flushTable() {
	s := strings.Join([]string{"table ip filone_import {", "  set clients {", "    type ipv4_addr",
		"    flags interval", "  }", "  chain forward {",
		"    type filter hook forward priority filter - 10; policy accept;", "  }", "}"}, "\n") + "\n"
	f.setLoaded(&s)
}

// setElements leaves what `nft flush set` or `nft add element` leaves: the
// table with its chain and drop rule, and the set holding these elements, or
// none.
func (f *fw) setElements(elements ...string) {
	text, _ := f.loadedText()
	var out []string
	for _, l := range sys.Lines(text) {
		if strings.HasPrefix(l, "    elements = ") {
			continue
		}
		out = append(out, l)
		if len(elements) > 0 && l == "    flags interval" {
			out = append(out, "    elements = { "+elements[0]+" }")
		}
	}
	s := strings.Join(out, "\n") + "\n"
	f.setLoaded(&s)
}

// addOtherSet adds a set to the table by hand after the clients set, holding
// these elements.
func (f *fw) addOtherSet(elements string) {
	text, _ := f.loadedText()
	var out []string
	for _, l := range sys.Lines(text) {
		if l == "  chain forward {" {
			out = append(out, "  set others {", "    type ipv4_addr", "    elements = { "+elements+" }", "  }")
		}
		out = append(out, l)
	}
	s := strings.Join(out, "\n") + "\n"
	f.setLoaded(&s)
}

func (f *fw) renameClientsSet() {
	text, _ := f.loadedText()
	var out []string
	for _, l := range sys.Lines(text) {
		if l == "  set clients {" {
			l = "  set renamed {"
		}
		out = append(out, l)
	}
	s := strings.Join(out, "\n") + "\n"
	f.setLoaded(&s)
}

func TestNoClients(t *testing.T) {
	t.Parallel()
	t.Run("no client list", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.run()
		f.Check(f.succeeded(), "succeeds")
		f.Check(f.said("closed to every address"), "says the port is closed to every address")
		f.Check(f.loadedHas("table ip filone_import {"), "loads the table")
		f.Check(f.loadedHas(drop), "drops the service's port from everyone not listed")
		f.Check(f.loadedLacks("elements"), "lists no client")
		f.Check(f.onlyOwnTable(), "touches nothing but its own table")
		f.Check(f.tmpEmpty(), "leaves no temporary file")
	})
	t.Run("only comments and blank lines", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.clients("# the boxes that import", "", "   ", "# none yet")
		f.run()
		f.Check(f.succeeded(), "succeeds")
		f.Check(f.said("closed to every address"), "says the port is closed to every address")
		f.Check(f.loadedLacks("elements"), "lists no client")
		f.Check(f.loadedHas(drop), "drops the service's port from everyone")
	})
}

func TestClients(t *testing.T) {
	t.Parallel()
	t.Run("two clients", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.clients("# the clients", client1, "  "+client2+"  ")
		f.run()
		f.Check(f.succeeded(), "succeeds")
		f.Check(f.loadedHas("    elements = { "+client1+", "+client2+" }"), "admits both")
		f.Check(f.loadedHas(drop), "drops everyone else")
		f.Check(f.printed(client1+" "+client2), "names them")
		// install -m 0600 -o root -g root in the bash version.
		uid, gid, _ := f.Files.Owner(NFTRuleset)
		f.Check(f.Mode(NFTRuleset) == 0o600 && uid == f.Files.UID && gid == f.Files.GID, "writes the ruleset root-only")
		f.Check(f.onlyOwnTable(), "touches nothing but its own table")
		first := f.Read(NFTRuleset)

		f.run()
		f.Check(f.succeeded(), "a second run succeeds")
		f.Check(f.loads() == 1, "a second run loads nothing")
		f.Check(f.Read(NFTRuleset) == first, "a second run leaves the ruleset as it was")
		f.Check(f.printed("unchanged"), "a second run says it changed nothing")

		f.clients(client2, client3)
		f.run()
		f.Check(f.succeeded(), "a changed list succeeds")
		f.Check(f.loads() == 2, "a changed list loads again")
		f.Check(f.loadedLacks(client1), "the address taken off the list is no longer admitted")
		f.Check(f.loadedHas("    elements = { "+client2+", "+client3+" }"), "the remaining and the new one are")
		f.Check(f.rulesetHas("delete table ip filone_import"), "the old table goes in the same load")

		f.clients("# all removed")
		f.run()
		f.Check(f.succeeded(), "emptying the list succeeds")
		f.Check(f.loads() == 3, "emptying the list loads again")
		f.Check(f.loadedLacks("elements"), "emptying the list admits no one")
		f.Check(f.said("closed to every address"), "emptying the list says the port is closed")
	})
	t.Run("table gone while the list stayed", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.clients(client1)
		f.run()
		f.setLoaded(nil)
		f.run()
		f.Check(f.succeeded(), "succeeds")
		f.Check(f.loads() == 2, "loads the table again")
		f.Check(f.loadedHas("    elements = { "+client1+" }"), "with the same client")
	})
	t.Run("table flushed while the list stayed", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.clients(client1)
		f.run()
		f.flushTable()
		f.run()
		f.Check(f.succeeded(), "succeeds")
		f.Check(f.loads() == 2, "loads the table again")
		f.Check(f.loadedHas(drop), "with the drop rule")
		f.Check(f.loadedHas("    elements = { "+client1+" }"), "and the same client")
	})
	t.Run("an address added to the loaded set by hand", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.clients(client1)
		f.run()
		f.setElements(client1 + ", " + client3)
		f.run()
		f.Check(f.succeeded(), "succeeds")
		f.Check(f.loads() == 2, "loads the table again")
		f.Check(f.loadedHas("    elements = { "+client1+" }"), "the added address is no longer admitted")
	})
	t.Run("the loaded set flushed by hand", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.clients(client1, client3)
		f.run()
		f.setElements()
		f.run()
		f.Check(f.succeeded(), "succeeds")
		f.Check(f.loads() == 2, "loads the table again")
		f.Check(f.loadedHas("    elements = { "+client1+", "+client3+" }"), "the listed clients are admitted again")
	})
	// nft lists a set in its own order, may print a network as a range, and
	// wraps long element lists over several lines.
	t.Run("the loaded set as nft may format it", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.clients(client1, client2, client3)
		f.run()
		f.setElements(client3 + ",\t198.51.100.0-198.51.100.15,\n\t\t\t     " + client1)
		f.run()
		f.Check(f.succeeded(), "succeeds")
		f.Check(f.loads() == 1, "loads nothing")
		f.Check(f.printed("unchanged"), "says it changed nothing")
		f.run("status")
		f.Check(f.succeeded(), "status succeeds")
		f.Check(f.printed("admitted to the import service's port: "+client3+" 198.51.100.0-198.51.100.15 "+client1),
			"status names what the loaded set holds")
	})
	t.Run("the loaded set changed by hand, another set holding the list", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.clients(client1)
		f.run()
		f.setElements(client3)
		f.addOtherSet(client1)
		f.run()
		f.Check(f.succeeded(), "succeeds")
		f.Check(f.loads() == 2, "reads the clients set, not the other one, and loads the table again")
		f.Check(f.loadedHas("    elements = { "+client1+" }"), "the listed client is admitted again")
		f.Check(f.loadedLacks("set others"), "the other set is gone")
	})
	t.Run("the table holding no clients set", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.clients(client1)
		f.run()
		f.renameClientsSet()
		f.run()
		f.Check(f.succeeded(), "succeeds")
		f.Check(f.loads() == 2, "loads the table again")
		f.Check(f.loadedHas("  set clients {"), "with the clients set")
	})
	// Adjacent entries are allowed on the list, and nft may print them merged,
	// or split the same addresses differently.
	t.Run("the loaded set covering the list's adjacent networks as one", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.clients("198.51.100.0/28", "198.51.100.16/28", client1)
		f.run()
		f.setElements(client1 + ", 198.51.100.0/27")
		f.run()
		f.Check(f.succeeded(), "succeeds")
		f.Check(f.loads() == 1, "loads nothing")
		f.Check(f.printed("unchanged"), "says it changed nothing")
		f.run("status")
		f.Check(f.succeeded(), "status succeeds")
		f.setElements("198.51.100.0-198.51.100.20, 198.51.100.16/28, " + client1)
		f.run()
		f.Check(f.loads() == 1, "overlapping elements covering the same addresses load nothing")
		f.setElements("198.51.100.0/28, 198.51.100.17-198.51.100.31, " + client1)
		f.run()
		f.Check(f.loads() == 2, "a gap between elements loads the table again")
	})
	t.Run("the loaded set holding a reversed range", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.clients("198.51.100.0/28")
		f.run()
		f.setElements("198.51.100.0-198.51.100.15, 198.51.100.9-198.51.100.3")
		f.run()
		f.Check(f.loads() == 2, "loads the table again")
	})
	// The rule runs on the forward hook, after Docker has translated the host
	// port to the container's, so it has to name the container port and never
	// the host port the clients connect to.
	t.Run("the port matches the service's published container port", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		nodes := filepath.Join("..", "..", "..", "..", "..", "nodes")
		compose, _ := os.ReadFile(filepath.Join(nodes, "prod", "us-east-2", "apps", "compose.yml"))
		nodeEnv, _ := os.ReadFile(filepath.Join(nodes, "prod", "us-east-2", "node.env"))
		f.Check(regexp.MustCompile(`(?m)^      - "0\.0\.0\.0:\$\{IMPORT_SERVICE_PORT\}:8443"$`).Match(compose),
			"prod/us-east-2 publishes the service on container port 8443")
		f.Check(regexp.MustCompile(`(?m)^      IST1_IMPORT_PORT: "8443"$`).Match(compose), "and the service listens there")
		f.Check(hasLine(string(nodeEnv), "IMPORT_SERVICE_PORT=8080"), "prod/us-east-2 publishes it on host port 8080")
		f.clients(client1)
		f.run()
		f.Check(f.loadedHas(drop), "the drop matches translated connections to the container port")
		f.Check(f.loadedLacks("8080"), "and never the host port")
	})
}

// refuses runs a case where a list replacing an applied one is refused.
func refuses(t *testing.T, description, message string, lines ...string) {
	t.Run(description, func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.clients(client3)
		f.run()
		before := f.Read(NFTRuleset)
		f.clients(lines...)
		f.run()
		f.Check(f.failed(), "fails")
		f.Check(f.said(message), "says why")
		f.Check(f.Read(NFTRuleset) == before, "keeps the ruleset")
		f.Check(f.loads() == 1, "loads nothing")
		f.Check(f.loadedHas("    elements = { "+client3+" }"), "still admits only the earlier list")
		if description == "an address inside a listed network" {
			f.Check(f.said("line 2"), "names both lines")
		}
	})
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	refuses(t, "an octet over 255", "not an IPv4 address or network", client1, "192.0.2.256")
	refuses(t, "three octets", "not an IPv4 address or network", "192.0.2")
	refuses(t, "a host name", "not an IPv4 address or network", "client.example")
	refuses(t, "an IPv6 address", "not an IPv4 address or network", "2001:db8::1")
	refuses(t, "two on one line", "not an IPv4 address or network", client1+" "+client3)
	refuses(t, "a trailing comment", "not an IPv4 address or network", client1+" # box 1")
	refuses(t, "an octet with a leading zero", "not an IPv4 address or network", "198.51.100.010")
	refuses(t, "a prefix with a leading zero", "not an IPv4 address or network", "198.51.100.0/08")
	refuses(t, "a prefix over 32", "not an IPv4 address or network", "198.51.100.0/33")
	refuses(t, "host bits set", "host bits set", "198.51.100.1/28")
	refuses(t, "every address", "would admit every address", "0.0.0.0/0")
	refuses(t, "the same address twice", "overlaps", client1, client1)
	refuses(t, "an address inside a listed network", "overlaps", client2, "198.51.100.3")

	t.Run("refused on a first run", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.clients("not-an-address")
		f.run()
		f.Check(f.failed(), "fails")
		f.Check(f.said(ClientsFile+" line 1"), "names the file and the line")
		f.Check(f.noRuleset(), "writes no ruleset")
		f.Check(f.nothingLoaded(), "loads nothing")
	})
	t.Run("not root", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.UID = 1000
		f.clients(client1)
		f.run()
		f.Check(f.failed(), "fails")
		f.Check(f.said("must run as root"), "says so")
		f.Check(f.noRuleset(), "writes no ruleset")
	})
	t.Run("nft refuses the ruleset", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.clients(client1)
		f.refuses = true
		f.run()
		f.Check(f.failed(), "fails")
		f.Check(f.said("nft refused"), "says so")
		f.Check(f.nothingLoaded(), "loads nothing")
	})
	t.Run("nft refuses a changed list once", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.clients(client1, client3)
		f.run()
		f.clients(client3)
		f.refuses = true
		f.run()
		f.Check(f.failed(), "fails")
		f.Check(f.loadedHas("    elements = { "+client1+", "+client3+" }"), "the removed address is still in the loaded table")
		f.refuses = false
		f.run()
		f.Check(f.succeeded(), "the next run succeeds")
		f.Check(f.loads() == 3, "the next run loads the new list")
		f.Check(f.loadedLacks(client1), "the removed address is no longer admitted")
	})
	t.Run("an unknown command", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.run("open")
		f.Check(f.failed(), "fails")
		f.Check(f.said("usage:"), "prints the usage")
	})
}

func TestStatus(t *testing.T) {
	t.Parallel()
	t.Run("status with the table loaded", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.clients(client1, client3)
		f.run()
		f.run("status")
		f.Check(f.succeeded(), "succeeds")
		f.Check(f.printed("filone_import loaded"), "says the table is loaded")
		f.Check(f.printed(client1+" "+client3), "names the clients")
		f.Check(f.loads() == 1, "changes nothing")
	})
	t.Run("status with no clients", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.run()
		f.run("status")
		f.Check(f.succeeded(), "succeeds")
		f.Check(f.printed("closed to every address"), "says the port is closed")
	})
	t.Run("status after an edit not yet applied", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.clients(client1, client3)
		f.run()
		f.clients(client3)
		f.run("status")
		f.Check(f.failed(), "fails")
		f.Check(f.printed("admitted to the import service's port: "+client1+" "+client3), "names what the loaded table admits")
		f.Check(f.notPrintedLine("admitted to the import service's port: "+client3), "does not report the edited list as admitted")
		f.Check(f.printed("has not been applied"), "says the list has not been applied")
		f.Check(f.loads() == 1, "loads nothing")
	})
	t.Run("status after an edit the script would refuse", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.clients(client1)
		f.run()
		f.clients("not-an-address")
		f.run("status")
		f.Check(f.failed(), "fails")
		f.Check(f.printed("admitted to the import service's port: "+client1), "names what the loaded table admits")
		f.Check(f.said(ClientsFile+" line 1"), "says why the list is refused")
	})
	t.Run("status with the table gone", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.clients(client1)
		f.run()
		f.setLoaded(nil)
		f.run("status")
		f.Check(f.failed(), "fails")
		f.Check(f.printed("filone_import is missing"), "says the table is missing")
		f.Check(f.loads() == 1, "loads nothing")
	})
	t.Run("status with the table flushed", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.clients(client1)
		f.run()
		f.flushTable()
		f.run("status")
		f.Check(f.failed(), "fails")
		f.Check(f.printed("has lost its drop rule"), "says the drop rule is gone")
		f.Check(f.loads() == 1, "loads nothing")
	})
	t.Run("status with the loaded set changed by hand", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.clients(client1)
		f.run()
		f.setElements(client1 + ", " + client3)
		f.run("status")
		f.Check(f.failed(), "fails")
		f.Check(f.printed("admitted to the import service's port: "+client1+" "+client3), "names what the loaded set admits")
		f.Check(f.printed("changed outside this script"), "says the set was changed outside the script")
		f.Check(f.loads() == 1, "loads nothing")
	})
	t.Run("loaded", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.clients(client1)
		f.run()
		f.run("loaded")
		f.Check(f.succeeded(), "succeeds with the table loaded")
		f.setElements()
		f.run("loaded")
		f.Check(f.succeeded(), "succeeds whatever the set holds")
		f.flushTable()
		f.run("loaded")
		f.Check(f.failed(), "fails with the table flushed")
		f.setLoaded(nil)
		f.run("loaded")
		f.Check(f.failed(), "fails with the table gone")
		f.Check(f.loads() == 1, "loads nothing")
	})
}

// The ruleset byte for byte as the bash version rendered it for a list of
// one: a one-byte difference would reload the table on every reconcile pass.
func TestRulesetBytes(t *testing.T) {
	t.Parallel()
	want := `# Written by scripts/host/import-firewall.sh from /etc/fil-one/import-clients.
# Replaced whole on every change.
table ip filone_import
delete table ip filone_import
table ip filone_import {
  set clients {
    type ipv4_addr
    flags interval
    elements = { 192.0.2.21 }
  }

  # Ahead of Docker's filter chains, so a drop here is final. Only connections
  # Docker translated to the service's port, matched in the direction the
  # client opened them, so the service's answers are never dropped.
  chain forward {
    type filter hook forward priority filter - 10; policy accept;
    ct direction original ct status dnat tcp dport 8443 ip saddr != @clients drop
  }
}
`
	if got := ruleset([]string{client1}); got != want {
		t.Errorf("ruleset differs from the bash rendering:\n%s", got)
	}
	if got := ruleset(nil); got != strings.Replace(want, "    elements = { 192.0.2.21 }\n", "", 1) {
		t.Errorf("empty ruleset differs from the bash rendering:\n%s", got)
	}
}
