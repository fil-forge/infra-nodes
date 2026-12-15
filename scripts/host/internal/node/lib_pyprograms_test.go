package node

// lib.sh's embedded Python programs, verbatim, which TestLibPythonParity
// runs against the Go ports on the same inputs.

// laPyRenderTemplate is render_template's Python program, verbatim from lib.sh.
const laPyRenderTemplate = `
import os, re, sys

template, destination = sys.argv[1], sys.argv[2]
missing = []

def substitute(match):
    name = match.group(1)
    if name not in os.environ:
        missing.append(name)
        return ""
    return os.environ[name]

with open(template) as handle:
    rendered = re.sub(r"\$\{([A-Za-z_][A-Za-z0-9_]*)\}", substitute, handle.read())

if missing:
    sys.exit("unset in the environment: " + ", ".join(sorted(set(missing))))

with open(destination, "w") as handle:
    handle.write(rendered)
`

// laPyPiriWalletHex is piri_wallet_hex's Python program, verbatim from lib.sh.
const laPyPiriWalletHex = `
import base64, binascii, json, sys

raw = binascii.unhexlify(sys.stdin.read().strip())
record = json.dumps({"Type": "delegated", "PrivateKey": base64.b64encode(raw).decode()},
                    separators=(",", ":"))
sys.stdout.write(binascii.hexlify(record.encode()).decode())
`

// laPyStoppedServices is stopped_services's Python program, verbatim from lib.sh.
const laPyStoppedServices = `
import json, sys

services = json.load(sys.stdin)["services"]
up = ("running", "restarting")
states = {}
for line in sys.argv[1].splitlines():
    name, _, state = line.partition(" ")
    if states.get(name) not in up:
        states[name] = state
wanted = sys.argv[2:] or sorted(services)
for name in wanted:
    if services[name].get("restart", "no") == "no":
        continue
    state = states.get(name, "missing")
    if state not in up:
        print(name, state)
`

// laPyComposeConfigHash is compose_config_hash's Python program, verbatim from lib.sh.
const laPyComposeConfigHash = `
import hashlib, json, os, sys

document = json.load(sys.stdin)
root = os.path.realpath(os.environ["FILONE_HASH_ROOT"]) + os.sep

def referenced(service):
    keys = {
        "networks": list(service.get("networks") or {}),
        "volumes": [v["source"] for v in service.get("volumes") or []
                    if isinstance(v, dict) and v.get("type") == "volume"],
        "secrets": [s["source"] for s in service.get("secrets") or [] if isinstance(s, dict)],
        "configs": [c["source"] for c in service.get("configs") or [] if isinstance(c, dict)],
    }
    return {kind: {key: (document.get(kind) or {}).get(key) for key in names}
            for kind, names in keys.items() if names}

if len(sys.argv) > 1:
    name = sys.argv[1]
    services = {name: document["services"][name]}
    config = {"service": services[name], "referenced": referenced(services[name])}
else:
    services = document.get("services", {})
    config = document

mounted = {}
for name in sorted(services) if os.environ["FILONE_HASH_SCOPE"] != "definition" else []:
    for volume in services[name].get("volumes") or []:
        if not isinstance(volume, dict) or volume.get("type") != "bind":
            continue
        source = volume.get("source")
        if not source:
            continue
        resolved = os.path.realpath(source)
        if not resolved.startswith(root):
            continue
        if os.path.isdir(resolved):
            files = sorted(os.path.join(directory, file)
                           for directory, _, names in os.walk(resolved) for file in names)
        else:
            files = [resolved]
        for path in files:
            if not os.path.isfile(path):
                continue
            with open(path, "rb") as handle:
                mounted[path] = hashlib.sha256(handle.read()).hexdigest()

payload = {"config": config, "mounted": mounted}
print(hashlib.sha256(json.dumps(payload, sort_keys=True).encode()).hexdigest())
`

// laPyImportServiceAddress is import_service_address's Python program, verbatim from lib.sh.
const laPyImportServiceAddress = `
import ipaddress, sys
try:
    network = ipaddress.ip_network(sys.argv[1])
except ValueError:
    sys.exit("not a network: %s" % sys.argv[1])
if network.version != 4 or network.num_addresses < 4:
    sys.exit("not an IPv4 network with room for a container: %s" % network)
print(network.broadcast_address - 1)
`

// laPyImportSiteSecretFile is import_site_secret_file's Python program, verbatim from lib.sh.
const laPyImportSiteSecretFile = `
import base64, binascii, sys

text = sys.stdin.buffer.read().strip()
try:
    secret = base64.b64decode(text, validate=True)
except (binascii.Error, ValueError):
    sys.exit(3)
if len(secret) != 32:
    sys.exit(4)
sys.stdout.buffer.write(text + b"\n")
`

// laPyLedgerDsnFields is ledger_dsn_fields's Python program, verbatim from lib.sh.
const laPyLedgerDsnFields = `
import re, sys

dsn = sys.argv[1]

def refuse(message):
    sys.exit("the ledger DSN " + message)

if "://" in dsn:
    refuse("is a URI; store it in keyword form, host=... dbname=... user=... sslmode=verify-full")
if "\\" in dsn:
    refuse("holds a backslash, which libpq reads as an escape; store it without one")

fields, rest = {}, dsn
while True:
    rest = rest.lstrip()
    if not rest:
        break
    match = re.match(r"([A-Za-z_]+)\s*=\s*(\S*)", rest)
    if not match:
        refuse("is not in keyword form")
    fields[match.group(1)] = match.group(2)
    rest = rest[match.end():]

known = {"host", "port", "dbname", "user", "sslmode", "sslrootcert", "connect_timeout",
         "application_name", "options", "keepalives", "keepalives_idle",
         "keepalives_interval", "keepalives_count"}
for name in fields:
    if name not in known:
        refuse("sets %s, which PgBouncer would not carry; take it out or map it in lib.sh" % name)

if fields.get("sslmode") != "verify-full":
    refuse("must set sslmode=verify-full, the mode PgBouncer checks the ledger with")
for name in ("host", "dbname", "user"):
    if not fields.get(name):
        refuse("names no %s" % name)
if "," in fields["host"]:
    refuse("names several hosts in host; PgBouncer takes one")

def number(name, default, low):
    value = fields.get(name, default)
    if not re.fullmatch(r"[0-9]+", value) or int(value) < low:
        refuse("sets %s to %r, not a whole number from %d" % (name, value, low))
    return value

port = number("port", "5432", 1)
if int(port) > 65535:
    refuse("sets port to %s, not a port" % port)

query = ""
if "options" in fields:
    match = re.fullmatch(r"(?:-c|--)([A-Za-z_][A-Za-z0-9_.-]*)=(.+)", fields["options"])
    if not match:
        refuse("sets options to something other than one -cname=value")
    name = match.group(1).replace("-", "_")
    value = match.group(2).replace("\x27", "\x27\x27")
    query = "SET %s = \x27%s\x27" % (name, value)
    query = "connect_query=\x27%s\x27" % query.replace("\x27", "\x27\x27")

for line in (
    "LEDGER_HOST=" + fields["host"],
    "LEDGER_PORT=" + port,
    "LEDGER_DBNAME=" + fields["dbname"],
    "LEDGER_USER=" + fields["user"],
    "LEDGER_CONNECT_TIMEOUT=" + number("connect_timeout", "10", 1),
    "LEDGER_APPLICATION_NAME=" + fields.get("application_name", ""),
    "LEDGER_CONNECT_QUERY=" + query,
    "LEDGER_TCP_KEEPALIVE=" + number("keepalives", "1", 0),
    "LEDGER_TCP_KEEPIDLE=" + number("keepalives_idle", "0", 0),
    "LEDGER_TCP_KEEPINTVL=" + number("keepalives_interval", "0", 0),
    "LEDGER_TCP_KEEPCNT=" + number("keepalives_count", "0", 0),
):
    print(line)
`

// laPyPiriDataDir is piri_data_dir's Python program, verbatim from lib.sh.
const laPyPiriDataDir = `
import json, sys
service = json.load(sys.stdin)["services"][sys.argv[1]]
for volume in service.get("volumes") or []:
    if isinstance(volume, dict) and volume.get("target") == "/data/piri":
        print(volume["source"])
`

// laPyRequireResetForPostgres18 is require_reset_for_postgres_18's Python program, verbatim from lib.sh.
const laPyRequireResetForPostgres18 = `
import json, re, sys
for name, service in sorted(json.load(sys.stdin)["services"].items()):
    if re.fullmatch(r"piri(-[0-9]+)?", name):
        target = "/data/piri"
    elif name == "ingot":
        target = "/data"
    else:
        continue
    for volume in service.get("volumes") or []:
        if isinstance(volume, dict) and volume.get("target") == target:
            print(volume["source"])
`
