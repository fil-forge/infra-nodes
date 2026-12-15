package openbaorestorecleanup

import (
	"os"
	"path"
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/restoreopenbao/baofake"
)

var leftovers = []string{
	baofake.Control + "/openbao-drill-20270101T000000Z",
	baofake.Control + "/openbao.damaged-20270102T000000Z",
	"/etc/fil-one/seal-token.expired-20270103T000000Z",
	"/etc/fil-one/bao-token.rejected-20270104T000000Z",
}

// setup is a node back on a restored store, with what a drill and a restore
// left: a drill directory, a damaged store, an expired seal token and a
// rejected host token, and things that only look like them.
func setup(t *testing.T) *baofake.Node {
	t.Helper()
	f := baofake.New(t)
	f.Write(leftovers[0]+"/rollback.sh", "#!/bin/sh\n")
	f.Write(leftovers[1]+"/vault.db", "damaged\n")
	f.Write(leftovers[2], "old\n")
	f.Write(leftovers[3], "old\n")
	// A file named like a drill directory, which is not one.
	f.Write(baofake.Control+"/openbao-drill-notes", "notes\n")
	return f
}

// inDirOrder is paths, all in one directory, in the order that directory's
// filesystem lists them.
func inDirOrder(f *baofake.Node, paths []string) []string {
	f.T.Helper()
	d, err := os.Open(f.Files.Path(path.Dir(paths[0])))
	if err != nil {
		f.T.Fatal(err)
	}
	defer d.Close()
	names, err := d.Readdirnames(-1)
	if err != nil {
		f.T.Fatal(err)
	}
	var out []string
	for _, name := range names {
		for _, p := range paths {
			if path.Base(p) == name {
				out = append(out, p)
			}
		}
	}
	return out
}

func kept(f *baofake.Node) {
	f.T.Helper()
	for _, p := range leftovers {
		f.Check(f.Exists(p), "keeps %s", p)
	}
}

func TestCleanup(t *testing.T) {
	t.Parallel()
	f := setup(t)
	// The control directory's two come in the order its filesystem lists
	// them, as find printed them; the token files follow, from /etc/fil-one.
	order := inDirOrder(f, leftovers[:2])
	order = append(order, leftovers[2:]...)
	f.Run(Main, "test/node\n")
	f.Check(f.Status == 0, "succeeds (status %d)", f.Status)
	want := "This deletes, on test/node:\n"
	for _, p := range order {
		want += "  " + p + "\n"
	}
	for _, p := range order {
		want += "  deleted " + p + "\n"
	}
	f.Check(f.Output.String() == want, "lists, then deletes\n got %q\nwant %q", f.Output.String(), want)
	for _, p := range leftovers {
		f.Check(!f.Exists(p), "deletes %s", p)
	}
	f.Check(f.Exists(baofake.Control+"/openbao-drill-notes"), "keeps a file that is not a drill directory")
	f.Check(f.Exists(baofake.RaftDir+"/vault.db") && f.Exists("/etc/fil-one/seal-token") && f.Exists("/etc/fil-one/bao-token"), "keeps the store and the tokens")
}

func TestNothingLeft(t *testing.T) {
	t.Parallel()
	f := baofake.New(t)
	f.Run(Main, "")
	f.Check(f.Status == 0 && f.Output.String() == "No restore leftovers on test/node.\n", "says there is nothing to delete")
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, stdin string
		args        []string
		setup       func(f *baofake.Node)
		dies        string
	}{
		{"empty raft directory", "test/node\n", nil, func(f *baofake.Node) {
			f.Files.RemoveAll(baofake.RaftDir)
			f.Mkdir(baofake.RaftDir)
		}, baofake.RaftDir + " is empty or missing, so a directory this script deletes may hold the only copy of the store. Finish the restore, or run the drill's rollback.sh, first."},
		{"missing raft directory", "test/node\n", nil, func(f *baofake.Node) { f.Files.RemoveAll(baofake.RaftDir) },
			baofake.RaftDir + " is empty or missing"},
		{"sealed", "test/node\n", nil, func(f *baofake.Node) { f.Bao().Sealed = true },
			"filone-openbao is not running unsealed, so a directory this script deletes may hold the only working store. Finish the restore, or run the drill's rollback.sh, first."},
		{"stopped", "test/node\n", nil, func(f *baofake.Node) { f.Bao().Running = false }, "filone-openbao is not running unsealed"},
		{"wrong node name", "staging/eu-central-3\n", nil, nil, "'staging/eu-central-3' is not test/node; nothing was deleted"},
		{"unknown option", "test/node\n", []string{"--yes"}, nil, "unknown option: --yes"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			if c.setup != nil {
				c.setup(f)
			}
			f.Run(Main, c.stdin, c.args...)
			f.Check(f.Died(c.dies), "dies with %q", c.dies)
			kept(f)
		})
	}
}

func TestNoAnswer(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Run(Main, "")
	f.Check(f.Status == 1 && f.Err.String() == "", "exits 1 at the end of input, as read does")
	kept(f)
}

func TestHelp(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.Run(Main, "", "-h")
	f.Check(f.Status == 0 && f.Out.String() == usage, "prints the header")
	f.Check(strings.HasPrefix(usage, "Delete what an OpenBao restore or a restore drill left on this node, once it\n"), "the header is the script's")
}
