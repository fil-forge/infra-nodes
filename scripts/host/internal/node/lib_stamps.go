package node

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// --- Metrics -------------------------------------------------------------------

// libVisible is the files a shell glob `dir/*` matches: dot files left out.
func (n *Node) libVisible(pattern string) []string {
	var out []string
	for _, p := range n.Files.Glob(pattern) {
		if !strings.HasPrefix(libShellBasename(p), ".") {
			out = append(out, p)
		}
	}
	return out
}

// libWriteOrExit writes a file the way a redirect under set -e does: a
// failure stops the run with status 1.
func (n *Node) libWriteOrExit(p string, data []byte, mode fs.FileMode) {
	if err := n.Files.WriteAtomic(p, data, mode); err != nil {
		n.Warn("%s: %v", p, err)
		n.Exit(1)
	}
}

// StampDeploySuccess is stamp_deploy_success: stamp a successful deploy for
// Alloy's textfile collector to scrape. The metric a deadman alert watches:
// a node that stops deploying, stops reconciling or stops running at all
// goes stale here, which no per-deploy alert can see.
//
// Each project keeps a timestamp next door and the whole .prom file is
// rewritten from all of them. One family per file: the textfile collector
// concatenates what it finds, and the same metric name declared in two files
// is a parse error that takes every metric on the node down with it.
func (n *Node) StampDeploySuccess(project string) {
	for _, d := range []string{n.MetricsDir, n.StateDir + "/deploys", n.RevisionsDir} {
		if err := n.Files.MkdirAll(d, 0o755); err != nil {
			n.Warn("mkdir: cannot create directory '%s': %v", d, err)
			n.Exit(1)
		}
	}
	n.libWriteOrExit(n.StateDir+"/deploys/"+project, []byte(strconv.FormatInt(n.Now().Unix(), 10)+"\n"), 0o644)

	// Which revision this project was deployed from. reconcile diffs the new
	// checkout against it, so a deploy that failed is retried on the next
	// pass: the checkout HEAD has already moved to the failed commit by then,
	// and diffing against that would report nothing left to do.
	r := n.Exec(sys.Cmd{Argv: []string{"git", "-C", n.Checkout, "rev-parse", "HEAD"}, Stderr: n.Stderr})
	n.libWriteOrExit(n.RevisionsDir+"/"+project, r.Stdout, 0o644)
	if !r.OK() {
		n.Exit(r.Code)
	}

	var b strings.Builder
	b.WriteString("# HELP deploy_last_success_timestamp Unix time of the last successful deploy.\n")
	b.WriteString("# TYPE deploy_last_success_timestamp gauge\n")
	for _, stamp := range n.libVisible(n.StateDir + "/deploys/*") {
		if !n.Files.IsFile(stamp) {
			continue
		}
		value, _ := n.Files.ReadString(stamp)
		b.WriteString("deploy_last_success_timestamp{project=\"" + libShellBasename(stamp) + "\"} " + value + "\n")
	}
	n.libWriteOrExit(n.MetricsDir+"/deploy.prom", []byte(b.String()), 0o644)

	n.PublishNodeStatus()
}

// PostgresWALDockerWait is FILONE_POSTGRES_WAL_DOCKER_WAIT: how long each
// Docker call that reads Postgres waits, StampPostgresWAL's and lib/walg's
// through postgres_docker, as the text lib.sh printed and as a duration.
// Past psql's own ten seconds, so psql's timeout ends a slow query first and
// the kill is left for a Docker daemon that has stopped answering. A test
// shortens it.
func (n *Node) PostgresWALDockerWait() (string, time.Duration) {
	text := n.Env.Default("FILONE_POSTGRES_WAL_DOCKER_WAIT", "20")
	secs, err := strconv.ParseFloat(text, 64)
	if err != nil || secs < 0 {
		secs = 0
	}
	return text, time.Duration(secs * float64(time.Second))
}

var libWALValues = regexp.MustCompile(`^[0-9]+ [0-9]+$`)

// StampPostgresWAL is stamp_postgres_wal: report the node's Postgres WAL
// position and the size of its databases to Alloy's textfile collector, in
// postgres.prom. They measure what archiving the WAL would cost before it is
// turned on:
//
//	postgres_wal_position_bytes    where Postgres is writing WAL, in bytes from
//	                               0/0. It only moves forward, so its rate() is
//	                               the WAL the node writes per second, and no
//	                               statistics reset touches it.
//	postgres_databases_size_bytes  pg_database_size summed over every
//	                               database: about what a base backup copies,
//	                               less the WAL it carries.
//
// reconcile calls it on every pass. It only reads, and it never fails or
// holds up the pass: psql gets ten seconds, its query eight, so a wedged
// Postgres is not left a backend per pass, and each Docker call gets
// FILONE_POSTGRES_WAL_DOCKER_WAIT, so a Docker daemon that has stopped
// answering does not hold the pass up ahead of its checkout update. Every
// failure is a warning. When Postgres is not running or gives no answer, it
// removes postgres.prom, so the series stop rather than stay at a value that
// no longer moves.
//
// Over the container's own socket, as admin, as reset-apps.sh queries it:
// the image trusts local connections, so no password is involved. The
// container is found by its Compose labels, as EnsureAppDatabase finds it.
func (n *Node) StampPostgresWAL() {
	deadlineText, deadline := n.PostgresWALDockerWait()
	// Killed, so a client that is stuck cannot outlive its deadline: the
	// Runner's timeout, which lib.sh got from `timeout -s KILL`, ends with
	// 124. Only the client dies; inside the container, psql's timeout still
	// ends the query.
	ps := n.Exec(sys.Cmd{Argv: []string{"docker", "ps", "-q",
		"--filter", "label=com.docker.compose.project=filone-platform",
		"--filter", "label=com.docker.compose.service=postgres"}, Timeout: deadline, Stderr: n.Stderr})
	switch {
	case ps.Code == 124 || ps.Code == 137:
		n.PostgresWALUnreported("Docker did not list the Postgres container within " + deadlineText + "s")
		return
	case ps.Code != 0:
		n.PostgresWALUnreported("Docker did not list the Postgres container")
		return
	}
	container, _, _ := strings.Cut(ps.Out(), "\n")
	if container == "" {
		n.PostgresWALUnreported("Postgres is not running")
		return
	}

	// One row, the two numbers separated by a space. Anything else, an error
	// included, is no answer.
	var both bytes.Buffer
	q := n.Exec(sys.Cmd{Argv: []string{"docker", "exec", "-e", "PGOPTIONS=-c statement_timeout=8s",
		container, "timeout", "10", "psql", "-X", "-U", "admin", "-d", "admin", "-v", "ON_ERROR_STOP=1", "-At", "-F", " ", "-c",
		"SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), '0/0'),\n            (SELECT sum(pg_database_size(oid)) FROM pg_database)"},
		Timeout: deadline, Stdout: &both, Stderr: &both})
	values := sys.TrimNewlines(both.String())
	status := q.Code
	// Either timeout stops its command silently: psql's with 124 from GNU's
	// (Debian) or 143 from BusyBox's (Alpine), the host's with 137 or 124.
	// The status cannot tell them apart, so the warning names both limits.
	switch status {
	case 124, 137, 143:
		values = "no answer in time (psql has 10s, Docker " + deadlineText + "s)"
	}
	if status != 0 || !libWALValues.MatchString(values) {
		n.PostgresWALUnreported("Postgres gave no WAL position (status " + strconv.Itoa(status) + "): " + strings.ReplaceAll(values, "\n", " "))
		return
	}

	// Written aside and moved, as deploy.prom is, so a scrape never reads
	// half a file. Both families are declared here and in no other file.
	position, size, _ := strings.Cut(values, " ")
	text := "# HELP postgres_wal_position_bytes Where Postgres is writing WAL, in bytes from 0/0. Its rate is the WAL written per second.\n" +
		"# TYPE postgres_wal_position_bytes counter\n" +
		"postgres_wal_position_bytes " + position + "\n" +
		"# HELP postgres_databases_size_bytes The size of every database in Postgres, summed.\n" +
		"# TYPE postgres_databases_size_bytes gauge\n" +
		"postgres_databases_size_bytes " + size + "\n"
	if !n.Files.IsDir(n.MetricsDir) {
		n.PostgresWALUnreported("could not create a file in " + n.MetricsDir)
		return
	}
	if err := n.Files.WriteAtomic(n.MetricsDir+"/postgres.prom", []byte(text), 0o644); err != nil {
		n.PostgresWALUnreported("could not write " + n.MetricsDir + "/postgres.prom")
	}
}

// PostgresWALUnreported is postgres_wal_unreported: warn that this pass
// reports no WAL position, and remove the last report.
func (n *Node) PostgresWALUnreported(reason string) {
	n.Warn("WARNING: %s; Postgres's WAL position goes unreported this pass", reason)
	if err := n.Files.Remove(n.MetricsDir + "/postgres.prom"); err != nil {
		n.Warn("WARNING: could not remove %s/postgres.prom, which keeps its last values", n.MetricsDir)
	}
}

// --- The status document -------------------------------------------------------

// PublishNodeStatus is publish_node_status: write what this node is running
// to a file Caddy serves at
// https://<every piri hostname>/.well-known/filone-node-status.json.
//
// Nothing else on the node says which commit it reached, so nothing could
// tell a merged image bump from a broken one: the merge happens up to an hour
// before the node applies it. scripts/ci/smoke-test.sh reads both halves from
// here, and they answer different questions.
//
// `reconcile` is the commit the node has reached. Every pass stamps it,
// whether or not it deployed anything, so a merge that touches only CI or
// docs advances it too. That is the entry to wait on after a merge.
//
// `platform` and `apps` are the revision each project was last deployed
// from, which only moves when that project actually deploys. That is the
// entry the pin comparison has to be made against.
//
// The running digests are read off the containers rather than out of
// versions.env, which is the point. A pin the node never applied shows up as
// a mismatch instead of as agreement with itself.
//
// Public and unauthenticated, and it carries nothing else: a commit SHA from
// a public repository and digests of public images.
func (n *Node) PublishNodeStatus() {
	// Everything StampDeploySuccess has recorded, rather than a list here
	// that would go stale the next time a project or a pass is added.
	type project struct {
		Revision  string `json:"revision"`
		StampedAt *int64 `json:"stamped_at"`
	}
	var projects orderedObject
	for _, file := range n.libVisible(n.RevisionsDir + "/*") {
		if !n.Files.IsFile(file) {
			continue
		}
		name := libShellBasename(file)
		revision, _ := n.Files.ReadString(file)
		if revision == "" {
			continue
		}
		p := project{Revision: revision}
		if stamp := n.StateDir + "/deploys/" + name; n.Files.IsFile(stamp) {
			s, _ := n.Files.ReadString(stamp)
			if s != "" {
				seconds, err := strconv.ParseInt(s, 10, 64)
				if err != nil || strings.Trim(s, "0123456789") != "" {
					n.Warn("the deploy stamp %s holds %q, not a Unix time", stamp, s)
					n.Exit(5)
				}
				p.StampedAt = &seconds
			}
		}
		projects.set(name, p)
	}

	// Absent rather than fatal when a container is not there. A platform
	// deploy stamps too, and platform is provisioned before apps exist. Each
	// Piri is listed under its own service name, so a Piri left on an old
	// image shows up as one mismatch rather than hiding behind the others.
	var images orderedObject
	piris := strings.ReplaceAll(strings.Join(n.PiriContainers(), "\n"), "filone-", "")
	for _, service := range append(sys.Fields(piris), "ingot") {
		// Two hops: the container carries an image ID, the image carries the
		// repository digest. Empty when the image was never pulled from a
		// registry.
		imageID := n.Cmd("docker", "container", "inspect", "--format", "{{.Image}}", "filone-"+service).Out()
		digest := ""
		if imageID != "" {
			digest = n.Cmd("docker", "image", "inspect", "--format", "{{if .RepoDigests}}{{index .RepoDigests 0}}{{end}}", imageID).Out()
		}
		var value *string
		if digest != "" {
			value = &digest
		}
		images.set(service, value)
	}

	status := struct {
		Node        string        `json:"node"`
		Stage       string        `json:"stage"`
		PublishedAt string        `json:"published_at"`
		Projects    orderedObject `json:"projects"`
		Images      orderedObject `json:"images"`
	}{n.Name, n.Getenv("STAGE"), n.Now().UTC().Format("2006-01-02T15:04:05Z"), projects, images}
	var doc bytes.Buffer
	enc := json.NewEncoder(&doc)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(status); err != nil {
		n.Warn("could not encode the node status: %v", err)
		n.Exit(1)
	}
	// Written aside and moved, as deploy.prom is: Caddy serves this file to
	// the public and must never see a half-written one.
	n.libWriteOrExit(n.StateDir+"/filone-node-status.json", doc.Bytes(), 0o644)
}

// orderedObject is a JSON object that keeps its members in the order they
// were set, a name set again keeping its first place.
type orderedObject struct {
	names  []string
	values map[string]any
}

func (o *orderedObject) set(name string, value any) {
	if o.values == nil {
		o.values = map[string]any{}
	}
	if _, seen := o.values[name]; !seen {
		o.names = append(o.names, name)
	}
	o.values[name] = value
}

func (o orderedObject) MarshalJSON() ([]byte, error) {
	b := []byte{'{'}
	for i, name := range o.names {
		if i > 0 {
			b = append(b, ',')
		}
		k, err := json.Marshal(name)
		if err != nil {
			return nil, err
		}
		v, err := json.Marshal(o.values[name])
		if err != nil {
			return nil, err
		}
		b = append(append(append(b, k...), ':'), v...)
	}
	return append(b, '}'), nil
}
