// Package provisionbackups is the port of provision-backups.sh: store the
// access key this node writes its Postgres and OpenBao backups with, and where
// it writes them, then check that the key can write there.
package provisionbackups

import (
	"encoding/json"
	"io"
	"regexp"
	"strings"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name, the script's without .sh.
const Name = "provision-backups"

// Main runs provision-backups.
//
// Central mints the key and hands back a single-use wrapping token, as it does
// for the seal token. This asks for that token, exchanges it at the central
// OpenBao, and stores what comes back in this node's own OpenBao at
// filone/backup-target: the key pair and the target central minted it for.
// The backup jobs read all five from there, so the key and the target cannot
// disagree, and the key exists on disk only under the node's seal.
//
// It then runs check-backup-target, so a key that cannot write fails here
// rather than at the first backup, uploads the first OpenBao snapshot and
// enables the snapshot timer. On a node that already holds a key it stores
// nothing unless --replace is given, and checks the key it holds.
func Main(h *sys.Host, args []string) {
	n := node.New(h)
	replace := false
	for ; len(args) > 0; args = args[1:] {
		switch args[0] {
		case "--replace":
			replace = true
		case "-h", "--help":
			io.WriteString(h.Stdout, usage)
			h.Exit(0)
		default:
			n.Die("unknown option: %s", args[0])
		}
	}

	n.Init()

	if !n.NodeTakesBackups() {
		n.Say("  %s/node.env sets FILONE_TAKES_BACKUPS=false,", n.NodeDir)
		n.Say("  so this node takes no backups and needs no backup key")
		h.Exit(0)
	}

	if !n.BaoIsUnsealed() {
		n.Die("OpenBao is sealed; run provision-platform.sh first")
	}

	backupPath := node.BackupPath

	if n.BaoHas(backupPath, "access_key_id") && !replace {
		id := bashArg(func() string { return n.BaoGet(backupPath, "access_key_id") })
		n.Say("  backup key already stored: access key %s", id)
		n.Say("  run with --replace after central reissues it")
		checkAndStartSnapshots(n)
		h.Exit(0)
	}

	n.Say("  Central runs 'make mint-appliance-credentials' in infra-central and hands back a")
	n.Say("  wrapping token for the backup key. Paste it here; it is not echoed.")
	n.Say("  Exchanging it spends it, and what comes back is stored in this node's OpenBao.")
	wrappingToken, ok := n.ReadSecret("backup-key wrapping token: ")
	if !ok {
		h.Exit(1)
	}
	n.Say("")
	if wrappingToken == "" {
		n.Die("no wrapping token given")
	}

	// On success this holds the secret access key, so it is never printed.
	body := n.UnwrapAtCentral(wrappingToken, "--reissue-backup-key")
	wrappingToken = ""

	fields := unwrappedFields(h, body)
	body = ""
	if len(fields) != 10 {
		n.Die(`nothing was stored, for the reason above. The wrapping token is spent and
       the key it carried is live in IAM, so ask central to re-mint the region it
       was minted for with MINT_ARGS=--reissue-backup-key, which deletes it.`)
	}

	if replace {
		n.BaoReplaceFields(backupPath, fields...)
	} else {
		n.BaoPutIfAbsent(backupPath, fields...)
	}
	fields = nil

	id := bashArg(func() string { return n.BaoGet(backupPath, "access_key_id") })
	bucket := bashArg(func() string { return n.BaoGet(backupPath, "bucket") })
	prefix := bashArg(func() string { return n.BaoGet(backupPath, "key_prefix") })
	region := bashArg(func() string { return n.BaoGet(backupPath, "aws_region") })
	n.Say("  stored access key %s for s3://%s/%s in %s", id, bucket, prefix, region)

	checkAndStartSnapshots(n)
}

// bashArg is a $(...) in a command's arguments, where a failure is reported
// and leaves the value empty without ending the script.
func bashArg(fn func() string) string {
	var v string
	sys.Catch(func() { v = fn() })
	return v
}

// checkAndStartSnapshots enables the snapshot timer once the stored key has
// written to the target, and not before: a timer enabled on a node whose key
// cannot write would fail every day until the stale-snapshot alert noticed.
// The first snapshot runs here, in the foreground, so a host token that
// cannot take one stops this at the prompt, and the alert has a value to
// watch from the start.
func checkAndStartSnapshots(n *node.Node) {
	n.StreamOK(n.Self, "check-backup-target")
	n.StreamOK(n.Self, "snapshot-openbao")
	// The timer may not be on the box yet: this can run before the first
	// reconcile pass has installed the checkout's units.
	n.SyncSystemdUnits()
	if !n.Exec(sys.Cmd{Argv: []string{"systemctl", "enable", "--now", node.SnapshotTimer}, Stderr: n.Stderr}).OK() {
		n.Die("could not enable %s", node.SnapshotTimer)
	}
	n.Say("  %s enabled", node.SnapshotTimer)
}

var (
	bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)
	awsRegion  = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]$`)
)

// unwrappedFields is the Python provision-backups.sh ran on the unwrapped
// response: the five fields central wraps, the key pair and the target it may
// write to, as name/value pairs with access_key_id first, because it is the
// field BaoPutIfAbsent looks up. A response that lacks one, or holds one this
// node must not use, is reported on stderr and gives no pairs.
//
// The key prefix has to be this node's region: central's writer for a region
// can write only under that region's key prefix, so a key minted for another
// region is a token delivered to the wrong node. The bucket and AWS region end
// up in the upload URL, so they are held to the forms S3 accepts.
func unwrappedFields(h *sys.Host, body string) []string {
	fail := func(msg string) []string {
		h.Warn("%s", msg)
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(body))
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return fail("json.decoder.JSONDecodeError: " + err.Error())
	}
	if rest := strings.TrimLeft(body[dec.InputOffset():], " \t\n\r"); rest != "" {
		return fail("json.decoder.JSONDecodeError: Extra data")
	}
	top, ok := doc.(map[string]any)
	if !ok {
		return fail("AttributeError: the unwrapped response is not a JSON object")
	}
	data, _ := top["data"].(map[string]any)
	if pyFalsy(top["data"]) {
		data = map[string]any{}
	} else if data == nil {
		return fail("AttributeError: the unwrapped response's data is not a JSON object")
	}

	names := []string{"access_key_id", "secret_access_key", "bucket", "key_prefix", "aws_region"}
	values := map[string]string{}
	var missing []string
	for _, name := range names {
		s, isString := data[name].(string)
		if !isString || s == "" {
			missing = append(missing, name)
			continue
		}
		values[name] = s
	}
	if len(missing) > 0 {
		return fail("the unwrapped response lacks " + strings.Join(missing, ", "))
	}

	regionLabel := h.Env.Get("REGION_LABEL")
	if values["key_prefix"] != regionLabel+"/" {
		return fail("central minted the key for key prefix " + values["key_prefix"] + ", but this node is " +
			regionLabel + " and writes only under " + regionLabel + "/")
	}
	if !bucketName.MatchString(values["bucket"]) {
		return fail("central sent a bucket name S3 does not accept: " + values["bucket"])
	}
	if !awsRegion.MatchString(values["aws_region"]) {
		return fail("central sent an AWS region that is not one: " + values["aws_region"])
	}

	// NUL separated on the way out of Python, so a value holding a NUL split
	// into more fields than ten, and nothing was stored.
	var fields []string
	for _, name := range names {
		v := values[name]
		if strings.ContainsRune(v, 0) {
			return nil
		}
		fields = append(fields, name, v)
	}
	return fields
}

// pyFalsy is Python's `not value` for a decoded JSON value.
func pyFalsy(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return x == ""
	case bool:
		return !x
	case float64:
		return x == 0
	case map[string]any:
		return len(x) == 0
	case []any:
		return len(x) == 0
	}
	return false
}
