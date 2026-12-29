package node

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// PostgresPort is the port a machine publishes Postgres on, for the node's
	// standby to replicate from.
	PostgresPort = "5432"
	// ReplicationRole is the role a standby replicates as, which the platform's
	// postgres-init creates.
	ReplicationRole = "replicator"
	// PostgresUID is the user and group Postgres runs as in its image.
	PostgresUID = 999

	postgresConnectLimit = 10 * time.Second
	// StatementLimit is how long a statement may take that has no wait of its
	// own.
	StatementLimit = 30 * time.Second
)

// Postgres is what the commands ask of a Postgres server. Each call is one
// statement on a connection of its own. It returns the first row, or nil when
// there is none: each field as the text Postgres writes, such as t for true, and
// "" for NULL.
type Postgres interface {
	// Query runs a statement in this machine's Postgres as admin.
	Query(statement string, limit time.Duration) ([]string, error)
	// Replicate runs a replication command on another machine's Postgres as the
	// replication role, over TLS that trusts the peers' committed certificates
	// alone.
	Replicate(address, password, command string) ([]string, error)
}

// PostgresSocketDir is the host directory the platform binds at Postgres's
// /var/run/postgresql. Whoever connects to the socket in it is admin without a
// password; only root and Postgres's own user can.
func (h *Host) PostgresSocketDir() string { return h.path("/run/fil-one/postgres") }

type postgresServers struct{ *Host }

func (p postgresServers) Query(statement string, limit time.Duration) ([]string, error) {
	config, err := p.config("host=" + quote(p.PostgresSocketDir()))
	if err != nil {
		return nil, err
	}
	config.User, config.Database = "admin", "admin"
	return ask(config, statement, limit)
}

func (p postgresServers) Replicate(address, password, command string) ([]string, error) {
	peers := filepath.Join(p.ControlDir, "postgres-tls", "peers.crt")
	config, err := p.config("host=" + quote(address) + " sslmode=verify-ca sslrootcert=" + quote(peers))
	if err != nil {
		return nil, err
	}
	config.User, config.Password = ReplicationRole, password
	config.RuntimeParams["replication"] = "1"
	return ask(config, command, StatementLimit)
}

// config is a connection's configuration. ParseConfig takes what a setting
// leaves out from the PG variables of the environment and from root's home, so
// every one of them that matters is given here. It reads PGSERVICE and
// PGCONNECT_TIMEOUT whatever is given, and fails on a service it cannot find,
// so this process drops its PG variables first.
func (p postgresServers) config(settings string) (*pgconn.Config, error) {
	for _, variable := range os.Environ() {
		if name, _, _ := strings.Cut(variable, "="); strings.HasPrefix(name, "PG") {
			os.Unsetenv(name)
		}
	}
	config, err := pgconn.ParseConfig(settings + " port=" + PostgresPort +
		" user=none sslcertmode=disable sslnegotiation=postgres target_session_attrs=any" +
		" channel_binding=prefer require_auth='' passfile=''")
	if err != nil {
		return nil, err
	}
	config.User, config.Password, config.Database = "", "", ""
	config.RuntimeParams = map[string]string{"application_name": "appliancectl"}
	config.ConnectTimeout = postgresConnectLimit
	config.DialFunc = p.Dial
	return config, nil
}

func quote(value string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(value) + "'"
}

// ask sends a statement as psql does, so every field comes back as text.
func ask(config *pgconn.Config, statement string, limit time.Duration) ([]string, error) {
	conn, err := pgconn.ConnectConfig(context.Background(), config)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	defer conn.Close(ctx)
	results, err := conn.Exec(ctx, statement).ReadAll()
	if err != nil {
		return nil, err
	}
	for _, result := range results {
		for _, fields := range result.Rows {
			row := make([]string, len(fields))
			for i, field := range fields {
				row[i] = string(field)
			}
			return row, nil
		}
	}
	return nil, nil
}

// OnPostgresPeerLink reports whether this machine publishes Postgres to the
// node's other machines.
func (h *Host) OnPostgresPeerLink() bool {
	return h.MachineDir != "" && h.Var("POSTGRES_ADDRESS") != ""
}

// PostgresPeers are the node's other machines that publish Postgres, each with
// the address its machine.env gives as POSTGRES_ADDRESS. A peer's URL is
// OpenBao's and means nothing here.
func (h *Host) PostgresPeers() ([]Peer, error) {
	files, err := filepath.Glob(filepath.Join(h.NodeDir, "machines", "*", "machine.env"))
	if err != nil {
		return nil, err
	}
	var peers []Peer
	for _, file := range files {
		letter := filepath.Base(filepath.Dir(file))
		if address := h.MachineSetting(letter, "POSTGRES_ADDRESS"); letter != h.Machine && address != "" {
			peers = append(peers, Peer{letter, address})
		}
	}
	return peers, nil
}
