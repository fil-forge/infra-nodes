; compat-pgbouncer's configuration, in front of the legacy account database,
; rendered by deploy-compat.sh into
; /run/fil-one/secrets/compat/pgbouncer/pgbouncer.ini. The database line comes
; from OpenBao's compat#accounts_dsn, so the database's host never lands in the
; repository.
;
; The database is reached with no TLS over the Tailscale link that
; scripts/host/setup-legacy-db-link.sh sets up: the link encrypts, and the
; database runs with ssl off. Its roles are md5, which
; PgBouncer answers from the plain passwords in its auth file.
;
; Transaction pooling: the daemons' statements hold no session state. The stats
; servers' advisory lock is session-level, so the locker role gets a session
; pool. The caps are the server design doc's estimates, tuned later from the
; wait counts in SHOW POOLS: writer connections at 200, and 1-2 session
; connections per stats server.

[databases]
pandora = host=${ACCOUNTS_HOST} port=${ACCOUNTS_PORT} dbname=${ACCOUNTS_DBNAME}

[users]
locker = pool_mode=session max_user_connections=64

[pgbouncer]
listen_addr = 0.0.0.0
listen_port = 6432
; No Unix socket: its default directory, /tmp, is read-only here.
unix_socket_dir =
pool_mode = transaction
default_pool_size = 200
max_db_connections = 264
max_client_conn = 4000
auth_type = scram-sha-256
auth_file = /run/pgbouncer/userlist.txt
server_tls_sslmode = disable
client_tls_sslmode = disable
server_connect_timeout = ${ACCOUNTS_CONNECT_TIMEOUT}
query_wait_timeout = ${ACCOUNTS_CONNECT_TIMEOUT}
; A query sent down a dead WAN path would otherwise hang until the kernel gives
; up retransmitting, about 15 minutes; this drops the connection once sent data
; has gone unacknowledged for 30 seconds, as import-pgbouncer does.
tcp_keepalive = 1
tcp_user_timeout = 30000
log_connections = 0
log_disconnections = 0
