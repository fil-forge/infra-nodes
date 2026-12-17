; compat-ledger-pgbouncer's configuration, in front of the pack ledger in
; Aurora, rendered by deploy-compat.sh into
; /run/fil-one/secrets/compat/ledger-pgbouncer/pgbouncer.ini. The database line
; comes from OpenBao's compat#ledger_dsn (lib.sh's ledger_dsn_fields says how
; each keyword maps), so the ledger's host never lands in the repository.
;
; As import-pgbouncer: transaction pooling, since the ledger client keeps no
; session state, and TLS verify-full to Aurora against the RDS roots, over the
; database VPN. About 300 server connections, the infra-central database
; record's estimate for the server behind PgBouncer.

[databases]
${LEDGER_DBNAME} = host=${LEDGER_HOST} port=${LEDGER_PORT} dbname=${LEDGER_DBNAME} ${LEDGER_CONNECT_QUERY}

[pgbouncer]
listen_addr = 0.0.0.0
listen_port = 6432
unix_socket_dir =
pool_mode = transaction
default_pool_size = 300
max_client_conn = 4000
auth_type = scram-sha-256
auth_file = /run/pgbouncer/userlist.txt
server_tls_sslmode = verify-full
server_tls_ca_file = /etc/pgbouncer/rds-us-east-2-bundle.pem
client_tls_sslmode = disable
server_connect_timeout = ${LEDGER_CONNECT_TIMEOUT}
query_wait_timeout = ${LEDGER_CONNECT_TIMEOUT}
tcp_keepalive = ${LEDGER_TCP_KEEPALIVE}
tcp_keepidle = ${LEDGER_TCP_KEEPIDLE}
tcp_keepintvl = ${LEDGER_TCP_KEEPINTVL}
tcp_keepcnt = ${LEDGER_TCP_KEEPCNT}
tcp_user_timeout = 30000
log_connections = 0
log_disconnections = 0
