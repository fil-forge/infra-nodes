// Package provisionapps is the port of provision-apps.sh: start Piri and
// Ingot on a new node for the first time, and check that the node actually
// works.
//
// The only command that lets a Piri create a proof set; see
// node.WriteNewProofSetMarkers.
//
// Runs after onboarding. Piri's first `piri init` calls the registrar for
// approval and gets a 403 for any DID that is not on the delegator's allow
// list, so running this before central has registered the node produces a
// crash loop that names nothing useful.
//
// Interactive: it asks for the secrets only the apps read, the ones OpenBao
// does not hold yet. Safe to re-run, because a stored secret is kept and not
// asked for again.
package provisionapps

import (
	"bytes"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name, the script's without .sh.
const Name = "provision-apps"

// DeployCommand is the command provision-apps runs as a child process to
// start the apps.
const DeployCommand = "deploy-apps"

type provision struct {
	*node.Node
	piris []string
}

// Main runs provision-apps.
func Main(h *sys.Host, args []string) {
	p := &provision{Node: node.New(h)}
	p.Init()

	p.Say("=== provision apps (%s) ===", p.Name)

	// Stop before anything is asked for or started if node.env lacks a value
	// the apps need.
	p.RequireAppsInputs()

	// --- 1. What onboarding was supposed to leave behind ----------------------

	p.Say("[1/4] Checking onboarding completed")
	if !p.BaoIsUnsealed() {
		p.Die("OpenBao is sealed; run provision-platform.sh first")
	}

	p.piris = p.PiriServices()

	for _, service := range p.piris {
		if !p.BaoHas(service, "did") {
			p.Die("no %s DID in OpenBao; run keygen.sh", service)
		}
	}
	if !p.BaoHas("ingot", "hilt_proof") {
		p.Die(`OpenBao has no hilt-to-ingot delegation, so onboarding has not finished.
       onboarding-request.sh prints what Forge Central needs; store-hilt-proof.sh
       installs the delegation they send back.`)
	}

	for _, service := range p.piris {
		p.Say("  %s: %s (key: %s)", service, subst(func() string { return p.PiriDID(service) }),
			subst(func() string { return p.BaoGet(service, "did") }))
	}
	// Ingot has two identities: the did:web it signs as, and the key that
	// document publishes. The delegation's audience is the did:web, so that
	// one leads.
	ingotDID := p.required("INGOT_DID", 57)
	p.Say("  Ingot: %s (key: %s)", ingotDID, subst(func() string { return p.BaoGet("ingot", "did") }))

	// A Piri's data directory sits one level below its volume's mount point,
	// and no deploy creates it. Here, on a new volume only: one holding
	// anything besides lost+found keeps its data at the root, from before the
	// move into the directory, and a new empty directory there would start
	// Piri without it.
	for _, service := range p.piris {
		dir := p.PiriDataDir(service)
		volume := dirname(dir)
		if p.Files.Exists(dir) || !p.isMountPoint(volume) {
			continue
		}
		if p.holdsData(volume) {
			p.Die("%s holds data outside %s; move it into %s first", volume, dir, dir)
		}
		if err := p.Files.InstallDir(dir, 0o755); err != nil {
			p.Warn("install: cannot create directory '%s': %v", dir, err)
			p.Exit(1)
		}
		p.Say("  created %s", dir)
	}

	// --- 2. Operator-supplied secrets ------------------------------------------

	// deploy-apps refuses to start the apps without them.
	p.Say("[2/4] Operator-supplied secrets")
	p.PromptSecret("external", "chain_rpc_token", "chain.love access token")
	if p.PiriUsesS3() {
		p.PromptSecret("external", "piri_s3_access_key_id", "Piri object storage access key id")
		p.PromptSecret("external", "piri_s3_secret_access_key", "Piri object storage secret access key")
	} else {
		p.Say("  node.env names no object storage, so no object storage credentials are needed")
	}

	// --- 3. Start ----------------------------------------------------------------

	p.Say("[3/4] Starting")
	// The one step provisioning adds to the ordinary deploy path: permission
	// for a Piri with no config to create its proof set. Every other start,
	// from deploy-apps, reconcile or a standby after a failover, runs init
	// with --require-existing-proof-set and cannot. A first init that fails
	// keeps its marker, so rerunning this command retries.
	p.WriteNewProofSetMarkers(p.piris...)
	if p.piriNeedsInit() {
		// `piri init` registers the provider and creates the proof set,
		// waiting on both transactions. That wait is minutes long and every
		// sign of it living or being stuck is in Piri's log, which nothing
		// else here would show.
		p.Say("  first Piri start; the Piri logs follow, each prefixed with its service name")
		p.runDeployStreamingPiriLog()
	} else {
		p.StreamOK(p.Self, DeployCommand)
	}

	// --- 4. Acceptance -------------------------------------------------------------

	p.Say("[4/4] Acceptance checks")

	failures := 0

	// "Unsealed" on its own proves nothing about now: OpenBao unseals at
	// startup and stays unsealed even after central becomes unreachable.
	// Restarting it is the only check that exercises the transit path, and it
	// is the same path a reboot or an image bump will take.
	if !p.check("OpenBao restarts and unseals against central", p.sealRoundtrip) {
		failures++
	}

	for _, service := range p.piris {
		if !p.checkCmd(service+" answers /readyz",
			"docker", "exec", "filone-"+service, "wget", "-q", "-O", "-", "http://localhost:3000/readyz") {
			failures++
		}
	}

	if !p.checkCmd("Ingot answers /health",
		"docker", "exec", "filone-ingot", "curl", "-sf", "http://localhost:9000/health") {
		failures++
	}

	for _, service := range p.piris {
		url := p.PiriPublicURL(service)
		if !p.checkCmd("Caddy serves "+url+" with an issued certificate",
			"curl", "-sf", "--max-time", "20", url+"/readyz") {
			failures++
		}
		if !p.checkCmd("Caddy serves the node status document at "+url,
			"curl", "-sf", "--max-time", "20", url+"/.well-known/filone-node-status.json") {
			failures++
		}
	}

	ingotHostname := p.required("INGOT_HOSTNAME", 240)
	if !p.checkCmd("Caddy serves "+ingotHostname+" with an issued certificate",
		"curl", "-sf", "--max-time", "20", "https://"+ingotHostname+"/health") {
		failures++
	}

	if failures > 0 {
		p.Die(`%d acceptance check(s) failed. The node is running but not finished;
       docs/RUNBOOK.md has what each check means when it fails.`, failures)
	}

	// Bootstrap installs the units too, but a node bootstrapped from a
	// revision that did not have them yet, or one whose checkout has moved
	// since, reaches this point with nothing in /etc/systemd/system for the
	// operator to enable. Only the reconcile timer would install them, and it
	// cannot run until it exists.
	p.Say("")
	p.Say("Installing the systemd units")
	p.SyncSystemdUnits()

	p.Say("")
	p.Say("=== node provisioned ===")
	p.Say("Last step, the timers:")
	p.Say("  systemctl enable --now filone-reconcile.timer")
	p.Say("  systemctl enable --now filone-seal-token-renew.timer")
	// The same test as the unit's ConditionPathExists: a node with a ZFS
	// pool.
	if p.Files.IsDir("/proc/spl/kstat/zfs") {
		p.Say("  systemctl enable --now filone-pool-health.timer")
	}
}

// subst is a command substitution inside echo's arguments: a die in fn says
// so on stderr and leaves the value blank, and the command goes on.
func subst(fn func() string) string {
	s := ""
	sys.Catch(func() { s = fn() })
	return s
}

// required is $name under set -u: a node.env without it ends the run where
// the shell version first expanded it.
func (p *provision) required(name string, line int) string {
	v, ok := p.Env.Lookup(name)
	if !ok {
		p.Warn("provision-apps.sh: line %d: %s: unbound variable", line, name)
		p.Exit(1)
	}
	return v
}

// dirname is dirname(1).
func dirname(p string) string {
	t := strings.TrimRight(p, "/")
	if t == "" {
		if p == "" {
			return "."
		}
		return "/"
	}
	i := strings.LastIndex(t, "/")
	if i < 0 {
		return "."
	}
	d := strings.TrimRight(t[:i], "/")
	if d == "" {
		return "/"
	}
	return d
}

// isMountPoint is [ "$(stat -c %m <volume>)" = <volume> ]: whether the
// volume is the root of a filesystem of its own. stat's complaint about a
// volume that is not there is printed as it was.
func (p *provision) isMountPoint(volume string) bool {
	if _, err := p.Files.Lstat(volume); err != nil {
		p.Warn("stat: cannot statx '%s': No such file or directory", volume)
		return false
	}
	return p.IsMountRoot(volume)
}

// holdsData is whether `find <volume> -mindepth 1 -maxdepth 1 ! -name
// lost+found -print -quit` finds anything.
func (p *provision) holdsData(volume string) bool {
	names, _ := p.Files.ReadDir(volume)
	for _, name := range names {
		if name != "lost+found" {
			return true
		}
	}
	return false
}

// piriNeedsInit is true on a node where some Piri has never finished `piri
// init`. Mirrors the first two conditions of the entrypoint's skip test, read
// from the host so this needs no container. A re-init triggered by a changed
// base config is not a first setup, and does not stream.
func (p *provision) piriNeedsInit() bool {
	for _, service := range p.piris {
		config := p.PiriDataDir(service) + "/piri-config.toml"
		if p.Files.IsFile(config) {
			if data, err := p.Files.Read(config); err == nil && bytes.Contains(data, []byte("proof_set")) {
				continue
			}
		}
		return true
	}
	return false
}

// syncWriter serialises the writes of the deploy and of the log drain, which
// share the terminal.
type syncWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (s syncWriter) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(b)
}

// runDeployStreamingPiriLog runs the deploy and prints the Piri container
// logs alongside it.
//
// `docker logs --since` by container name each pass, rather than one `docker
// logs -f`: the deploy runs `up -d --force-recreate <piri>`, which replaces
// the container, and a follower attached to the old container ID exits
// silently at that moment. A fresh call per pass resolves whatever container
// is current.
//
// The deploy gets no stdin: BaoGet runs `docker exec -i`, and a background
// process that reads the terminal takes SIGTTIN and stops.
func (p *provision) runDeployStreamingPiriLog() {
	var mu sync.Mutex
	stdout, stderr := syncWriter{&mu, p.Stdout}, syncWriter{&mu, p.Stderr}

	// The deploy leads a process group of its own, and an interrupt takes the
	// whole group down before this run stops. A deploy left running on its own
	// would carry on outside the deploy lock, which it inherited as
	// FILONE_DEPLOY_LOCK_HELD and which this process releases when it exits.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)

	stop := make(chan struct{})
	done := make(chan sys.Result, 1)
	go func() {
		done <- p.Exec(sys.Cmd{Argv: []string{p.Self, DeployCommand}, Stdout: stdout, Stderr: stderr, Stop: stop})
	}()

	since := p.Now().Unix()
	var result sys.Result
	interrupted := false
wait:
	for {
		select {
		case result = <-done:
			break wait
		case <-signals:
			interrupted = true
			stdout.Write([]byte("\n  interrupted; stopping the deploy\n"))
			close(stop)
			result = <-done
			break wait
		default:
		}
		// Read the clock before the log, then advance to it. A boundary line
		// printed twice is better than one lost between passes.
		next := p.Now().Unix()
		p.drainPiriLog(since, stdout)
		since = next
		p.Sleep(2 * time.Second)
	}
	signal.Stop(signals)
	if interrupted {
		p.Die("interrupted while deploying. Piri may be mid-restart; rerun this script.")
	}

	p.drainPiriLog(since, stdout)
	if !result.OK() {
		p.Die("deploy-apps.sh failed")
	}
}

// drainPiriLog prints each Piri's log since a time, each line prefixed with
// its service name.
//
// Guarded on the container existing: on a first provision the poll starts
// before compose has created it, and `docker logs` on a missing container is
// an error per pass.
//
// Best-effort past that guard. The deploy runs `up -d --force-recreate
// <piri>`, so the container can go away between the check and the read, and
// that one expected error must not abort provisioning while the deploy keeps
// running and keeps the deploy lock. The next pass reads whatever container
// is current.
func (p *provision) drainPiriLog(since int64, out io.Writer) {
	for _, service := range p.piris {
		if p.ContainerExists("filone-"+service) != 0 {
			continue
		}
		var buf bytes.Buffer
		w := &lockedBuffer{b: &buf}
		p.Exec(sys.Cmd{Argv: []string{"docker", "logs", "--since", strconv.FormatInt(since, 10), "filone-" + service},
			Stdout: w, Stderr: w})
		out.Write(prefixLines(buf.Bytes(), "  "+service+" | "))
	}
}

// lockedBuffer is one buffer for a command's stdout and stderr, as 2>&1 into
// a pipe gives.
type lockedBuffer struct {
	mu sync.Mutex
	b  *bytes.Buffer
}

func (l *lockedBuffer) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(b)
}

// prefixLines is sed "s/^/<prefix>/": every line prefixed, a last line
// without a newline kept without one.
func prefixLines(data []byte, prefix string) []byte {
	var out bytes.Buffer
	for len(data) > 0 {
		i := bytes.IndexByte(data, '\n')
		out.WriteString(prefix)
		if i < 0 {
			out.Write(data)
			break
		}
		out.Write(data[:i+1])
		data = data[i+1:]
	}
	return out.Bytes()
}

// check runs one acceptance check and says how it went.
func (p *provision) check(description string, fn func() bool) bool {
	if fn() {
		p.Say("  ok    %s", description)
		return true
	}
	p.Say("  FAIL  %s", description)
	return false
}

// checkCmd is check for a command, its output discarded.
func (p *provision) checkCmd(description string, argv ...string) bool {
	return p.check(description, func() bool { return p.Quiet(argv...) })
}

// sealRoundtrip restarts OpenBao and waits a minute for it to unseal. A
// restart that fails is not one: the wait then reads the OpenBao that is
// there.
func (p *provision) sealRoundtrip() bool {
	p.Quiet("docker", "restart", node.BaoContainer)
	for i := 0; i < 30; i++ {
		if p.BaoIsUnsealed() {
			return true
		}
		p.Sleep(2 * time.Second)
	}
	return false
}
