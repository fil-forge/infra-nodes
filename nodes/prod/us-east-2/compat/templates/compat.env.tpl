# Secret environment for the compatibility server, rendered from the node's
# OpenBao (path compat) into /run/fil-one/secrets/compat.env by
# deploy-compat.sh. Single-quoted, so a DSN in keyword form keeps its spaces;
# deploy-compat.sh refuses a value holding a quote or a line break.
#
# The ledger's DSN names compat-ledger-pgbouncer, with no password: that is in
# the password file PGPASSFILE names.
COMPAT_PACK_LEDGER='${COMPAT_LEDGER_DSN}'
# The account database's two roles, which the server names itself:
# pandora_storage_server for the daemons and locker for the stats servers' lock.
COMPAT_DB_PASSWORD_STORAGE_SERVER='${COMPAT_DB_PASSWORD_STORAGE_SERVER}'
COMPAT_DB_PASSWORD_LOCKER='${COMPAT_DB_PASSWORD_LOCKER}'
COMPAT_PACK_S3_ACCESS_KEY_ID='${COMPAT_S3_ACCESS_KEY_ID}'
# The bucket list's line, or a comment when there is none: the import service's
# list, import-service#buckets, which the server writes new packs across.
${COMPAT_BUCKETS_FILE_LINE}
