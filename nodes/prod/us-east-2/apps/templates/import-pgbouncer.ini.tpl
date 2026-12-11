; import-pgbouncer's configuration, rendered by deploy-import.sh into
; /run/fil-one/secrets/import-pgbouncer/pgbouncer.ini while IMPORT_SERVICE_REPLICAS
; is set. The database line comes from OpenBao's import-service#ledger_dsn
; (lib.sh's ledger_dsn_fields says how each keyword maps), so the ledger's host
; never lands in the repository; the pool sizes come from the replica count.
;
; Transaction pooling: every ledger call is one autocommit statement or one
; BEGIN ... COMMIT, with no session state, prepared statements or session
; advisory locks, so any server connection serves any transaction.
;
; The pool never makes a replica's thread wait. Long fingerprint transactions
; may hold many server connections at once, and the import lease heartbeat
; shares the pool: a heartbeat held back for a minute lets running imports'
; leases lapse. Server connections still open only per concurrent transaction.
;
; The DSN's connect_timeout bounds both the connect to the ledger and a
; client's wait for a server connection, so a ledger outage still answers the
; boxes with a 503 within that time. Its keepalives* apply here, on the hop
; across the VPN.

[databases]
${LEDGER_DBNAME} = host=${LEDGER_HOST} port=${LEDGER_PORT} dbname=${LEDGER_DBNAME} ${LEDGER_CONNECT_QUERY}

[pgbouncer]
listen_addr = 0.0.0.0
listen_port = 6432
; No Unix socket: its default directory, /tmp, is read-only here.
unix_socket_dir =
pool_mode = transaction
default_pool_size = ${IMPORT_PGBOUNCER_POOL}
max_client_conn = ${IMPORT_PGBOUNCER_CLIENTS}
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
; Keepalives probe only an idle connection. A query sent down a VPN path that
; has died gets no acknowledgement and would hang until the kernel gives up
; retransmitting, about 15 minutes. This drops the connection once sent data
; has gone unacknowledged for 30 seconds, so the query fails and the next
; transaction gets a new server connection. It is well under the import
; lease's 90 seconds, so a heartbeat stuck on a dead path fails with time for
; the next 30-second renewal to succeed before the lease lapses.
tcp_user_timeout = 30000
; Each ledger call opens and closes its client connection, so these would log
; two lines a request. Errors still log.
log_connections = 0
log_disconnections = 0
