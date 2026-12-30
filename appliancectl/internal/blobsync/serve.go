package blobsync

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

// A Piri's two flatfs stores under the data directory: its blobs and its IPNI
// adverts. Nothing else in a Piri's directory is served: its config and
// keystore hold secrets, and its allow-new-proof-set marker would let the other
// machine's Piri create a proof set.
var storePattern = regexp.MustCompile(`^piri(-[0-9]+)?/(pdp/datastore|ipni)/$`)

// Seconds of silence after which rsync gives up, on both machines.
const timeout = "120"

// The short options a pull's rsync sends, and the capabilities it lists after
// "e.".
var flagsPattern = regexp.MustCompile(`^-[WtrR]+e\.[A-Za-z]+$`)

var errNotAPull = errors.New("this key only answers a blob-sync pull")

// requestedStores are the stores a pull asked to read, from the command line
// its rsync sent. The line has to be a pull's word for word up to the paths: an
// option such as --files-from would have rsync read any file under the data
// directory.
func requestedStores(command string) ([]string, error) {
	fields := strings.Fields(command)
	if len(fields) < 7 || !slices.Equal(fields[:3], []string{"rsync", "--server", "--sender"}) ||
		!flagsPattern.MatchString(fields[3]) || !slices.Equal(fields[4:6], []string{"--timeout=" + timeout, "."}) {
		return nil, errNotAPull
	}
	stores := fields[6:]
	for _, store := range stores {
		if !storePattern.MatchString(store) {
			return nil, fmt.Errorf("%s is not a blob store of a Piri; %w", store, errNotAPull)
		}
	}
	return stores, nil
}

// What a machine is to its peer: the one that runs the apps, the one that ran
// them last and gave up the role, or a copy of the other.
const (
	stateActive  = "active"
	stateRanLast = "ran-last"
	stateCopy    = "copy"
)

// tellState answers a peer that gave up the role and asks whether this machine
// has taken it.
func tellState(h *node.Host) error {
	_, reason, err := partner(h)
	if err != nil {
		return err
	}
	if reason != "" {
		return errors.New("refusing to serve blobs: " + reason)
	}
	state := stateCopy
	if active, err := h.IsActive(); err != nil {
		return err
	} else if active {
		state = stateActive
	} else if ran, err := RanAppsLast(h); err != nil {
		return err
	} else if ran {
		state = stateRanLast
	}
	h.Printf("%s", state)
	return nil
}

// Serve is what sshd runs for the other machine's key, whatever command that
// machine sent: it hands rsync the stores it asked for, read-only. It answers
// only on the machine that ran the apps last, so blobs never flow from a copy.
//
// Asked for "state" instead, it says what this machine is. Otherwise nothing
// but rsync may write to stdout, which carries its protocol.
func Serve(h *node.Host) error {
	if err := h.Init(); err != nil {
		return err
	}
	command := os.Getenv("SSH_ORIGINAL_COMMAND")
	if command == "state" {
		return tellState(h)
	}
	stores, err := requestedStores(command)
	if err != nil {
		return err
	}
	_, reason, err := partner(h)
	if err != nil {
		return err
	}
	if reason != "" {
		return errors.New("refusing to serve blobs: " + reason)
	}
	if held := DescribeHold(h); held != "" {
		return errors.New("refusing to serve blobs: " + held)
	}
	ran, err := RanAppsLast(h)
	if err != nil {
		return err
	}
	if !ran {
		return errors.New("refusing to serve blobs: this machine did not run the apps last, so its blobs are a copy")
	}
	// The apps write until the claim's release has stopped them, so a pass
	// taken now would pass for the last one before a switchover. No answer
	// from systemd leaves that open.
	switch h.Systemd.ActiveState(claimService) {
	case "deactivating":
		return errors.New("refusing to serve blobs: this machine is giving up the active role and its apps are still stopping")
	case "":
		return errors.New("refusing to serve blobs: systemd does not say whether its apps have stopped")
	}
	// A release that failed leaves the claim failed, and can leave a Piri running.
	if active, err := h.IsActive(); err != nil {
		return err
	} else if !active {
		if piri, err := findRunningPiri(h); err != nil {
			return fmt.Errorf("refusing to serve blobs: %w", err)
		} else if piri != "" {
			return fmt.Errorf("refusing to serve blobs: %[1]s is running on a machine without the active role, so its blobs may still change; 'docker stop %[1]s' stops it", piri)
		}
	}
	if exists(seedingMarker(h)) {
		return fmt.Errorf("refusing to serve blobs: this machine never finished its first copy of them. %s says what to do", runbook)
	}
	data := h.DataDir()
	if !h.IsMounted(data) {
		return fmt.Errorf("refusing to serve blobs: the data directory %s is not mounted", data)
	}
	for _, store := range stores {
		// flatfs writes SHARDING when it first opens a store. A directory without
		// one is empty because its store is gone, and a mirror of it would empty
		// the copy.
		if info, err := os.Stat(filepath.Join(data, store, "SHARDING")); err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("refusing to serve blobs: %s holds no SHARDING file, so Piri has not opened it as a store", strings.TrimSuffix(store, "/"))
		}
	}
	// rrsync allows only the options a read needs and keeps every path inside
	// the directory.
	r := h.Exec(node.Command{Name: "rrsync", Args: []string{"-ro", data},
		Env: []string{"SSH_ORIGINAL_COMMAND=" + command}, Stdin: h.In, Stream: true})
	if !r.OK() {
		return RsyncStatus(r.Code)
	}
	return nil
}

// RsyncStatus is the exit status rrsync ended with, when that was not 0. The
// process has to end with it too: the rsync that pulls takes the status of the
// command it ran here for the sender's. With any other, a pass that met files
// gone before they were sent, which Piri's staged blobs always are on a store
// that takes writes, reads as a pass that failed.
type RsyncStatus int

func (s RsyncStatus) Error() string { return fmt.Sprintf("rrsync ended with status %d", int(s)) }
