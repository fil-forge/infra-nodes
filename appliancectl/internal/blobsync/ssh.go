package blobsync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

// How long the connection and the SSH handshake may take together.
var connectLimit = 10 * time.Second

const (
	// A connection whose other end has not answered three of these in a row is
	// closed.
	aliveInterval = 15 * time.Second
	aliveMisses   = 3
)

// connect opens an SSH connection to the other machine as root. It offers this
// machine's blob-sync key alone, and takes only the host key that install wrote
// for that machine.
func connect(ctx context.Context, h *node.Host, peer node.Peer) (*ssh.Client, error) {
	key, err := os.ReadFile(h.Path(keyFile))
	if err != nil {
		return nil, err
	}
	signer, err := ssh.ParsePrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("could not read the key in %s: %w", h.Path(keyFile), err)
	}
	checkHostKey, err := knownhosts.New(h.Path(knownHostsFile))
	if err != nil {
		return nil, fmt.Errorf("could not read %s: %w", h.Path(knownHostsFile), err)
	}
	config := &ssh.ClientConfig{
		User:            "root",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: checkHostKey,
		// The known host key is an ed25519 one, and a server offers its other
		// kinds unless it is asked for this one.
		HostKeyAlgorithms: []string{ssh.KeyAlgoED25519},
	}
	address := net.JoinHostPort(peer.Address, "22")
	ctx, cancel := context.WithTimeout(ctx, connectLimit)
	defer cancel()
	conn, err := h.Dial(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	if limit, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(limit)
	}
	sshConn, channels, requests, err := ssh.NewClientConn(conn, address, config)
	if err != nil {
		conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	client := ssh.NewClient(sshConn, channels, requests)
	go keepAlive(client, aliveInterval)
	return client, nil
}

// keepAlive asks the other end for a sign of life at every interval, and closes
// a connection that gave none for three of them. It ends with the connection.
func keepAlive(client *ssh.Client, interval time.Duration) {
	for {
		answered := make(chan error, 1)
		go func() {
			_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
			answered <- err
		}()
		select {
		case err := <-answered:
			if err != nil {
				return
			}
		case <-time.After(aliveMisses * interval):
			client.Close()
			return
		}
		time.Sleep(interval)
	}
}

// ask runs a command on the other machine, which is whatever its forced command
// makes of it, and returns what that printed.
func ask(client *ssh.Client, command string) (string, error) {
	session, err := client.NewSession()
	if err != nil {
		return "", err
	}
	defer session.Close()
	var stderr bytes.Buffer
	session.Stderr = &stderr
	out, err := session.Output(command)
	if err != nil {
		return "", errors.New(strings.TrimSpace(string(out) + stderr.String() + " " + err.Error()))
	}
	return string(out), nil
}
