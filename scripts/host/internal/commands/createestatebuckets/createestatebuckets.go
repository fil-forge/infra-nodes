// Package createestatebuckets is the port of
// scripts/host/create-estate-buckets.sh: create the estate's buckets on this
// node's Ingot, set each one's default encryption to "none" and read it back,
// and write the list the import service assigns accounts from into the node's
// OpenBao at import-service#buckets.
package createestatebuckets

import (
	"regexp"
	"sort"
	"strings"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name.
const Name = "create-estate-buckets"

// help is what --help prints: lines 2 to 33 of the bash script, its header
// comment, with the comment marks taken off.
const help = `Create the estate's buckets on this node's Ingot, set each one's default
encryption to "none" and read it back, and write the list the import service
assigns accounts from into the node's OpenBao at import-service#buckets.

The buckets are estate-p<first> onward, three digits each, <count> of them.
The count comes from the estate's size, which this node cannot read, so it is
an argument: docs/runbook/set-up-estate-buckets.md says how to work it out.

It runs with the tenant's short-lived admin key, read from the JSON Hilt
printed when it created the key, and refuses to start without one, with one
that never expires, or with one that lacks a permission it needs. The S3
calls run in a throwaway container of the import service's image on the
filone network, which reaches Ingot as the service does; the key goes in by
name, never in an argument. Each bucket's space comes from Ingot's own
database, where Hilt's answer to the creation was recorded.

Idempotent. A bucket the tenant already holds is left as it is, its
encryption set only when it does not already read "none", and a run that
stopped part way is finished by running it again. The list in OpenBao only
grows: a run whose list would drop, reorder or re-space a bucket already
listed stops before it creates anything, and an unchanged list is not
written. A bucket another tenant holds stops the run.

--dry-run makes only the reads: it lists the tenant's buckets and reads their
encryption and spaces, says what it would create, set and write, and changes
nothing. It needs the admin key all the same.

The service reads the list once, at start: scripts/host/deploy-import.sh
renders it and recreates the service.

Usage:
  scripts/host/create-estate-buckets.sh --count <n> --admin-key-file <file> [--first <n>] [--dry-run]
`

const usage = "usage: create-estate-buckets.sh --count <n> --admin-key-file <file> [--first <n>] [--dry-run]"

var spaceDID = regexp.MustCompile(`^did:[a-z0-9]+:[^[:space:]]+$`)

// Main runs the command.
func Main(h *sys.Host, args []string) {
	count, first, keyFile, dryRun := "", "1", "", false
	// value is ${2:?$usage}: a missing or empty value stops the run, as bash
	// does, naming the line the option was on in the bash version.
	value := func(i, line int) string {
		if i+1 >= len(args) || args[i+1] == "" {
			h.Warn("create-estate-buckets.sh: line %d: 2: %s", line, usage)
			h.Exit(1)
		}
		return args[i+1]
	}
	for i := 0; i < len(args); {
		switch args[i] {
		case "--count":
			count = value(i, 43)
			i += 2
		case "--first":
			first = value(i, 44)
			i += 2
		case "--admin-key-file":
			keyFile = value(i, 45)
			i += 2
		case "--dry-run":
			dryRun = true
			i++
		case "-h", "--help":
			h.Stdout.Write([]byte(help))
			h.Exit(0)
		default:
			h.Die("unexpected argument '%s'\n       %s", args[i], usage)
		}
	}
	if count == "" {
		h.Die("%s", usage)
	}
	if keyFile == "" {
		h.Die("no admin key. %s", usage)
	}

	names, ok := node.EstateBucketNames(first, count)
	if !ok {
		h.Die("--first %s --count %s does not name estate-p001 to estate-p999: both are whole\n       numbers from 1, and the last bucket's number has three digits.", first, count)
	}

	n := node.New(h)
	// Before anything on the node is touched.
	key, ok := n.EstateAdminKeyRead(keyFile)
	if !ok {
		h.Die("refusing to run with the admin key in %s: %s", keyFile, key.Problem)
	}

	n.Init()

	dry := ""
	if dryRun {
		dry = ": dry run"
	}
	h.Say("=== estate buckets (%s)%s ===", n.Name, dry)
	h.Say("  admin key %s, expiring %s", key.ID, key.Expires)

	if !n.BaoIsUnsealed() {
		h.Die("OpenBao is sealed; run deploy-platform.sh first")
	}
	path, field := node.EstateBucketsBaoPath, node.EstateBucketsBaoField
	if !n.BaoPathExists(path) {
		h.Die("OpenBao has no %s/%s yet. Store the import service's\n       secrets first: docs/runbook/set-up-import-service.md.", node.BaoMount, path)
	}

	image := n.ImportServiceImage()
	if !h.Quiet("docker", "image", "inspect", image) {
		h.Die("the import service's image %s is not on this host; run scripts/host/deploy-import.sh\n       first, which pulls it.", image)
	}

	// The list already stored, if any. Checked by name before anything is
	// created, so a --first or --count that would drop or reorder a listed
	// bucket stops here.
	listed := ""
	if n.BaoHas(path, field) {
		listed = n.BaoGet(path, field)
		if why, ok := node.BucketListValid(listed); !ok {
			h.Die("OpenBao's %s/%s#%s is not a bucket list: %s", node.BaoMount, path, field, why)
		}
	}
	listedNames := firstFields(listed)
	if !node.BucketListExtends(listedNames, names) {
		h.Die("OpenBao lists %d buckets, from %s\n       to %s, and this run's %s to\n       %s does not keep them at its start. The list only grows: start --first at\n       the list's first bucket and take a --count that reaches past its last.",
			count_(listedNames), head(listedNames), tail(listedNames), head(names), tail(names))
	}

	h.Say("  buckets %s to %s, %d of them", head(names), tail(names), count_(names))

	// --- 1. Buckets and their encryption ------------------------------------

	h.Say("[1/3] Buckets and their encryption")
	dryArg := "0"
	if dryRun {
		dryArg = "1"
	}
	r := n.EstateS3(key.ID, key.Secret, dryArg, []byte(names+"\n"))
	results := r.Out()
	if results != "" {
		for _, line := range strings.Split(results, "\n") {
			h.Say("  %s", strings.Trim(line, " \t"))
		}
	}
	if r.Code != 0 {
		h.Die("the run stopped: %s\n       The buckets above are done, and running this again carries on from there.",
			lastLines(string(r.Stderr), 5))
	}
	if count_(results) != count_(names) {
		h.Die("the S3 calls answered for %d of %d buckets", count_(results), count_(names))
	}

	// --- 2. Spaces ----------------------------------------------------------

	h.Say("[2/3] Spaces")
	// A bucket a dry run would create has no space yet.
	var present []string
	for _, line := range sys.Lines(results + "\n") {
		f := awkFields(line)
		if field2(f) != "would-create" {
			present = append(present, field1(f))
		}
	}
	presentText := sys.TrimNewlines(strings.Join(present, "\n") + "\n")
	spaces := ""
	if presentText != "" {
		spaces = n.EstateBucketSpaces(sys.Fields(presentText)...)
	}

	list, tenants := "", ""
	for _, bucket := range sys.Lines(presentText + "\n") {
		bucket = strings.Trim(bucket, " \t")
		if bucket == "" {
			continue
		}
		var rows []string
		for _, line := range sys.Lines(spaces + "\n") {
			if field1(awkFields(line)) == bucket {
				rows = append(rows, line)
			}
		}
		if len(rows) == 0 {
			h.Die("Ingot's database has no row for %s, which the S3 calls report it holds", bucket)
		}
		f := readFields(rows[0], 3)
		space, tenant := f[1], f[2]
		if !spaceDID.MatchString(space) {
			h.Die("Ingot records '%s' as %s's space, which is not a DID", space, bucket)
		}
		if list != "" {
			list += "\n"
		}
		list += bucket + " " + space
		tenants += tenant + "\n"
	}

	if tenants != "" {
		tenants = sortUnique(strings.TrimSuffix(tenants, "\n"))
		if count_(tenants) != 1 {
			h.Die("the buckets belong to more than one tenant: %s", strings.ReplaceAll(tenants+"\n", "\n", " "))
		}
		if !strings.HasPrefix(tenants, "did:plc:") {
			h.Die("Ingot records the buckets' tenant as %s, which is not a Hilt tenant", tenants)
		}
		h.Say("  %d buckets, all of tenant %s", count_(presentText), tenants)
	}

	// --- 3. The list --------------------------------------------------------

	h.Say("[3/3] The list in %s/%s#%s", node.BaoMount, path, field)
	if dryRun {
		would := 0
		for _, line := range sys.Lines(results + "\n") {
			if field2(awkFields(line)) == "would-create" && line != "" {
				would++
			}
		}
		h.Say("  dry run: would create %d buckets and list %d; OpenBao lists", would, count_(names))
		h.Say("  %d now. Nothing was created, set or written.", count_(listed))
		h.Exit(0)
	}

	if why, ok := node.BucketListValid(list); !ok {
		h.Die("the list this run made is not one the import service would read: %s", why)
	}
	if !node.BucketListExtends(listed, list) {
		h.Die("a bucket OpenBao lists now has another space in Ingot, so the list would change what the\n       ledger has already assigned. Nothing was written. Compare\n       'bao kv get -mount=%s -field=%s %s'\n       with Ingot's ingot.buckets before going on.", node.BaoMount, field, path)
	}

	if list == listed {
		h.Say("  unchanged: %d buckets", count_(list))
		h.Exit(0)
	}

	// patch, so the service's other secrets at this path stay. The list goes
	// in over stdin.
	argv := []string{"docker", "exec", "-i", "-e", "BAO_ADDR=http://127.0.0.1:8200", "-e", "BAO_TOKEN", node.BaoContainer,
		"bao", "kv", "patch", "-mount=" + node.BaoMount, path, field + "=-"}
	if !h.Exec(sys.Cmd{Argv: argv, Env: h.Env.With("BAO_TOKEN=" + n.BaoToken()), Stdin: []byte(list), Stderr: h.Stderr}).OK() {
		h.Die("could not write %s/%s#%s", node.BaoMount, path, field)
	}
	n.MarkOpenbaoWritten()
	n.RequestOpenbaoSnapshot()

	h.Say("  written: %d buckets.", count_(list))
	h.Say("  Next: scripts/host/deploy-import.sh, which renders the list and restarts the service.")
}

// count_ is $(grep -c . <<<"$text"): the lines that are not empty.
func count_(text string) int {
	k := 0
	for _, l := range sys.Lines(text + "\n") {
		if l != "" {
			k++
		}
	}
	return k
}

// head and tail are $(head -n1 <<<"$text") and $(tail -n1 <<<"$text").
func head(text string) string {
	l, _, _ := strings.Cut(text, "\n")
	return l
}

func tail(text string) string { return sys.TrimPrefixLongest(text, "\n") }

// lastLines is $(tail -n <k> file): its last k lines, without the trailing
// newlines.
func lastLines(text string, k int) string {
	lines := sys.Lines(text)
	if len(lines) > k {
		lines = lines[len(lines)-k:]
	}
	return sys.TrimNewlines(strings.Join(lines, "\n"))
}

// firstFields is $(awk '{ print $1 }' <<<"$text").
func firstFields(text string) string {
	var out []string
	for _, line := range sys.Lines(text + "\n") {
		out = append(out, field1(awkFields(line)))
	}
	return sys.TrimNewlines(strings.Join(out, "\n") + "\n")
}

// awkFields splits a line as awk's default field separator does: on runs of
// blanks, leading and trailing ones ignored.
func awkFields(line string) []string {
	return strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == '\t' })
}

func field1(f []string) string {
	if len(f) > 0 {
		return f[0]
	}
	return ""
}

func field2(f []string) string {
	if len(f) > 1 {
		return f[1]
	}
	return ""
}

// readFields is `read -r a b c <<<"$text"` into count variables: the first
// line split on blanks, the last variable taking the rest, trailing blanks
// trimmed.
func readFields(text string, count int) []string {
	line, _, _ := strings.Cut(text, "\n")
	out := make([]string, count)
	isBlank := func(c byte) bool { return c == ' ' || c == '\t' }
	i := 0
	for k := 0; k < count; k++ {
		for i < len(line) && isBlank(line[i]) {
			i++
		}
		if k == count-1 {
			out[k] = strings.TrimRight(line[i:], " \t")
			break
		}
		j := i
		for j < len(line) && !isBlank(line[j]) {
			j++
		}
		out[k] = line[i:j]
		i = j
	}
	return out
}

// sortUnique is $(sort -u <<<"$text") in the C locale.
func sortUnique(text string) string {
	lines := sys.Lines(text + "\n")
	sort.Strings(lines)
	var out []string
	for i, l := range lines {
		if i == 0 || l != lines[i-1] {
			out = append(out, l)
		}
	}
	return sys.TrimNewlines(strings.Join(out, "\n") + "\n")
}
