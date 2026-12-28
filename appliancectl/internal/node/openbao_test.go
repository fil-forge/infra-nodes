package node

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/testcert"
)

const (
	standby     = `{"is_self":false}`
	leading     = `{"is_self":true}`
	nonVoter    = `{"data":{"config":{"servers":[{"node_id":"node-b","voter":false}]}}}`
	voter       = `{"data":{"config":{"servers":[{"node_id":"node-b","voter":true}]}}}`
	peerAddress = "192.0.2.20" // a documentation address (RFC 5737)
)

// Every test runs with a proxy in the environment, set before the first request
// because net/http reads it once. newTestHost fails a test that connects to it.
func TestMain(m *testing.M) {
	for _, name := range []string{"HTTPS_PROXY", "https_proxy"} {
		os.Setenv(name, "http://192.0.2.99:3128")
	}
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		os.Unsetenv(name)
	}
	os.Exit(m.Run())
}

func TestPeerIsAskedDirectlyWithAProxyInTheEnvironment(t *testing.T) {
	h, peer := newPeer(t, answer(map[string]string{"/v1/sys/leader": leading}))
	if !h.PeerLeads(peer) {
		t.Error("did not reach the peer")
	}
}

// newTestHost is machine a. Its connections of a network, "unix" or "tcp", reach
// the listener given for it.
func newTestHost(t *testing.T, listeners map[string]net.Listener) (*Host, Peer) {
	t.Helper()
	t.Setenv("BAO_CLIENT_TIMEOUT", "")
	h := New()
	h.Root, h.BaoToken, h.Machine = t.TempDir(), "", "a"
	h.NodeDir = filepath.Join(h.Root, "node")
	want := map[string]string{"unix": h.Root + "/run/fil-one/bao/api.sock", "tcp": peerAddress + ":8210"}
	h.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		listener := listeners[network]
		if listener == nil {
			return nil, errors.New("connection refused")
		}
		if address != want[network] {
			t.Errorf("connected to %s, not %s", address, want[network])
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", listener.Addr().String())
	}
	write(t, h.tokenFile(), "host-token\n")
	write(t, filepath.Join(h.NodeDir, "machines/b/machine.env"), "OPENBAO_NODE_ID=node-b\n")
	return h, Peer{Letter: "b", Address: peerAddress}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func newCertificate(t *testing.T) (tls.Certificate, string) {
	t.Helper()
	certificate, committed, err := testcert.New(peerAddress)
	if err != nil {
		t.Fatal(err)
	}
	return certificate, committed
}

// newPeer is a host whose peer b answers with the certificate it committed.
func newPeer(t *testing.T, handler http.HandlerFunc) (*Host, Peer) {
	t.Helper()
	certificate, committed := newCertificate(t)
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}}
	server.StartTLS()
	t.Cleanup(server.Close)
	t.Cleanup(server.CloseClientConnections) // first, or Close waits for a silent one
	h, peer := newTestHost(t, map[string]net.Listener{"tcp": server.Listener})
	write(t, h.PeerPin("b"), committed)
	return h, peer
}

// answer serves a body for each path, and 404 for any other.
func answer(bodies map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, known := bodies[r.URL.Path]
		if !known {
			w.WriteHeader(http.StatusNotFound)
		}
		fmt.Fprint(w, body)
	}
}

func newBao(t *testing.T, handler http.HandlerFunc) *Host {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	t.Cleanup(server.CloseClientConnections) // first, or Close waits for a silent one
	h, _ := newTestHost(t, map[string]net.Listener{"unix": server.Listener})
	return h
}

// newSilentListener accepts connections and never answers.
func newSilentListener(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	return listener
}

func TestPeerIsTrustedOnTheCertificateItCommitted(t *testing.T) {
	h, peer := newPeer(t, answer(map[string]string{"/v1/sys/leader": leading}))
	if !h.PeerLeads(peer) || h.PeerState(peer) != PeerPromoted {
		t.Error("refused the committed certificate")
	}
}

func TestPeerIsRefusedOnAnotherCertificate(t *testing.T) {
	h, peer := newPeer(t, answer(map[string]string{"/v1/sys/leader": leading}))
	_, another := newCertificate(t)
	write(t, h.PeerPin("b"), another)
	if h.PeerLeads(peer) || h.PeerState(peer) != PeerUnknown {
		t.Error("took an answer from a server without the committed certificate")
	}
}

func TestPeerIsNotTrustedOnTheSystemsCertificates(t *testing.T) {
	h, peer := newTestHost(t, nil)
	_, committed := newCertificate(t)
	write(t, h.PeerPin("b"), committed)
	client, err := h.peerBao(peer, time.Second, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	only := x509.NewCertPool()
	only.AppendCertsFromPEM([]byte(committed))
	transport := client.CloneConfig().HttpClient.Transport.(*http.Transport)
	if !transport.TLSClientConfig.RootCAs.Equal(only) {
		t.Error("trusts more than the committed certificate")
	}
}

func TestPeerStateTellsWhetherThePeerWasPromoted(t *testing.T) {
	const leaderPath, configurationPath = "/v1/sys/leader", "/v1/sys/storage/raft/configuration"
	for name, test := range map[string]struct {
		answers map[string]string
		want    PeerState
	}{
		"a leader":                       {map[string]string{leaderPath: leading}, PeerPromoted},
		"a voter that does not lead yet": {map[string]string{leaderPath: standby, configurationPath: voter}, PeerPromoted},
		"a non-voter":                    {map[string]string{leaderPath: standby, configurationPath: nonVoter}, PeerNotPromoted},
		"an answer without is_self":      {map[string]string{leaderPath: `{"errors":["sealed"]}`, configurationPath: nonVoter}, PeerUnknown},
		"a configuration it is not in":   {map[string]string{leaderPath: standby, configurationPath: `{"data":{}}`}, PeerUnknown},
		"no configuration":               {map[string]string{leaderPath: standby}, PeerUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			h, peer := newPeer(t, answer(test.answers))
			if got := h.PeerState(peer); got != test.want {
				t.Errorf("state %d, not %d", got, test.want)
			}
		})
	}
}

func TestPeerRedirectIsNoAnswer(t *testing.T) {
	h, peer := newPeer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/sys/leader" {
			http.Redirect(w, r, "/v1/elsewhere", http.StatusTemporaryRedirect)
			return
		}
		fmt.Fprint(w, leading)
	})
	if h.PeerLeads(peer) {
		t.Error("followed a redirect")
	}
}

func TestHostTokenReachesAPeerOnlyInTheHeaderOfTheConfigurationRequest(t *testing.T) {
	tokens := map[string]string{}
	h, peer := newPeer(t, func(w http.ResponseWriter, r *http.Request) {
		tokens[r.URL.String()] = r.Header.Get("X-Vault-Token")
		answer(map[string]string{"/v1/sys/leader": standby, "/v1/sys/storage/raft/configuration": nonVoter})(w, r)
	})
	h.PeerLeads(peer)
	h.PeerState(peer)
	want := map[string]string{"/v1/sys/leader": "", "/v1/sys/storage/raft/configuration": "host-token"}
	if fmt.Sprint(tokens) != fmt.Sprint(want) {
		t.Errorf("sent the tokens %v, not %v", tokens, want)
	}
}

func TestBaoLimits(t *testing.T) {
	want := baoLimits{anonymous: time.Minute, withToken: 90 * time.Second, peerLeads: 10 * time.Second,
		peerConnect: 2 * time.Second, peerState: 5 * time.Second}
	if got := New().limits; got != want {
		t.Errorf("the limits are %+v, not %+v", got, want)
	}
}

func TestCallsGiveUpOnAnOpenBaoThatDoesNotAnswer(t *testing.T) {
	const short, long = 50 * time.Millisecond, time.Minute
	// Connected with the pin checked, and then no answer.
	silent := func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	for name, test := range map[string]struct {
		limits baoLimits
		peer   func(*testing.T) (*Host, Peer)
		call   func(*Host, Peer) bool // whether it took an answer
	}{
		"whether a peer leads": {baoLimits{peerLeads: short},
			func(t *testing.T) (*Host, Peer) { return newPeer(t, silent) },
			func(h *Host, peer Peer) bool { return h.PeerLeads(peer) }},
		"a peer's state": {baoLimits{peerConnect: long, peerState: short},
			func(t *testing.T) (*Host, Peer) { return newPeer(t, silent) },
			func(h *Host, peer Peer) bool { return h.PeerState(peer) != PeerUnknown }},
		"a peer's TLS handshake": {baoLimits{peerConnect: short, peerState: long},
			func(t *testing.T) (*Host, Peer) {
				h, peer := newTestHost(t, map[string]net.Listener{"tcp": newSilentListener(t)})
				_, committed := newCertificate(t)
				write(t, h.PeerPin("b"), committed)
				return h, peer
			},
			func(h *Host, peer Peer) bool { return h.PeerState(peer) != PeerUnknown }},
		"a connection to a peer": {baoLimits{peerConnect: short, peerState: long},
			func(t *testing.T) (*Host, Peer) {
				h, peer := newPeer(t, silent)
				h.Dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return h, peer
			},
			func(h *Host, peer Peer) bool { return h.PeerState(peer) != PeerUnknown }},
		"this machine's status": {baoLimits{anonymous: short},
			func(t *testing.T) (*Host, Peer) { return newBao(t, silent), Peer{} },
			func(h *Host, _ Peer) bool { return h.BaoIsUnsealed() }},
		"a call with a token": {baoLimits{anonymous: long, withToken: short},
			func(t *testing.T) (*Host, Peer) { return newBao(t, silent), Peer{} },
			func(h *Host, _ Peer) bool { _, err := h.RaftConfiguration(); return err == nil }},
	} {
		t.Run(name, func(t *testing.T) {
			h, peer := test.peer(t)
			h.limits = test.limits
			answered := make(chan bool, 1)
			go func() { answered <- test.call(h, peer) }()
			select {
			case took := <-answered:
				if took {
					t.Error("took an answer that never came")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("still waits after its limit")
			}
		})
	}
}

func TestTheEnvironmentReplacesTheTimeLimitAndNothingElse(t *testing.T) {
	h, _ := newTestHost(t, nil)
	for name, value := range map[string]string{"BAO_CLIENT_TIMEOUT": "7", "BAO_TOKEN": "another",
		"BAO_ADDR": "https://192.0.2.99:8200", "BAO_MAX_RETRIES": "5"} {
		t.Setenv(name, value)
	}
	client, err := h.Bao()
	if err != nil {
		t.Fatal(err)
	}
	got := fmt.Sprint(client.ClientTimeout(), client.Token(), client.Address(), client.MaxRetries())
	if want := fmt.Sprint(7*time.Second, "host-token", "http://localhost", 0); got != want {
		t.Errorf("the client is %s, not %s", got, want)
	}
	t.Setenv("BAO_CLIENT_TIMEOUT", "soon")
	if _, err := h.Bao(); err == nil {
		t.Error("took 'soon' for a time limit")
	}
}

func TestBaoStatusTellsSealedUnsealedAndNoAnswerApart(t *testing.T) {
	type state struct{ answers, sealed, unsealed bool }
	for name, test := range map[string]struct {
		handler http.HandlerFunc
		want    state
	}{
		"unsealed":  {answer(map[string]string{"/v1/sys/seal-status": `{"sealed":false}`}), state{true, false, true}},
		"sealed":    {answer(map[string]string{"/v1/sys/seal-status": `{"sealed":true}`}), state{true, true, false}},
		"an error":  {answer(nil), state{}},
		"no answer": {nil, state{}},
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := newTestHost(t, nil)
			if test.handler != nil {
				h = newBao(t, test.handler)
			}
			answers, sealed := h.baoAnswers()
			if got := (state{answers, sealed, h.BaoIsUnsealed()}); got != test.want {
				t.Errorf("%+v, not %+v", got, test.want)
			}
		})
	}
}

// A standby whose leader is gone redirects a write to it.
func TestAWriteThatIsRedirectedToTheLeaderFails(t *testing.T) {
	for _, leader := range []string{"https://192.0.2.20:8210", "http://192.0.2.20:8210"} {
		t.Run(leader, func(t *testing.T) {
			requests := 0
			h := newBao(t, func(w http.ResponseWriter, r *http.Request) {
				requests++
				http.Redirect(w, r, leader+r.URL.Path, http.StatusTemporaryRedirect)
			})
			client, err := h.Bao()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.Auth().Token().RenewSelf(0); err == nil || requests != 1 {
				t.Errorf("error %v after %d requests", err, requests)
			}
		})
	}
}
