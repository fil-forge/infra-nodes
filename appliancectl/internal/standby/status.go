package standby

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

// ErrNotReady is what Status returns when its screen says that this machine
// cannot take over.
var ErrNotReady = errors.New("this machine cannot take over")

const (
	portLimit = 3 * time.Second

	walPositions = "SELECT pg_last_wal_receive_lsn(), pg_last_wal_replay_lsn()," +
		" to_char(pg_last_xact_replay_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS \"UTC\"')"
)

// Status shows an operator what decides a failover to this machine. It asks
// what Check asks and writes no file.
func Status(h *node.Host) error {
	if err := h.Init(); err != nil {
		return err
	}
	peer, reason, err := findPeer(h)
	if err != nil {
		return err
	}
	if reason != "" {
		h.Printf("This machine of %s is not a standby: %s", h.Node, reason)
		return ErrNotReady
	}
	h.Printf("Machine %s of %s, %s", h.Machine, h.Node, formatTime(h.Now()))

	answers := askPeer(h, peer)
	// Questions with several parts end before the limit, which would drop what
	// their first parts found.
	soon := time.Now().Add(limit * 4 / 5)
	asked := askAll(h, askWALPositions,
		func(h *node.Host) (string, error) { return askPublicEndpoint(h, soon) }, askPostgresPort,
		func(h *node.Host) (string, error) { return askPeerOpenBao(h, peer, soon) })
	wal, public, postgres, openBao := asked[0], asked[1], asked[2], asked[3]
	results := runChecks(h, answers)

	printPaths(h, peer, public, postgres, openBao, countFailed(results) > 0)
	ready := printChecks(h, results)
	h.Printf("\nWhat a promotion keeps")
	if wal.err != nil {
		wal.text = "Postgres does not answer: " + joinLines(wal.err)
	}
	h.Printf("  %s", wal.text)
	printSynchronous(h, answers)
	h.Printf("\ndocs/runbook/decide-failover.md says how to decide, and what comes next.")
	if !ready {
		return ErrNotReady
	}
	return nil
}

// errNotConfigured is what a question returns that this node leaves nothing to
// ask.
var errNotConfigured = errors.New("not configured")

// errRefused is what a question to a port returns that nothing listens on. Only
// a host that is up refuses a connection.
var errRefused = errors.New("the host is up and refuses the connection")

func printPaths(h *node.Host, peer node.Peer, public, postgres, openBao answer, failing bool) {
	h.Printf("\nPaths to machine %s", peer.Letter)
	printPath := func(name, state, detail string) { h.Printf("  %-17s  %-7s  %s", name, state, detail) }

	state, detail := pathUp, "machine "+peer.Letter+" answers"
	var other otherAnswer
	var unasked notAsked
	switch {
	case errors.As(public.err, &unasked):
		state, detail = pathUnknown, joinLines(public.err)
	case errors.As(public.err, &other):
		state, detail = pathOther, joinLines(public.err)
	case public.err != nil:
		state, detail = pathDown, joinLines(public.err)
	case public.text == h.Machine:
		state, detail = pathHere, "this machine answers: the entry point routes clients to it"
	case public.text != peer.Letter:
		state, detail = pathOther, fmt.Sprintf("machine %q answers", public.text)
	}
	printPath("public endpoint", state, detail)

	private := pathUp
	alive := postgres.err == nil || openBao.err == nil || postgres.err == errRefused || openBao.err == errRefused
	if openBao.err != nil || postgres.err != nil && postgres.err != errNotConfigured {
		private = pathDown
		switch {
		case alive:
			private = pathPart
		case errors.As(postgres.err, &unasked) || errors.As(openBao.err, &unasked):
			private = pathUnknown
		}
	}
	describe := func(a answer) string {
		if a.err != nil {
			return joinLines(a.err)
		}
		return a.text
	}
	printPath("private link", private, fmt.Sprintf("Postgres %s: %s. OpenBao %s: %s",
		node.PostgresPort, describe(postgres), node.OpenBaoAPIPort, describe(openBao)))
	h.Printf("  %-17s  test it yourself: ssh to machine %s through the jump host\n", "management path", peer.Letter)
	for _, line := range readPaths(peer.Letter, h.Machine, failing, state, private) {
		h.Printf("  %s", line)
	}
}

// What a path to the other machine shows. HERE and OTHER are the public name's.
// On the private link UNKNOWN is for a port this machine could not send to,
// with none that answers.
const (
	pathHere    = "HERE"    // this machine answers there
	pathUnknown = "UNKNOWN" // this machine could not ask
	pathOther   = "OTHER"   // something answers or refuses, without the other machine's document
	pathUp      = "UP"
	pathPart    = "PART" // its host answers, and not every service does
	pathDown    = "DOWN"
)

// readPaths says what the paths to the other machine mean. This machine cannot
// test the management path, so where that decides, both cases are given. Advice
// to fail over to a machine with a failing check says so.
// docs/runbook/decide-failover.md has the same table.
func readPaths(peer, own string, failing bool, public, private string) []string {
	switch {
	case private == pathPart:
		return []string{"Machine " + peer + " is alive: its host answers on the private link, and not every service does. Do not promote.",
			"  Change no role; repair what does not answer."}
	case public == pathUp && private == pathUp:
		return []string{"Machine " + peer + " is alive and serves clients. There is nothing to decide."}
	case public == pathUp:
		return []string{"The private link failed and replication fell back.", "  Change no role; repair the link."}
	case public == pathHere && private == pathUp:
		return []string{"Machine " + peer + " is alive, and clients are routed to this machine, which runs no apps.",
			"  Do not promote. Route clients back to machine " + peer + "."}
	case public == pathOther && private == pathUp:
		return []string{"Machine " + peer + " is alive, and the public name gives no status document of its own.",
			"  Do not promote; repair the entry point in place."}
	case public == pathUnknown && private == pathUp:
		return []string{"Machine " + peer + " is alive: the private link answers. Do not promote."}
	case public == pathUnknown:
		return []string{"The public name could not be checked from here, so machine " + peer + " may be alive.",
			"  Test it from elsewhere before you read the table in the runbook. Do not promote before that."}
	case public != pathDown:
		return []string{"Something answers at the public name, so machine " + peer + " may be alive.",
			"  Do not promote until it is known to be stopped."}
	case private == pathUnknown:
		return []string{"This machine could not send on the private link, so it has not asked machine " + peer + " there.",
			"  Do not promote until that link is repaired here, or machine " + peer + " is known to be stopped."}
	case private == pathUp:
		return []string{
			"Management path down too: machine " + peer + " is alive and lost its uplink.",
			"  Do not promote; reach it through this machine.",
			"Management path up: the entry point failed.",
			"  Repair it in place."}
	}
	advice := []string{
		"Management path down too: machine " + peer + " is dead, hung, powered off or cut off.",
		"  Fail over, after making sure machine " + peer + " is stopped and stays stopped."}
	// Some checks fail whenever the other machine is down, so this cannot say
	// which of them stand in the way.
	if failing {
		advice = append(advice, "  Machine "+own+" does not pass its checks: fix every FAIL below that machine "+peer+
			" being down does not cause, or do not promote it.")
	}
	return append(advice, "Management path up: machine "+peer+" is alive. Do not promote.")
}

func countFailed(results []result) int {
	failed := 0
	for _, r := range results {
		if !r.ok {
			failed++
		}
	}
	return failed
}

// printChecks prints every check and reports whether all pass.
func printChecks(h *node.Host, results []result) bool {
	failed := countFailed(results)
	verdict := fmt.Sprintf("YES, all %d checks pass", len(results))
	if failed > 0 {
		verdict = fmt.Sprintf("NO, %d of %d checks fail", failed, len(results))
	}
	h.Printf("\nCan machine %s take over?  %s", h.Machine, verdict)
	for _, r := range results {
		state := "ok"
		if !r.ok {
			state = "FAIL"
		}
		h.Printf("  %-4s  %-20s  %s", state, r.name, r.reason)
	}
	return failed == 0
}

func printSynchronous(h *node.Host, p peerAnswers) {
	last, named := p.kept.SynchronousStandbyNames, p.kept.NamedThisMachineAt
	if last.At.IsZero() {
		h.Printf("  Machine %s has never said which standby it waits for", p.peer.Letter)
		return
	}
	h.Printf("  Machine %s's last answer on its synchronous standby, at %s, %s", p.peer.Letter,
		formatSince(h, last.At), describeNames(h, last.Answer))
	switch {
	case named.IsZero():
		h.Printf("  It has never named this machine")
	case !named.Equal(last.At):
		h.Printf("  It last named this machine at %s", formatSince(h, named))
	}
}

// formatSince is a time and how long ago it was, in seconds or whole minutes.
func formatSince(h *node.Host, t time.Time) string {
	ago := h.Now().Sub(t)
	if isAhead(h.Now(), t) {
		return formatTime(t) + " (in the future)"
	}
	if ago < 2*time.Minute {
		return fmt.Sprintf("%s (%d s ago)", formatTime(t), int(ago.Seconds()))
	}
	return fmt.Sprintf("%s (%d min ago)", formatTime(t), int(ago.Minutes()))
}

func askWALPositions(h *node.Host) (string, error) {
	row, err := h.Postgres.Query(walPositions, node.StatementLimit)
	if err != nil {
		return "", err
	}
	if len(row) != 3 {
		return "", errors.New("it returned no row")
	}
	for i := range row {
		if row[i] == "" {
			row[i] = "none"
		}
	}
	return fmt.Sprintf("WAL received %s, replayed %s, last transaction %s", row[0], row[1], row[2]), nil
}

// notAsked is why this machine could not ask, which says nothing about what
// answers there.
type notAsked struct{ error }

// findSendFailure finds, in the error of a connection to an address, why nothing
// left this machine: it has no route, no address to send from, or its interface
// is down. A neighbour that gives no answer is EHOSTUNREACH, which a machine
// that is off gives too, so that counts as silence.
func findSendFailure(h *node.Host, address string, err error) (syscall.Errno, bool) {
	for _, local := range []syscall.Errno{syscall.ENETDOWN, syscall.EADDRNOTAVAIL} {
		if errors.Is(err, local) {
			return local, true
		}
	}
	if !errors.Is(err, syscall.ENETUNREACH) {
		return 0, false
	}
	// A router without a route answers with the same error, after the question
	// has left. Connecting a UDP socket looks this machine's route up and sends
	// nothing.
	ctx, cancel := context.WithTimeout(context.Background(), portLimit)
	defer cancel()
	conn, err := h.Dial(ctx, "udp", address)
	if err != nil {
		return syscall.ENETUNREACH, true
	}
	conn.Close()
	return 0, false
}

// findPublicName finds the node's public hostname, which docker compose is asked
// for, within a limit.
func findPublicName(h *node.Host, limit time.Duration) (string, error) {
	found := make(chan answer, 1)
	go func() {
		host, err := h.FindPiriHostname()
		found <- answer{host, err}
	}()
	select {
	case a := <-found:
		return a.text, a.err
	case <-time.After(limit):
		return "", errors.New("docker compose gave no answer")
	}
}

// askPublicEndpoint asks which machine answers a client. A server that takes the
// connection or refuses it has answered, whatever becomes of the request. Without a
// connection tried to an address, nothing was asked.
func askPublicEndpoint(h *node.Host, by time.Time) (string, error) {
	// At most half the time, so that the connection gets the other half.
	host, err := findPublicName(h, time.Until(by)/2)
	if err != nil {
		return "", notAsked{fmt.Errorf("could not work out the public name: %w", err)}
	}
	ctx, cancel := context.WithDeadline(context.Background(), by)
	defer cancel()
	client := newPublicClient(h, "")
	transport := client.Transport.(*http.Transport)
	dial := transport.DialContext
	var connected, secured, refused atomic.Bool
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err == nil {
			connected.Store(true)
		}
		return conn, err
	}
	var tried atomic.Pointer[time.Time] // when the first connection to an address was
	// How many connections were tried and how many of them never left this
	// machine, with why: the name can have an address this machine has no route
	// to beside one it has, and that one may still be waiting for its answer.
	var tries, unsentTries atomic.Int32
	var unsent atomic.Pointer[syscall.Errno]
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		ConnectStart: func(string, string) {
			now := time.Now()
			tried.CompareAndSwap(nil, &now)
			tries.Add(1)
		},
		// The request's own error may be about another of the name's addresses.
		ConnectDone: func(_, address string, err error) {
			if errors.Is(err, syscall.ECONNREFUSED) {
				refused.Store(true)
			}
			if local, found := findSendFailure(h, address, err); found {
				unsent.CompareAndSwap(nil, &local)
				unsentTries.Add(1)
			}
		},
		// GotConn comes after the TLS handshake.
		GotConn: func(httptrace.GotConnInfo) { secured.Store(true) },
	})
	status, err := readNodeStatus(ctx, client, host)
	var other otherAnswer
	var unresolved *net.DNSError
	var untrusted *tls.CertificateVerificationError
	late := errors.Is(err, context.DeadlineExceeded)
	first := tried.Load()
	switch {
	case errors.As(err, &other):
		return "", err
	case errors.As(err, &untrusted):
		return "", otherAnswer{fmt.Errorf("%s accepts connections, and its certificate is not trusted: %w", host, untrusted.Err)}
	case err != nil && secured.Load():
		return "", otherAnswer{fmt.Errorf("%s accepts connections and gave no answer", host)}
	case late && connected.Load():
		return "", otherAnswer{fmt.Errorf("%s accepts connections and did not finish the TLS handshake", host)}
	case err != nil && connected.Load():
		return "", otherAnswer{fmt.Errorf("%s accepts connections and did not finish the TLS handshake: %w", host, err)}
	case err != nil && refused.Load():
		return "", otherAnswer{fmt.Errorf("the host at %s is up and refuses connections", host)}
	case err != nil && unsent.Load() != nil && unsentTries.Load() == tries.Load():
		return "", notAsked{fmt.Errorf("this machine could not send to %s: %w", host, *unsent.Load())}
	case errors.As(err, &unresolved):
		return "", notAsked{fmt.Errorf("could not find the public name's address: %w", unresolved)}
	// A lost SYN is sent again after a second, so silence counts after two.
	case late && (first == nil || by.Sub(*first) < limit/5):
		return "", notAsked{fmt.Errorf("DNS gave no address for %s in time to try it", host)}
	case late:
		return "", errors.New("no answer")
	case err != nil && first == nil:
		return "", notAsked{fmt.Errorf("could not try the public name: %w", err)}
	case err != nil:
		return "", err
	}
	if status.Machine == "" {
		return "", otherAnswer{fmt.Errorf("%s does not say which machine answered", host)}
	}
	return status.Machine, nil
}

// dialPeer reports whether a port of another machine takes a connection.
func dialPeer(h *node.Host, address, port string) error {
	ctx, cancel := context.WithTimeout(context.Background(), portLimit)
	defer cancel()
	address = net.JoinHostPort(address, port)
	conn, err := h.Dial(ctx, "tcp", address)
	if errors.Is(err, syscall.ECONNREFUSED) {
		return errRefused
	}
	if local, found := findSendFailure(h, address, err); found {
		return notAsked{fmt.Errorf("this machine could not send: %w", local)}
	}
	if err != nil {
		return errors.New("no answer")
	}
	return conn.Close()
}

func askPostgresPort(h *node.Host) (string, error) {
	peers, err := h.PostgresPeers()
	if err != nil {
		return "", err
	}
	if !h.OnPostgresPeerLink() || len(peers) == 0 {
		return "", errNotConfigured
	}
	return "answers", dialPeer(h, peers[0].Address, node.PostgresPort)
}

// askPeerOpenBao asks whether a peer's OpenBao answers, and as much about its
// leadership as it says in time.
func askPeerOpenBao(h *node.Host, peer node.Peer, by time.Time) (string, error) {
	if err := dialPeer(h, peer.Address, node.OpenBaoAPIPort); err != nil {
		return "", err
	}
	// Room for both, so that a late answer does not keep the goroutine.
	details := make(chan string, 2)
	go func() {
		defer close(details)
		switch h.PeerState(peer) {
		case node.PeerPromoted:
			details <- "leads or votes"
			if h.PeerLeads(peer) {
				details <- "leads"
			}
		case node.PeerNotPromoted:
			details <- "does not lead"
		}
	}()
	found := "accepts connections, and did not say whether it leads"
	late := time.After(time.Until(by))
	for {
		select {
		case detail, more := <-details:
			if !more {
				return found, nil
			}
			found = detail
		case <-late:
			return found, nil
		}
	}
}
