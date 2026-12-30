package blobsync

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

const (
	claimService = "filone-claim.service"

	// ReserveBytes is what a pass leaves free on the data directory's disk, which the control
	// volume may share: OpenBao and Postgres stop working on a full one.
	ReserveBytes = 50 << 30
	// How often a pass looks. The reserve is far more than a link writes in
	// this time.
	reserveCheck = 5 * time.Second
)

var (
	transferredPattern = regexp.MustCompile(`(?m)^Total transferred file size: ([0-9]+) bytes`)
	piriDirPattern     = regexp.MustCompile(`^piri(-[0-9]+)?$`)
)

// exitHeld is the exit code a pass reports while the sync is held.
const exitHeld = -2

// pulledStamp is rewritten by every pull that succeeds, on the control volume.
func pulledStamp(h *node.Host) string { return filepath.Join(h.ControlDir, "blob-sync-pulled") }

func promFile(h *node.Host) string {
	return filepath.Join(h.ControlDir, "state", "metrics", "piri_blob_sync.prom")
}

// forget removes this machine's report: it is not the one that pulls.
func forget(h *node.Host) error {
	if err := os.Remove(promFile(h)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// RunsApps reports whether this machine runs the apps or is about to: it holds
// the role, its apps gate is open, or its claim is starting or stopping them. It
// is not known when systemd gives no answer about the claim.
func RunsApps(h *node.Host) (runs, known bool, err error) {
	active, err := h.IsActive()
	if err != nil || active || node.IsOpen(h.AppsGate()) {
		return true, true, err
	}
	// The target is inactive while the claim takes the role, and already
	// inactive again while the claim's release is still stopping the apps.
	state := h.Systemd.ActiveState(claimService)
	return state != "inactive" && state != "failed", state != "", nil
}

// findRunningPiri names a Piri container that runs, or "" when none does.
func findRunningPiri(h *node.Host) (string, error) {
	containers, err := h.Docker.ListRunning()
	if err != nil {
		return "", fmt.Errorf("could not list the running containers: %w", err)
	}
	for _, name := range containers {
		if piriDirPattern.MatchString(strings.TrimPrefix(name, "filone-")) {
			return name, nil
		}
	}
	return "", nil
}

// Pull is one pass: it makes this machine's copy of every Piri's blob stores
// what the other machine's are, and reports how fresh the copy is. The timer
// runs it on both machines, and it acts only on the one that does not run the
// apps. It starts no container and opens no gate.
func Pull(h *node.Host) error {
	if err := h.Init(); err != nil {
		return err
	}
	peer, reason, err := partner(h)
	if err != nil {
		return err
	}
	if reason != "" {
		return forget(h)
	}
	// Held to the end of the pass.
	lock, err := takeLock(h)
	if err != nil {
		return err
	}
	if lock == nil {
		return fmt.Errorf("another pass, or a claim of the active role, holds %s", h.Path(lockFile))
	}
	defer lock.Close()
	runs, known, err := RunsApps(h)
	if err != nil {
		return err
	}
	if runs && known {
		return forget(h)
	}

	p := pass{h: h, lock: lock, start: h.Now(), exit: -1}
	if known {
		err = p.run(peer)
	} else {
		err = fmt.Errorf("the pass copied and deleted nothing: systemd gave no answer about %[1]s, so this machine may be about to run the apps. 'systemctl status %[1]s' says whether it answers now", claimService)
	}
	if p.idle {
		return forget(h)
	}
	if reportErr := p.report(); err == nil {
		err = reportErr
	}
	return err
}

type pass struct {
	h        *node.Host
	lock     *os.File
	start    time.Time
	exit     int // rsync's, -1 when the pass copied nothing, or exitHeld
	received int64
	// idle is a pass with nothing to pull: this machine's blobs are the node's.
	idle bool
}

// peerState asks the other machine what it is, through its serve command.
func peerState(h *node.Host, peer node.Peer) (string, error) {
	fail := func(detail any) (string, error) {
		return "", fmt.Errorf("could not ask machine %s whether it holds the active role: %v", peer.Letter, detail)
	}
	client, err := connect(context.Background(), h, peer)
	if err != nil {
		return fail(err)
	}
	defer client.Close()
	answer, err := ask(client, "state")
	if err != nil {
		return fail(err)
	}
	state := strings.TrimSpace(answer)
	if !slices.Contains([]string{stateActive, stateRanLast, stateCopy}, state) {
		return fail(state)
	}
	return state, nil
}

func (p *pass) run(peer node.Peer) error {
	h := p.h
	if held := DescribeHold(h); held != "" {
		p.exit = exitHeld
		return fmt.Errorf("the pass copied and deleted nothing: %s", held)
	}
	if piri, err := findRunningPiri(h); err != nil {
		return err
	} else if piri != "" {
		return fmt.Errorf("%s is running on a machine without the active role; a pass would delete blobs under it", piri)
	}
	data := h.DataDir()
	if !h.IsMounted(data) {
		return fmt.Errorf("the data directory %s is not mounted; a pass would fill the root disk", data)
	}
	key, known := h.Path(keyFile), h.Path(knownHostsFile)
	if !exists(key) {
		return fmt.Errorf("this machine has no key to pull with; 'appliancectl blob-sync keygen' makes one")
	}
	if !exists(known) {
		return fmt.Errorf("this machine does not know machine %[1]s's SSH host key; reconcile installs it once machine %[1]s has committed it", peer.Letter)
	}
	ssh := []string{"-F", "/dev/null", "-i", key,
		"-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=yes", "-o", "UserKnownHostsFile=" + known, "-o", "GlobalKnownHostsFile=/dev/null",
		"-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=3"}

	// A machine that gave up the role holds the node's blobs until the other
	// machine takes it. It becomes a copy only then, and by this pass.
	ran, err := RanAppsLast(h)
	if err != nil {
		return err
	}
	if ran {
		switch state, err := peerState(h, peer); {
		case err != nil:
			return err
		case state == stateCopy:
			p.idle = true
			return nil
		case state == stateRanLast:
			return fmt.Errorf(`both machines say they ran the apps last, so neither pulls: one of them holds blobs that are nowhere else.
       %s says how to settle it`, runbook)
		}
	}

	dirs, err := h.PiriDataDirs()
	if err != nil {
		return err
	}
	// The other machine keeps its data elsewhere, so the stores are named from
	// the data directory, which is where its serve command starts.
	var sources []string
	from := "root@" + peer.Address
	for _, dir := range dirs {
		name, inside := strings.CutPrefix(dir, data+"/")
		if !inside || !piriDirPattern.MatchString(name) {
			return fmt.Errorf("a Piri keeps its data in %s, outside this machine's data directory %s or not named for a Piri", dir, data)
		}
		sources = append(sources, from+":"+name+"/pdp/datastore/", ":"+name+"/ipni/")
		from = ""
	}

	// Not on a machine that ran the apps: its stores have been whole, and it
	// serves them again if it takes the role back before a pass succeeds.
	if !ran && !exists(pulledStamp(h)) {
		if err := node.WriteDurably(seedingMarker(h), "", 0o644, nil); err != nil {
			return err
		}
	}
	// A first copy takes hours and a pass that a claim stops never reports, so
	// a copy that is seeding says so before its transfer starts.
	if isSeeding(h) {
		if err := node.WriteDurably(promFile(h), gauge("piri_blob_sync_seeding", seedingHelp, 1), 0o644, nil); err != nil {
			return err
		}
	}

	// -R keeps each store at its path under the data directory. --whole-file:
	// a blob never changes, so there is no delta to look for. --delete-before,
	// so that the space a deleted blob held is there for the new ones. .temp is
	// where flatfs writes a blob before it renames it into place.
	//
	// rsync holds the lock too, so that it lasts as long as rsync does, whatever
	// becomes of this process.
	rsync := func(ctx context.Context, mode ...string) node.Result {
		args := append([]string{"-rtR", "--whole-file", "--delete-before"}, mode...)
		args = append(args, "--exclude=.temp/", "--timeout="+timeout,
			"--stats", "--no-human-readable", "-e", "ssh "+strings.Join(ssh, " "))
		args = append(append(args, sources...), data+"/")
		r := h.Exec(node.Command{Name: "rsync", Args: args, Env: []string{"LC_ALL=C"},
			ExtraFiles: []*os.File{p.lock}, Context: ctx})
		p.exit = r.Code
		return r
	}
	// 24: files that were listed had gone when rsync came to send them. Piri
	// writes a blob under a staged name and renames it once it is whole, and
	// deletes blobs, so a store that takes writes gives this on most passes. A
	// blob renamed into place during a pass arrives with the next one.
	failed := func(r node.Result) error {
		if r.Code == 0 || r.Code == 24 {
			return nil
		}
		fmt.Fprint(h.Err, r.Stderr)
		return fmt.Errorf("rsync ended with status %d, so the copy is not known to be complete", r.Code)
	}

	free, err := h.FreeBytes(data)
	if err != nil {
		return err
	}
	if free < ReserveBytes {
		// --existing and --ignore-existing together copy nothing, so this only
		// deletes what the other machine no longer has, which may make room.
		if err := failed(rsync(context.Background(), "--existing", "--ignore-existing")); err != nil {
			return err
		}
		p.exit = -1
		if free, err = h.FreeBytes(data); err != nil {
			return err
		}
	}
	if free < ReserveBytes {
		return fmt.Errorf("the data directory %s has %d GiB free, under the reserve of %d GiB, so no blob is copied until there is room",
			data, free>>30, ReserveBytes>>30)
	}

	// The pass is stopped once the disk falls under the reserve, or can no
	// longer be measured.
	ctx, stop := context.WithCancel(context.Background())
	var stopped error
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		for {
			if free, err := h.FreeBytes(data); err != nil {
				stopped = fmt.Errorf("the free space of the data directory %s could not be measured: %w", data, err)
			} else if free < ReserveBytes {
				stopped = fmt.Errorf("the data directory %s fell under its reserve of %d GiB free", data, ReserveBytes>>30)
			}
			if stopped != nil {
				stop()
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(reserveCheck):
			}
		}
	}()
	r := rsync(ctx)
	stop()
	<-watched
	if match := transferredPattern.FindStringSubmatch(r.Stdout); match != nil {
		p.received, _ = strconv.ParseInt(match[1], 10, 64)
	}
	if stopped != nil {
		return fmt.Errorf("stopped the pass: %w", stopped)
	}
	if err := failed(r); err != nil {
		return err
	}
	// The copy holds every blob the other machine had when the pass started.
	stamp := p.start.UTC().Format(time.RFC3339) + "\n"
	if err := node.WriteDurably(pulledStamp(h), stamp, 0o644, nil); err != nil {
		return err
	}
	// Last: a machine that still has its claim record asks its peer before it
	// pulls again, so a crash before this line costs nothing.
	for _, path := range []string{seedingMarker(h), h.ClaimRecord()} {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

const seedingHelp = "1 while this machine's copy of the Piri blobs has never been complete, or is being built again."

// isSeeding reports whether this machine's copy has never been complete: no pass
// has succeeded, or the copy is marked as being built again.
func isSeeding(h *node.Host) bool { return !exists(pulledStamp(h)) || exists(seedingMarker(h)) }

// ReadCopy reads how complete this machine's copy is: the time it is complete up
// to, which is zero when no pass left one that can be read, and whether it is
// seeding.
func ReadCopy(h *node.Host) (until time.Time, seeding bool) {
	content, _ := os.ReadFile(pulledStamp(h))
	until, _ = time.Parse(time.RFC3339, strings.TrimSpace(string(content)))
	return until, isSeeding(h)
}

func gauge(name, help string, value int64) string {
	return fmt.Sprintf("# HELP %[1]s %[2]s\n# TYPE %[1]s gauge\n%[1]s %[3]d\n", name, help, value)
}

// report writes the pass for Alloy's textfile collector. Alloy adds the node and
// machine labels.
func (p *pass) report() error {
	end := p.h.Now()
	var b strings.Builder
	seeding := int64(0)
	if until, partial := ReadCopy(p.h); partial {
		seeding = 1
	} else if !until.IsZero() {
		b.WriteString(gauge("piri_blob_sync_complete_until_timestamp_seconds",
			"Unix time this machine's copy of the Piri blobs is complete up to: the start of its last pass that succeeded.", until.Unix()))
	}
	b.WriteString(gauge("piri_blob_sync_seeding", seedingHelp, seeding))
	b.WriteString(gauge("piri_blob_sync_last_pass_timestamp_seconds", "Unix time the last pass ended.", end.Unix()))
	b.WriteString(gauge("piri_blob_sync_last_pass_exit_code", "rsync's exit status in the last pass, -1 when the pass copied nothing, or -2 when the sync is held.", int64(p.exit)))
	b.WriteString(gauge("piri_blob_sync_pass_duration_seconds", "How long the last pass took.", int64(end.Sub(p.start).Seconds())))
	b.WriteString(gauge("piri_blob_sync_pass_received_bytes", "Bytes of the files the last pass copied.", p.received))
	return node.WriteDurably(promFile(p.h), b.String(), 0o644, nil)
}
