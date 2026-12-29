package node

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/testcert"
)

const anyReplicationPassword = "any-replication-password"

// postgresServer speaks Postgres's protocol for one connection. The fields say
// how it answers and what it was sent.
type postgresServer struct {
	certificate *tls.Certificate // answers TLS with it; nil refuses TLS
	asksFor     bool             // asks for the password
	rows        [][][]byte
	refuses     string // the error a statement gets
	hangs       bool

	startup   map[string]string
	password  string
	overTLS   bool
	statement string
}

func (s *postgresServer) serve(conn net.Conn) error {
	defer conn.Close()
	backend := pgproto3.NewBackend(conn, conn)
	message, err := backend.ReceiveStartupMessage()
	if err != nil {
		return err
	}
	if _, asksTLS := message.(*pgproto3.SSLRequest); asksTLS {
		if s.certificate == nil {
			_, err := conn.Write([]byte("N"))
			return err
		}
		if _, err := conn.Write([]byte("S")); err != nil {
			return err
		}
		secured := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{*s.certificate}})
		if err := secured.Handshake(); err != nil {
			return err
		}
		s.overTLS = true
		backend = pgproto3.NewBackend(secured, secured)
		if message, err = backend.ReceiveStartupMessage(); err != nil {
			return err
		}
	}
	startup, ok := message.(*pgproto3.StartupMessage)
	if !ok {
		return errors.New("no startup message")
	}
	s.startup = startup.Parameters
	if s.asksFor {
		backend.Send(&pgproto3.AuthenticationCleartextPassword{})
		if err := backend.Flush(); err != nil {
			return err
		}
		if err := backend.SetAuthType(pgproto3.AuthTypeCleartextPassword); err != nil {
			return err
		}
		answer, err := backend.Receive()
		if err != nil {
			return err
		}
		s.password = answer.(*pgproto3.PasswordMessage).Password
	}
	backend.Send(&pgproto3.AuthenticationOk{})
	backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if err := backend.Flush(); err != nil {
		return err
	}
	for {
		message, err := backend.Receive()
		if err != nil {
			return err
		}
		query, ok := message.(*pgproto3.Query)
		if !ok {
			return nil
		}
		s.statement = query.String
		if s.hangs {
			_, _ = io.Copy(io.Discard, conn)
			return nil
		}
		if s.refuses != "" {
			backend.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "XX000", Message: s.refuses})
		} else {
			if len(s.rows) > 0 {
				backend.Send(&pgproto3.RowDescription{Fields: make([]pgproto3.FieldDescription, len(s.rows[0]))})
			}
			for _, row := range s.rows {
				backend.Send(&pgproto3.DataRow{Values: row})
			}
			backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT")})
		}
		backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		if err := backend.Flush(); err != nil {
			return err
		}
	}
}

// postgresHost is a machine whose Dial reaches the server at one network and
// address alone. wait returns once the server is done with its connection.
func postgresHost(t *testing.T, server *postgresServer, network, address string) (h *Host, wait func()) {
	t.Helper()
	// What the environment says must not reach a connection.
	for name, value := range map[string]string{
		"PGHOST": "192.0.2.99", "PGPORT": "1", "PGUSER": "another", "PGDATABASE": "another", "PGPASSWORD": "another",
		"PGOPTIONS": "-c search_path=another", "PGAPPNAME": "another", "PGTARGETSESSIONATTRS": "read-write",
		"PGSSLMODE": "disable", "PGSSLROOTCERT": "/another", "PGSSLNEGOTIATION": "direct", "PGREQUIREAUTH": "none",
		"PGCONNECT_TIMEOUT": "soon",                                 // not a number, so parsing it fails
		"PGSERVICE":         "another", "PGSERVICEFILE": "/another", // a service no file has
	} {
		t.Setenv(name, value)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	done := make(chan struct{})
	go func() {
		defer close(done)
		if conn, err := listener.Accept(); err == nil {
			_ = server.serve(conn)
		}
	}()
	h = New()
	h.Root = t.TempDir()
	// A quote and a backslash in the path have to survive the settings.
	h.ControlDir = filepath.Join(h.Root, `it's a\dir`)
	if err := os.Mkdir(h.ControlDir, 0o755); err != nil {
		t.Fatal(err)
	}
	h.Dial = func(ctx context.Context, asked, at string) (net.Conn, error) {
		if asked != network || strings.TrimPrefix(at, h.Root) != address {
			t.Errorf("dialled %s %s", asked, at)
			return nil, errors.New("nothing listens there")
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", listener.Addr().String())
	}
	return h, func() { listener.Close(); <-done }
}

const anySocket = "/run/fil-one/postgres/.s.PGSQL.5432"

func TestQueryAsksPostgresOverItsSocketAsAdmin(t *testing.T) {
	server := &postgresServer{asksFor: true, password: "unset", rows: [][][]byte{{[]byte("t"), []byte("0/5000060"), nil}, {[]byte("f"), nil, nil}}}
	h, wait := postgresHost(t, server, "unix", anySocket)
	row, err := h.Postgres.Query("SELECT any", time.Minute)
	if want := []string{"t", "0/5000060", ""}; err != nil || !reflect.DeepEqual(row, want) {
		t.Errorf("row %q %v, want the first one's text, %q", row, err, want)
	}
	wait()
	if want := map[string]string{"user": "admin", "database": "admin", "application_name": "appliancectl"}; !reflect.DeepEqual(server.startup, want) {
		t.Errorf("connected with %v, want %v", server.startup, want)
	}
	if server.password != "" || server.statement != "SELECT any" {
		t.Errorf("sent a password: %t, asked %q", server.password != "", server.statement)
	}
}

func TestQueryReturnsNothingForNoRow(t *testing.T) {
	h, _ := postgresHost(t, &postgresServer{}, "unix", anySocket)
	if row, err := h.Postgres.Query("SELECT any", time.Minute); row != nil || err != nil {
		t.Errorf("row %q %v", row, err)
	}
}

func TestQueryReturnsWhatPostgresRefusedWith(t *testing.T) {
	h, _ := postgresHost(t, &postgresServer{refuses: "recovery is not in progress"}, "unix", anySocket)
	if _, err := h.Postgres.Query("SELECT any", time.Minute); err == nil || !strings.Contains(err.Error(), "recovery is not in progress") {
		t.Errorf("error %v", err)
	}
}

func TestQueryGivesUpOnAPostgresThatHangs(t *testing.T) {
	h, _ := postgresHost(t, &postgresServer{hangs: true}, "unix", anySocket)
	started := time.Now()
	if _, err := h.Postgres.Query("SELECT any", 50*time.Millisecond); err == nil {
		t.Error("a statement that never ends gave no error")
	}
	if waited := time.Since(started); waited > 10*time.Second {
		t.Errorf("waited %s", waited)
	}
}

const peerPostgres = "192.0.2.10"

func commitPostgresPeer(t *testing.T, h *Host, pem string) {
	t.Helper()
	if err := os.Mkdir(filepath.Join(h.ControlDir, "postgres-tls"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.ControlDir, "postgres-tls", "peers.crt"), []byte(pem), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestReplicateAsksAPeerOverPinnedTLS(t *testing.T) {
	// For another address: verify-ca compares no name.
	certificate, pem, err := testcert.New("192.0.2.77")
	if err != nil {
		t.Fatal(err)
	}
	server := &postgresServer{certificate: &certificate, asksFor: true, rows: [][][]byte{{[]byte("7000"), []byte("4"), nil}}}
	h, wait := postgresHost(t, server, "tcp", peerPostgres+":5432")
	commitPostgresPeer(t, h, pem)
	row, err := h.Postgres.Replicate(peerPostgres, anyReplicationPassword, "IDENTIFY_SYSTEM")
	if want := []string{"7000", "4", ""}; err != nil || !reflect.DeepEqual(row, want) {
		t.Errorf("row %q %v, want %q", row, err, want)
	}
	wait()
	if want := map[string]string{"user": "replicator", "replication": "1", "application_name": "appliancectl"}; !reflect.DeepEqual(server.startup, want) {
		t.Errorf("connected with %v, want %v", server.startup, want)
	}
	if !server.overTLS || server.password != anyReplicationPassword || server.statement != "IDENTIFY_SYSTEM" {
		t.Errorf("TLS %t, right password %t, asked %q", server.overTLS, server.password == anyReplicationPassword, server.statement)
	}
}

func TestReplicateSendsNoPasswordToAPeerItCannotVerify(t *testing.T) {
	certificate, _, err := testcert.New(peerPostgres)
	if err != nil {
		t.Fatal(err)
	}
	_, anotherPEM, err := testcert.New(peerPostgres)
	if err != nil {
		t.Fatal(err)
	}
	for name, server := range map[string]*postgresServer{
		"a certificate no machine committed": {certificate: &certificate, asksFor: true},
		"no TLS":                             {asksFor: true},
	} {
		t.Run(name, func(t *testing.T) {
			h, wait := postgresHost(t, server, "tcp", peerPostgres+":5432")
			commitPostgresPeer(t, h, anotherPEM)
			_, err := h.Postgres.Replicate(peerPostgres, anyReplicationPassword, "IDENTIFY_SYSTEM")
			if err == nil || strings.Contains(err.Error(), anyReplicationPassword) {
				t.Errorf("error %v", err)
			}
			wait()
			if server.startup != nil || server.password != "" {
				t.Error("it went on to connect")
			}
		})
	}
}
