package blobsync

import (
	"crypto/ed25519"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

const (
	// This machine's key, which never leaves it. Its public half is committed as
	// machines/<letter>/blob-sync.pub.
	keyFile = "/etc/fil-one/blob-sync-key"
	// The peer's SSH host key, from machines/<letter>/ssh_host_ed25519_key.pub:
	// the only one a pull accepts.
	knownHostsFile = "/etc/fil-one/blob-sync-known-hosts"
	// sshd reads authorized_keys2 next to authorized_keys by default. Install
	// owns this file whole, so it never opens the one operators' keys are in.
	authorizedFile = "/root/.ssh/authorized_keys2"
	hostKeyFile    = "/etc/ssh/ssh_host_ed25519_key.pub"

	header       = "# Written by appliancectl blob-sync install. Edits are overwritten.\n"
	serveCommand = "/usr/local/bin/appliancectl blob-sync serve"
)

var publicKeyPattern = regexp.MustCompile(`^(ssh-ed25519 [A-Za-z0-9+/=]+)( [^\n]*)?\n?$`)

// publicKey reads a file that holds one ed25519 public key and returns it
// without its comment. Anything else in the file is refused: a committed file
// goes into authorized_keys2, where options in front of a key are obeyed.
func publicKey(path string) (string, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	match := publicKeyPattern.FindStringSubmatch(string(content))
	if match == nil {
		return "", fmt.Errorf("%s does not hold one line with an ssh-ed25519 public key", path)
	}
	return match[1], nil
}

func committed(h *node.Host, letter, name string) string {
	return filepath.Join(h.NodeDir, "machines", letter, name)
}

// makeKey writes an ed25519 key and its public half in the files ssh-keygen
// would. It has no passphrase, because a timer uses it.
func makeKey(path, comment string) error {
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		return err
	}
	block, err := ssh.MarshalPrivateKey(private, comment)
	if err != nil {
		return err
	}
	sshPublic, err := ssh.NewPublicKey(public)
	if err != nil {
		return err
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPublic))) + " " + comment + "\n"
	// The private key last: Keygen keeps one that exists, and prints its public
	// half.
	if err := node.WriteDurably(path+".pub", line, 0o644, nil); err != nil {
		return err
	}
	return node.WriteDurably(path, string(pem.EncodeToMemory(block)), 0o400, nil)
}

// Keygen makes this machine's key, unless it has one, and prints what to
// commit so that the node's other machine trusts it.
func Keygen(h *node.Host) error {
	if err := h.Init(); err != nil {
		return err
	}
	if peers, err := h.Peers(); err != nil {
		return err
	} else if len(peers) == 0 {
		return fmt.Errorf("this node has no other machine to sync blobs with")
	}
	hostKey, err := publicKey(h.Path(hostKeyFile))
	if err != nil {
		return fmt.Errorf("could not read this machine's SSH host key: %w", err)
	}
	key := h.Path(keyFile)
	if !exists(key) {
		if err := makeKey(key, "filone-blob-sync-"+h.Machine); err != nil {
			return fmt.Errorf("could not write %s: %w", key, err)
		}
	}
	own, err := publicKey(key + ".pub")
	if err != nil {
		return err
	}
	dir := filepath.Join("nodes", h.Node, "machines", h.Machine)
	h.Printf("Commit these two files, one line each. The other machine trusts this one from its next reconcile pass:\n")
	h.Printf("%s\n%s", filepath.Join(dir, "blob-sync.pub"), own)
	h.Printf("%s\n%s", filepath.Join(dir, "ssh_host_ed25519_key.pub"), hostKey)
	return nil
}

// Install trusts the keys the node's other machine committed: its key may run
// the serve command here, from its address alone, and its host key is the only
// one a pull from here accepts. Where blobs are not synced, or the other
// machine has committed nothing, it removes that trust. Reconcile runs it on
// every pass.
func Install(h *node.Host) error {
	if err := h.Init(); err != nil {
		return err
	}
	peer, reason, err := partner(h)
	if err != nil {
		return err
	}
	if reason == "" {
		for _, name := range []string{"blob-sync.pub", "ssh_host_ed25519_key.pub"} {
			if !exists(committed(h, peer.Letter, name)) {
				reason = fmt.Sprintf("machine %s has committed no %s; 'appliancectl blob-sync keygen' on it prints one", peer.Letter, name)
				break
			}
		}
	}
	if reason != "" {
		h.Printf("  no blob sync: %s", reason)
		return distrust(h)
	}
	// A machine that took the role before claims were recorded.
	if active, err := h.IsActive(); err != nil {
		return err
	} else if active {
		if claimed, err := claimedSincePull(h); err != nil {
			return err
		} else if !claimed {
			if err := h.RecordClaim(); err != nil {
				return err
			}
		}
	}

	key, err := publicKey(committed(h, peer.Letter, "blob-sync.pub"))
	if err == nil && net.ParseIP(peer.Address) == nil {
		err = fmt.Errorf("machine %s's OPENBAO_ADDRESS, %q, is not an IP address", peer.Letter, peer.Address)
	}
	var hostKey string
	if err == nil {
		hostKey, err = publicKey(committed(h, peer.Letter, "ssh_host_ed25519_key.pub"))
	}
	if err != nil {
		// What was trusted before may be what a commit meant to replace.
		_ = distrust(h)
		return err
	}
	// restrict: no terminal, no forwarding, nothing but the command.
	line := fmt.Sprintf(`restrict,from="%s",command="%s" %s filone-blob-sync-%s`+"\n",
		peer.Address, serveCommand, key, peer.Letter)
	if err := writeAuthorized(h, header+line); err != nil {
		return err
	}
	if err := replace(h.Path(knownHostsFile), peer.Address+" "+hostKey+"\n", 0o644); err != nil {
		return err
	}

	if r := h.Exec(node.Command{Name: "sshd", Args: []string{"-T"}}); r.OK() && !readsAuthorizedFile(r.Stdout) {
		fmt.Fprintf(h.Err, "WARNING: sshd does not read .ssh/authorized_keys2 (AuthorizedKeysFile in its configuration), so it refuses machine %s's pulls.\n", peer.Letter)
	}
	if !exists(h.Path(keyFile)) {
		h.Printf("  'appliancectl blob-sync keygen' makes this machine's key, which machine %s has to trust before this one can pull", peer.Letter)
		return nil
	}
	// On both machines: a pass does nothing on the one that runs the apps, so a
	// change of role needs no change here. Enabled is not enough: its start can
	// have failed, or someone stopped it.
	if !h.Systemd.IsEnabled(timer) || !h.Systemd.IsActive(timer) {
		if err := h.Systemd.EnableNow(timer); err != nil {
			return fmt.Errorf("could not enable %s: %w", timer, err)
		}
		h.Printf("  %s enabled", timer)
	}
	return nil
}

func readsAuthorizedFile(sshdConfig string) bool {
	for _, line := range strings.Split(sshdConfig, "\n") {
		if files, ok := strings.CutPrefix(line, "authorizedkeysfile "); ok {
			return strings.Contains(files, ".ssh/authorized_keys2")
		}
	}
	return false
}

// replace writes a file unless it already holds the content.
func replace(path, content string, mode os.FileMode) error {
	if existing, err := os.ReadFile(path); err == nil && string(existing) == content {
		return nil
	}
	return node.WriteDurably(path, content, mode, nil)
}

func writeAuthorized(h *node.Host, content string) error {
	path := h.Path(authorizedFile)
	existing, err := os.ReadFile(path)
	if err == nil && !strings.HasPrefix(string(existing), header) {
		return fmt.Errorf(`%s was not written by appliancectl blob-sync install, which owns that file.
       Move its keys to authorized_keys and delete it.`, path)
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return replace(path, content, 0o600)
}

// distrust removes what Install wrote and stops the passes. An authorized_keys2
// it did not write stays.
func distrust(h *node.Host) error {
	path := h.Path(authorizedFile)
	if existing, err := os.ReadFile(path); err == nil && strings.HasPrefix(string(existing), header) {
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	if err := os.Remove(h.Path(knownHostsFile)); err != nil && !os.IsNotExist(err) {
		return err
	}
	if h.Systemd.IsEnabled(timer) {
		if err := h.Systemd.DisableNow(timer); err != nil {
			return fmt.Errorf("could not disable %s: %w", timer, err)
		}
		h.Printf("  %s disabled", timer)
	}
	return forget(h)
}
