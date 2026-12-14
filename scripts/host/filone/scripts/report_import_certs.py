"""Report when the import service's mutual-TLS certificates expire to Alloy's
textfile collector, as import_certs.prom:

  import_tls_not_after_timestamp{cert="ca", name}      each CA in the client
                                                       CA bundle the service
                                                       trusts
  import_tls_not_after_timestamp{cert="server", name}  the service's own
                                                       certificate
  import_tls_not_after_timestamp{cert="client", name}  the newest unrevoked
                                                       certificate the PKI
                                                       store holds for each
                                                       allow-listed client

The value is the certificate's notAfter as Unix time, and name is its common
name. The CA and server values come from client-ca.pem and server.pem, the
files deploy-import.py renders for the service, so they say what the service
runs with. While the bundle holds two CAs, during a CA switch, each has its
own series; two certificates with the same name report the earlier expiry.

The client values come from the node's OpenBao PKI engine at import-pki,
read with the host token: the newest certificate, by notBefore, for each name
in IMPORT_SERVICE_ALLOWED_CLIENTS. A client whose certificate was not signed
there, such as one from the CA it replaced, has no series. Until the engine
is mounted, the client series are left out and the run still succeeds. Once
it is mounted, a list the host token is refused fails the run.

A node whose apps compose.yml has no import-service gets no file. A rendered
file that is missing, as on a reboot before the import service is deployed
again, leaves its series out of the report.

Runs from filone-import-certs.timer every fifteen minutes; the import
service's runbook enables the timer. Run it by hand, as root, to report now.
It reads and changes nothing but its own file, so it takes no lock. When
OpenBao cannot be read, the last report stays in place and the run fails:
node_textfile_mtime_seconds for the file then stops moving.

Usage:
  scripts/host/report-import-certs.py
"""

from __future__ import annotations

import calendar
import json
import re
from collections.abc import Iterator
from decimal import Decimal
from typing import Any

from filone import openbao
from filone.node import BAO_TOKEN_FILE, IMPORT_PKI_MOUNT, Node
from filone.system import PASS, Die, Host

PKI_MOUNT = IMPORT_PKI_MOUNT

BEGIN = "-----BEGIN CERTIFICATE-----"
END = "-----END CERTIFICATE-----"

HELP = (
    "# HELP import_tls_not_after_timestamp"
    " Unix time a certificate of the import service's mutual TLS expires.\n"
    "# TYPE import_tls_not_after_timestamp gauge\n"
)


def main(h: Host, argv: list[str]) -> int:
    arg = argv[0] if argv else ""
    if arg in ("-h", "--help"):
        h.write_out(__doc__ or "")
        return 0
    if arg:
        raise Die(f"unknown option: {arg}")

    n = Node.load(h)

    prom = f"{n.metrics_dir}/import_certs.prom"
    service_secrets = f"{n.secrets_dir}/import-service"

    # Read without interpolation, as deploy-import.py does, so a node whose
    # settings are still placeholders is read the same as one that runs.
    services = h.run(
        "docker",
        "compose",
        "--project-directory",
        h.files.path(f"{n.node_dir}/apps"),
        "-p",
        "filone-apps",
        "config",
        "--no-interpolate",
        "--services",
        stderr=PASS,
    )
    if not services.ok:
        raise Die(f"could not read the services in nodes/{n.name}/apps/compose.yml")
    if "import-service" not in services.out.split("\n"):
        h.files.remove(prom)
        return 0

    # The series, one per line as "<cert>\t<name>\t<not after>".
    series: list[str] = []

    ca_file = f"{service_secrets}/client-ca.pem"
    if h.files.is_file(ca_file):
        for line in _records(cert_lines(h, ca_file, h.files.read_text(ca_file))):
            fields = _awk_fields(line)
            series.append(f"ca\t{fields[2]}\t{fields[1]}")
    else:
        h.say(f"no {ca_file}; the CA series are left out until deploy-import.py renders it")

    server_file = f"{service_secrets}/server.pem"
    if h.files.is_file(server_file):
        # The first certificate is the service's own; any after it is a chain.
        records = _records(cert_lines(h, server_file, h.files.read_text(server_file)))
        if records:
            fields = _awk_fields(records[0])
            series.append(f"server\t{fields[2]}\t{fields[1]}")
    else:
        h.say(f"no {server_file}; the server series is left out until deploy-import.py renders it")

    # bao dies when there is no token, and in bash its message went to the
    # error output the run then dropped; say it here instead.
    if not h.env.get("BAO_TOKEN") and not h.files.is_nonempty(BAO_TOKEN_FILE):
        raise Die(f"no OpenBao token at {BAO_TOKEN_FILE}; run provision-platform.py first")

    serials = _list_serials(n)

    allowed = f",{n.var('IMPORT_SERVICE_ALLOWED_CLIENTS')},"
    clients: list[str] = []
    for serial in serials:
        if not serial:
            continue
        cert = openbao.bao(n, "read", "-format=json", f"{PKI_MOUNT}/cert/{serial}", stderr=PASS)
        if not cert.ok:
            raise Die(f"could not read certificate {serial} from OpenBao's {PKI_MOUNT}")
        try:
            documents = list(_json_documents(cert.stdout))
            revoked = "\n".join(
                _tostring(_or(_index(_index(d, "data"), "revocation_time"), 0)) for d in documents
            )
        except (ValueError, TypeError):
            raise Die(
                f"could not read certificate {serial} from OpenBao's {PKI_MOUNT} as JSON"
            ) from None
        if revoked != "0":
            continue
        pem = "".join(_tostring(_index(_index(d, "data"), "certificate")) + "\n" for d in documents)
        for line in _records(cert_lines(h, f"{PKI_MOUNT}/cert/{serial}", pem)):
            not_before, not_after, cn = _read_fields(line)
            if f",{cn}," in allowed:
                clients.append(f"{cn}\t{not_before}\t{not_after}")

    # The newest certificate per name: the latest notBefore, then the latest
    # notAfter. (sort -t TAB -k1,1 -k2,2nr -k3,3nr, then the first per name.)
    newest: dict[str, str] = {}
    for line in sorted(clients, key=_newest_first):
        fields = _awk_fields(line)
        newest.setdefault(fields[0], f"client\t{fields[0]}\t{fields[2]}")
    series.extend(newest.values())

    # Written aside and moved, as deploy.prom is, so a scrape never reads half
    # a file. The family is declared once, here, and in no other file.
    h.files.write(prom, HELP + render_series(series), 0o644)
    return 0


def _list_serials(n: Node) -> list[str]:
    """The serials in the PKI store, or none when the engine is not there yet.

    With -format=json the CLI answers a LIST with nothing under the path,
    mount or no mount, by printing {} and exiting 2: there is no client to
    report either way. A token whose policy does not cover the path is refused
    with a 403 whether or not the mount exists, so reading the CA, which needs
    no token, tells those apart: a missing mount answers "No value found", or a
    403 to a token with no policy for it, and a mounted engine answers. A
    missing mount is skipped; a mounted engine the host token may not list
    fails the run, as does anything else, such as a sealed or unreachable
    OpenBao.
    """
    h = n.h
    listed = openbao.bao(n, "list", "-format=json", f"{PKI_MOUNT}/certs")
    if listed.ok:
        try:
            text = "".join(
                _tostring(item) + "\n"
                for document in _json_documents(listed.stdout)
                for item in _iterate(document)
            )
        except (ValueError, TypeError):
            raise Die(f"could not read the list of {PKI_MOUNT} certificates as JSON") from None
        return _records(text)
    if _is_empty_object(listed.stdout):
        h.say(
            f"OpenBao's {PKI_MOUNT} holds no certificates, or is not mounted yet;"
            " the client series are left out"
        )
        return []
    if "Code: 403" not in listed.stderr:
        h.err.write(listed.stderr)
        raise Die(f"could not list the certificates in OpenBao's {PKI_MOUNT}")
    ca = openbao.bao(n, "read", "-format=json", f"{PKI_MOUNT}/cert/ca", stdout="devnull")
    if ca.ok:
        h.err.write(listed.stderr)
        raise Die(
            f"OpenBao's {PKI_MOUNT} is mounted but the host token may not list its"
            f" certificates; does the host policy cover {PKI_MOUNT}/certs?"
        )
    if "No value found" in ca.stderr or "Code: 403" in ca.stderr:
        h.say(f"OpenBao has no {PKI_MOUNT} engine yet; the client series are left out")
        return []
    h.err.write(listed.stderr + ca.stderr)
    raise Die(f"could not tell whether OpenBao's {PKI_MOUNT} is mounted")


def render_series(series: list[str]) -> str:
    """The samples, sorted, with the earliest expiry for a cert and name that appear twice.

    As `sort -t TAB -k1,1 -k2,2 -k3,3n | awk '!seen[$1 FS $2]++'` wrote them,
    in the C locale's order. The name's backslashes are doubled and its double
    quotes escaped, as mawk's gsub did.
    """
    out = []
    seen: set[tuple[str, str]] = set()
    for line in sorted(series, key=_by_cert_name_expiry):
        fields = _awk_fields(line)
        key = (fields[0], fields[1])
        if key in seen:
            continue
        seen.add(key)
        name = fields[1].replace("\\", "\\\\").replace('"', '\\"')
        out.append(
            f'import_tls_not_after_timestamp{{cert="{fields[0]}",name="{name}"}} {fields[2]}\n'
        )
    return "".join(out)


# --- Certificates ------------------------------------------------------------------


def cert_lines(h: Host, label: str, text: str) -> str:
    """One line per certificate in PEM text: notBefore and notAfter as Unix time,
    then the common name, tab-separated. Anything in the text that is not a
    certificate is skipped. label names the source in a failure.
    """
    out = []
    block = ""
    in_cert = False
    for line in _records(text):
        if line == BEGIN:
            in_cert = True
            block = line + "\n"
        elif line == END:
            if not in_cert:
                continue
            in_cert = False
            block += line + "\n"
            out.append(_cert_line(h, label, block))
        elif in_cert:
            block += line + "\n"
    return "".join(out)


def _cert_line(h: Host, label: str, block: str) -> str:
    # bash handed the block over in a here-string, which adds a newline.
    pem = block + "\n"
    dates = h.run("openssl", "x509", "-noout", "-startdate", "-enddate", input=pem, stderr=PASS)
    if not dates.ok:
        raise Die(f"could not read a certificate in {label}")
    subject = h.run(
        "openssl", "x509", "-noout", "-subject", "-nameopt", "RFC2253", input=pem, stderr=PASS
    )
    if not subject.ok:
        raise Die(f"could not read a certificate's subject in {label}")
    cn = common_name(subject.out)
    # openssl prints "Jun  3 00:00:00 2027 GMT", always in English and UTC.
    try:
        times = [
            parse_openssl_date(re.sub(r"^not(Before|After)=", "", line, count=1))
            for line in dates.out.split("\n")
        ]
    except ValueError:
        raise Die(f"could not read a certificate's dates in {label}") from None
    first = str(times[0]) if times else "null"
    second = str(times[1]) if len(times) > 1 else "null"
    return f"{first}\t{second}\t{cn}\n"


def common_name(subject: str) -> str:
    """The CN in `openssl x509 -subject -nameopt RFC2253` output, else all of it.

    sed -n -E -e 's/^subject= ?//' -e 's/^(.*,)?CN=([^,]*).*/\\2/p', per line.
    """
    found = []
    for raw in subject.split("\n"):
        line = re.sub(r"^subject= ?", "", raw, count=1)
        match = re.match(r"(.*,)?CN=([^,]*)", line)
        if match:
            found.append(match.group(2))
    cn = "\n".join(found).rstrip("\n")
    return cn or subject


_MONTHS = {
    name: number
    for number, name in enumerate(
        ("jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"),
        start=1,
    )
}
_FULL_MONTHS = {
    "january": 1,
    "february": 2,
    "march": 3,
    "april": 4,
    "june": 6,
    "july": 7,
    "august": 8,
    "september": 9,
    "october": 10,
    "november": 11,
    "december": 12,
}

_DATE = re.compile(
    r"\s*([A-Za-z]+)\s*(\d{1,2})\s*(\d{1,2})\s*:\s*(\d{1,2})\s*:\s*(\d{1,2})\s*(\d{1,4})\s*GMT\s*"
)


def parse_openssl_date(text: str) -> int:
    """A date as openssl prints it, "Jun  3 00:00:00 2027 GMT", as Unix time.

    What jq's strptime("%b %d %H:%M:%S %Y GMT") | mktime read: an English
    month name, short or long, in any case, whatever the locale.
    """
    match = _DATE.fullmatch(text)
    if not match:
        raise ValueError(f"date {text!r} does not match format")
    month_name, day, hour, minute, second, year = match.groups()
    month = _MONTHS.get(month_name.lower()) or _FULL_MONTHS.get(month_name.lower())
    if (
        month is None
        or not 1 <= int(day) <= 31
        or int(hour) > 23
        or int(minute) > 59
        or int(second) > 61
    ):
        raise ValueError(f"date {text!r} does not match format")
    return calendar.timegm((int(year), month, int(day), int(hour), int(minute), int(second)))


# --- What bash's text tools did ----------------------------------------------------


def _records(text: str) -> list[str]:
    """Lines as `while IFS= read -r line || [ -n "$line" ]` and awk read them."""
    lines = text.split("\n")
    if lines[-1] == "":
        lines.pop()
    return lines


def _awk_fields(line: str) -> list[str]:
    """awk -F '\\t' fields $1 to $3, empty where the line has fewer."""
    fields = line.split("\t")
    return [*fields, "", ""][:3] if len(fields) < 3 else fields


def _read_fields(line: str) -> tuple[str, str, str]:
    """IFS=$'\\t' read -r a b c: tabs are IFS whitespace, so runs of them are one
    separator and leading and trailing ones go; c takes the rest of the line.
    """
    parts = re.split(r"\t+", line.strip("\t"), maxsplit=2)
    parts += [""] * (3 - len(parts))
    return parts[0], parts[1], parts[2]


def _number(field: str) -> Decimal:
    """A field as sort -n reads it: a leading number, or 0."""
    match = re.match(r"[ \t]*(-?)(\d*)(?:\.(\d*))?", field)
    assert match is not None
    sign, whole, fraction = match.groups()
    if not whole and not fraction:
        return Decimal(0)
    return Decimal(f"{sign}{whole or 0}.{fraction or 0}")


def _newest_first(line: str) -> tuple[str, Decimal, Decimal, str]:
    fields = _awk_fields(line)
    return (fields[0], -_number(fields[1]), -_number(fields[2]), line)


def _by_cert_name_expiry(line: str) -> tuple[str, str, Decimal, str]:
    fields = _awk_fields(line)
    return (fields[0], fields[1], _number(fields[2]), line)


# --- What jq did -------------------------------------------------------------------


def _json_documents(text: str) -> Iterator[Any]:
    """Every JSON value in text, one after another, as jq reads its input."""
    decoder = json.JSONDecoder()
    position = 0
    while True:
        while position < len(text) and text[position] in " \t\n\r":
            position += 1
        if position >= len(text):
            return
        value, position = decoder.raw_decode(text, position)
        yield value


def _is_empty_object(text: str) -> bool:
    """Whether `jq -c . <<<text` printed exactly {}."""
    try:
        documents = list(_json_documents(text))
    except ValueError:
        return False
    return len(documents) == 1 and documents[0] == {} and isinstance(documents[0], dict)


def _index(value: Any, key: str) -> Any:
    """jq's .key: null on null, an error on anything but an object."""
    if value is None:
        return None
    if isinstance(value, dict):
        return value.get(key)
    raise TypeError(f'cannot index {type(value).__name__} with "{key}"')


def _iterate(value: Any) -> list[Any]:
    """jq's .[]"""
    if isinstance(value, list):
        return value
    if isinstance(value, dict):
        return list(value.values())
    raise TypeError(f"cannot iterate over {type(value).__name__}")


def _or(value: Any, default: Any) -> Any:
    """jq's //"""
    return default if value is None or value is False else value


def _tostring(value: Any) -> str:
    """A value as jq -r prints it: a string as it is, else its JSON."""
    if isinstance(value, str):
        return value
    if value is None:
        return "null"
    if isinstance(value, bool):
        return "true" if value else "false"
    if isinstance(value, (int, float)):
        return repr(value)
    return json.dumps(value, ensure_ascii=False, separators=(",", ":")).replace("\x7f", "\\u007f")
