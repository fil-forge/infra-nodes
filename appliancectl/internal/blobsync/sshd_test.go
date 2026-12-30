package blobsync

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/pem"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// forcedCommand is what a machine's sshd runs for the other machine's key,
// whatever that machine asked for: it gets the request as sshd would put it in
// SSH_ORIGINAL_COMMAND, and returns the exit status.
type forcedCommand func(original string, stdin io.Reader, stdout, stderr io.Writer) int

// newKey makes an ed25519 key pair as ssh-keygen would.
func newKey(t *testing.T) (private []byte, signer ssh.Signer) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(key, "")
	if err != nil {
		t.Fatal(err)
	}
	signer, err = ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(block), signer
}

// rsaHostKey is a host key of another kind than the one a machine commits. A
// stock sshd has one and offers it first.
var rsaHostKey = sync.OnceValue(func() ssh.Signer {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		panic(err)
	}
	return signer
})

// startSSHD starts an SSH server on loopback that admits one key as root and
// runs one forced command. It returns the server's address.
func startSSHD(t *testing.T, hostKey ssh.Signer, admitted ssh.PublicKey, run forcedCommand) string {
	t.Helper()
	config := &ssh.ServerConfig{
		PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if conn.User() != "root" || string(key.Marshal()) != string(admitted.Marshal()) {
				return nil, io.ErrClosedPipe
			}
			return nil, nil
		},
	}
	config.AddHostKey(rsaHostKey())
	config.AddHostKey(hostKey)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serveSSH(conn, config, run)
		}
	}()
	return listener.Addr().String()
}

func serveSSH(conn net.Conn, config *ssh.ServerConfig, run forcedCommand) {
	defer conn.Close()
	_, channels, requests, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(requests)
	for offered := range channels {
		if offered.ChannelType() != "session" {
			_ = offered.Reject(ssh.UnknownChannelType, "sessions only")
			continue
		}
		channel, requests, err := offered.Accept()
		if err != nil {
			return
		}
		go func() {
			for request := range requests {
				if request.Type != "exec" {
					_ = request.Reply(false, nil)
					continue
				}
				var asked struct{ Command string }
				_ = ssh.Unmarshal(request.Payload, &asked)
				_ = request.Reply(true, nil)
				go func() {
					status := run(asked.Command, channel, channel, channel.Stderr())
					_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(status)}))
					channel.Close()
				}()
			}
		}()
	}
}

func TestPullAsksNothingOfAPeerWhoseHostKeyIsNotTheOneInstalled(t *testing.T) {
	m := gaveUpTheRole(t)
	m.peerState = "active"
	asked := false
	m.peerServe = func(string, io.Reader, io.Writer, io.Writer) int { asked = true; return 0 }
	_, another := newKey(t)
	m.write(knownHosts, "192.0.2.10 "+string(ssh.MarshalAuthorizedKey(another.PublicKey())))
	m.refuses(m.run(Pull), "could not ask machine a whether it holds the active role: ssh: handshake failed: knownhosts: key mismatch")
	m.made()
	if asked {
		t.Error("ran a command on a machine it does not know")
	}
}

func TestPullIsRefusedByAPeerThatDoesNotTrustItsKey(t *testing.T) {
	m := gaveUpTheRole(t)
	m.peerState = "active"
	// A key the peer has not installed.
	key, _ := newKey(t)
	m.write("etc/fil-one/blob-sync-key", string(key))
	m.refuses(m.run(Pull), "could not ask machine a whether it holds the active role: ssh: handshake failed: ssh: unable to authenticate")
	m.made()
}

func TestPullSaysWhenItsKeyCannotBeRead(t *testing.T) {
	m := gaveUpTheRole(t)
	m.peerState = "active"
	// Not a private key.
	m.write("etc/fil-one/blob-sync-key", "any text\n")
	m.refuses(m.run(Pull), "could not read the key in "+m.path("etc/fil-one/blob-sync-key"))
	m.made()
}

func TestKeepAliveClosesAConnectionWhoseOtherEndStoppedAnswering(t *testing.T) {
	_, hostKey := newKey(t)
	config := &ssh.ServerConfig{NoClientAuth: true}
	config.AddHostKey(hostKey)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		// The handshake, and then no answer to anything.
		_, _, _, _ = ssh.NewServerConn(conn, config)
	}()
	client, err := ssh.Dial("tcp", listener.Addr().String(),
		&ssh.ClientConfig{User: "root", HostKeyCallback: ssh.InsecureIgnoreHostKey()})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	closed := make(chan struct{})
	go func() { _ = client.Wait(); close(closed) }()
	go keepAlive(client, 10*time.Millisecond)
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Error("left the connection open")
	}
}

func TestConnectGivesUpOnAPeerThatAcceptsAndSaysNothing(t *testing.T) {
	before := connectLimit
	connectLimit = 200 * time.Millisecond
	defer func() { connectLimit = before }()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	m := gaveUpTheRole(t)
	m.host.Dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", listener.Addr().String())
	}
	done := make(chan error, 1)
	go func() { done <- m.run(Pull) }()
	select {
	case err := <-done:
		m.refuses(err, "could not ask machine a whether it holds the active role: ssh: handshake failed")
	case <-time.After(5 * time.Second):
		t.Error("still waiting for the handshake")
	}
}
