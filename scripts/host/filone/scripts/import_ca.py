"""The import service's capture CA: the CA its mutual TLS trusts for the capture
boxes' client certificates, and that signs its own server certificate. It
lives in the PKI engine of this node's OpenBao, so its key is generated there
and never leaves.

Run by an operator in an SSM session. Every subcommand checks what OpenBao
returned with `openssl verify -x509_strict` and prints the subject, issuer
and expiry of each certificate, never a key or a token but the one init mints.
A certificate that runs out within 30 days gets a warning, and so does a CA
with less than 210 days left, since from then on it can no longer issue a
180-day certificate.

  init            Root token on stdin. Enables the PKI mount, generates the
                  CA (EC P-256, two years) unless it exists, writes the server
                  and client roles, the issuer policy and the host policy's
                  read lines, and mints the issuer token, printed once for
                  1Password and never stored here. Earlier issuer tokens are
                  revoked. Safe to re-run, which is also how the issuer token
                  is replaced.
  sign <name> [csr-file]
                  Issuer token on stdin, then the box's CSR on stdin unless a
                  file is named. <name> must be in
                  IMPORT_SERVICE_ALLOWED_CLIENTS. Prints the box's
                  certificate, valid 180 days.
  server --ip <address>
                  Root token on stdin. Issues the service's certificate for
                  the appliance's address, valid 180 days, and writes it and
                  its key to filone/import-service tls_cert and tls_key.
  trust [--with-old]
                  Under the host token. Sets filone/import-service client_ca
                  to this CA, or with --with-old to this CA and the one in
                  filone/import-ca ca_cert, for the switch from that CA.

A token on stdin is its first line, or is asked for without echo when stdin
is a terminal. Every subcommand reads stdin before it runs anything through
`docker exec -i`, which would otherwise swallow it. The next deploy-import.py
renders what server and trust wrote.

Usage:
  scripts/host/import-ca.py init
  scripts/host/import-ca.py sign <name> [csr-file]
  scripts/host/import-ca.py server --ip <address>
  scripts/host/import-ca.py trust [--with-old]
"""

from __future__ import annotations

import contextlib
import ipaddress
import json
import os
import re
import sys
import tempfile
from collections.abc import Generator
from typing import Any, TextIO

from filone import openbao
from filone.node import BAO_MOUNT, IMPORT_CA_ISSUER_POLICY, IMPORT_PKI_MOUNT, Node
from filone.system import (
    CAPTURE,
    DEVNULL,
    ENCODING,
    ERRORS,
    PASS,
    STDOUT,
    Die,
    Host,
    Result,
    Stream,
)

PKI = IMPORT_PKI_MOUNT
CA_COMMON_NAME = "import-service capture CA"
# Two years. The mount's max-lease-ttl is raised to match, since a mount caps
# what it issues at its own maximum.
CA_TTL = "17520h"
# 180 days, for the box certificates and the service's.
LEAF_TTL = "4320h"
# The issuer token's period. OpenBao caps a period at the token store's maximum
# TTL, 32 days unless raised, so the token lapses 32 days after it was minted or
# last used: every sign renews it, and init mints a replacement.
ISSUER_PERIOD = "768h"
SERVER_COMMON_NAME = "import-service"
# In the node's KV mount.
SERVICE_PATH = "import-service"
OLD_CA_PATH = "import-ca"
# 30 days, in seconds, for openssl x509 -checkend.
WARN_SECONDS = "2592000"
# 210 days: a CA with less left than a leaf's 180 days and the 30-day warning
# refuses to issue one, since leaf_not_after_behavior is err.
CA_WARN_SECONDS = "18144000"

BEGIN = "-----BEGIN CERTIFICATE-----"
PASTE_ROOT = "  Paste this node's root token from 1Password. It is not echoed here."
NEXT = "Next: scripts/host/deploy-import.py renders it and recreates the service."
DEFAULT_PROG = "scripts/host/import-ca.py"


def prog() -> str:
    """$0: how the operator ran the script, or its usual path where it was not run directly."""
    if os.path.basename(sys.argv[0]) == "import-ca.py":
        return sys.argv[0]
    return DEFAULT_PROG


def usage() -> str:
    return __doc__ or ""


# --- stdin ---------------------------------------------------------------------
# Read from sys.stdin, looked up at each call so a test can replace it. Bytes
# are read as they came, with no newline translation, as bash reads them.


def _stdin() -> TextIO:
    return sys.stdin


def _is_tty() -> bool:
    """[ -t 0 ]"""
    stdin = _stdin()
    try:
        return stdin.isatty()
    except (AttributeError, ValueError):
        return False


def _read_line() -> str:
    """`IFS= read -r line`: up to the first newline, kept as it is, without the newline."""
    stdin = _stdin()
    raw = getattr(stdin, "buffer", None)
    line = raw.readline().decode(ENCODING, ERRORS) if raw is not None else stdin.readline()
    return line.removesuffix("\n")


def _read_rest() -> str:
    """$(cat): the rest of stdin, trailing newlines removed."""
    stdin = _stdin()
    raw = getattr(stdin, "buffer", None)
    text = raw.read().decode(ENCODING, ERRORS) if raw is not None else stdin.read()
    return text.rstrip("\n")


def read_token(h: Host, label: str) -> str:
    """A token: the first line of stdin, or a prompt without echo on a terminal.

    Returned rather than printed, so callers keep it in a variable and never
    echo it.
    """
    if _is_tty():
        token = openbao.read_secret(h, f"{label}: ")
        h.warn("")
    else:
        token = _read_line()
    if not token:
        raise Die(f"no {label} given")
    return token


# --- Helpers -------------------------------------------------------------------


@contextlib.contextmanager
def _stdout_to_stderr(h: Host) -> Generator[None]:
    """`... >&2` around a helper that says what it did on stdout."""
    saved = h.out
    h.out = h.err
    try:
        yield
    finally:
        h.out = saved


def json_data_field(h: Host, response: str, field: str) -> str | None:
    """One field of the JSON object's "data", or None after saying why on stderr.

    The bash version's python3 one-liner exited with "the response carries no
    data.<field>" when the field was missing or empty, and with a traceback
    where the response was not such an object at all.
    """
    try:
        document: Any = json.loads(response)
        value = (document.get("data") or {}).get(field)
    except (ValueError, AttributeError, TypeError):
        return None
    if not value:
        h.warn(f"the response carries no data.{field}")
        return None
    if not isinstance(value, str):
        return None
    return value.rstrip("\n")


def _auth_field(created: str, key: str) -> str | None:
    """json.load(stdin)["auth"][key], printed, as $(...) saw it; None where python3 failed."""
    try:
        document: Any = json.loads(created)
        value = document["auth"][key]
    except (ValueError, KeyError, TypeError, IndexError):
        return None
    return f"{value}".rstrip("\n")


class Work:
    """The script's scratch directory, $WORK: certificates only, never a key or a token."""

    def __init__(self, h: Host) -> None:
        self.h = h
        parent = h.env.get("TMPDIR") or "/tmp"
        real = tempfile.mkdtemp(prefix="import-ca.", dir=h.files.path(parent))
        self.dir = f"{parent.rstrip('/')}/{os.path.basename(real)}"

    def __call__(self, name: str) -> str:
        """A file in it, as the node names it."""
        return f"{self.dir}/{name}"

    def real(self, name: str) -> str:
        """A file in it, as a command's argument."""
        return self.h.files.path(self(name))

    def remove(self) -> None:
        self.h.files.remove_tree(self.dir)


def openssl(
    h: Host, *args: str, input: str | None = None, stdout: Stream = CAPTURE, stderr: Stream = PASS
) -> Result:
    """openssl, its errors on stderr unless the caller drops them."""
    return h.run("openssl", *args, input=input, stdout=stdout, stderr=stderr)


def summarise(h: Host, work: Work, pem: str) -> None:
    """The subject, issuer and expiry of each certificate in a PEM file, and a
    warning for any that runs out within 30 days, or for a CA within 210 days.
    """
    directory = work("summary")
    h.files.remove_tree(directory)
    h.files.make_dirs(directory)
    # awk: from each BEGIN line on, into the next numbered file.
    count = 0
    parts: dict[int, list[str]] = {}
    for line in _lines(h.files.read_text(pem)):
        if BEGIN in line:
            count += 1
        if count:
            parts.setdefault(count, []).append(line + "\n")
    for number, lines in parts.items():
        h.files.write(f"{directory}/{number}.pem", "".join(lines))
    # The glob "$dir"/*.pem: sorted as names, and left as it is when it matches nothing.
    names = [name for name in h.files.listdir(directory) if name.endswith(".pem")] or ["*.pem"]
    for name in names:
        cert = h.files.path(f"{directory}/{name}")
        shown = openssl(h, "x509", "-in", cert, "-noout", "-subject", "-issuer", "-enddate")
        h.err.write("".join(f"  {line}" for line in shown.stdout.splitlines(keepends=True)))
        if not shown.ok:
            # set -e and pipefail stopped the script on the pipeline.
            raise Die(f"openssl x509 -in {cert} failed (exit {shown.status})", shown.status)
        if not openssl(
            h, "x509", "-in", cert, "-noout", "-checkend", WARN_SECONDS, stdout=DEVNULL
        ).ok:
            h.warn("  WARNING: this certificate expires within 30 days")
        elif (
            "CA:TRUE"
            in openssl(
                h, "x509", "-in", cert, "-noout", "-ext", "basicConstraints", stderr=DEVNULL
            ).stdout
            and not openssl(
                h, "x509", "-in", cert, "-noout", "-checkend", CA_WARN_SECONDS, stdout=DEVNULL
            ).ok
        ):
            h.warn(
                "  WARNING: this CA expires within 210 days; it can no longer issue 180-day"
                " certificates, so replace it"
            )


def _lines(text: str) -> list[str]:
    """Lines as awk reads them: a final line without a newline still counts."""
    lines = text.split("\n")
    if lines and lines[-1] == "":
        lines.pop()
    return lines


def fetch_ca(n: Node, work: Work) -> None:
    """The CA's certificate, read under the host token (or whatever BAO_TOKEN the
    caller exported), into ca.pem, and checked as a strict self-signed CA.
    """
    h = n.h
    result = openbao.bao(n, "read", "-field=certificate", f"{PKI}/cert/ca", stderr=PASS)
    if not result.ok:
        raise Die(f"could not read the capture CA from {PKI}/cert/ca; run '{prog()} init' first")
    h.files.write(work("ca.pem"), f"{result.out}\n")
    if not openssl(
        h, "verify", "-x509_strict", "-CAfile", work.real("ca.pem"), work.real("ca.pem"),
        stdout=DEVNULL,
    ).ok:  # fmt: skip
        raise Die(f"the capture CA in {PKI} fails strict verification")


def verify_leaf(h: Host, work: Work, purpose: str, cert: str) -> None:
    """Check a leaf the CA issued: strict verification for the purpose given, and
    the extended key usage the purpose names, which Python's TLS checks.
    """
    usage = {
        "sslserver": "TLS Web Server Authentication",
        "sslclient": "TLS Web Client Authentication",
    }[purpose]
    path = h.files.path(cert)
    if not openssl(
        h, "verify", "-x509_strict", "-purpose", purpose, "-CAfile", work.real("ca.pem"), path,
        stdout=DEVNULL,
    ).ok:  # fmt: skip
        raise Die(
            "the certificate OpenBao returned fails strict verification against the capture CA"
        )
    extensions = openssl(
        h, "x509", "-in", path, "-noout", "-ext", "extendedKeyUsage", stderr=DEVNULL
    )
    if usage not in extensions.stdout:
        raise Die(f"the certificate OpenBao returned lacks the extended key usage '{usage}'")


def require_unsealed(n: Node) -> None:
    if not openbao.bao_is_unsealed(n):
        raise Die("OpenBao is sealed; run provision-platform.py first")


# --- init ----------------------------------------------------------------------


def cmd_init(n: Node, work: Work, args: list[str]) -> None:
    h = n.h
    if args:
        raise Die("init takes no arguments")
    h.warn(f"=== import capture CA: init ({n.name}) ===")
    if _is_tty():
        h.warn(PASTE_ROOT)
    # Exported, as bash exported it, so the policy writes run under it too.
    h.env["BAO_TOKEN"] = read_token(h, "root token")
    try:
        _init(n, work)
    finally:
        h.env.pop("BAO_TOKEN", None)
    with _stdout_to_stderr(h):
        openbao.request_openbao_snapshot(n)


def _init(n: Node, work: Work) -> None:
    h = n.h
    require_unsealed(n)

    if openbao.bao(n, "read", f"sys/mounts/{PKI}", stdout=DEVNULL, stderr=DEVNULL).ok:
        h.warn(f"  PKI mount {PKI} already enabled")
    else:
        if not openbao.bao(
            n, "secrets", "enable", f"-path={PKI}", "pki", stdout=DEVNULL, stderr=PASS
        ).ok:
            raise Die(f"could not enable the PKI mount {PKI}")
        h.warn(f"  PKI mount {PKI} enabled")
    if not openbao.bao(
        n, "secrets", "tune", f"-max-lease-ttl={CA_TTL}", PKI, stdout=DEVNULL, stderr=PASS
    ).ok:
        raise Die(f"could not raise {PKI}'s max-lease-ttl to {CA_TTL}")

    # Generated only where there is none, since a second root would orphan every
    # certificate the first one signed. OpenBao answers a mount without a CA with
    # "no default issuer"; anything else is a failure to stop on.
    read = openbao.bao(n, "read", "-field=certificate", f"{PKI}/cert/ca", stderr=STDOUT)
    if read.ok:
        h.warn("  CA already exists; keeping it")
    elif "no default issuer" in read.out:
        # Its output is kept for a failure: on success OpenBao adds a warning
        # about AIA URLs, which nothing here publishes.
        generated = openbao.bao(
            n,
            "write",
            f"{PKI}/root/generate/internal",
            f"common_name={CA_COMMON_NAME}",
            "key_type=ec",
            "key_bits=256",
            f"ttl={CA_TTL}",
            "issuer_name=capture-ca",
            stderr=STDOUT,
        )
        if not generated.ok:
            raise Die(f"could not generate the capture CA in {PKI}: {generated.out}")
        h.warn("  CA generated inside OpenBao")
    else:
        raise Die(f"could not read {PKI}/cert/ca: {read.out}")

    # A leaf that would outlive the CA is refused rather than cut short. patch,
    # because a write to an issuer resets every field it does not name.
    if not openbao.bao(
        n, "patch", f"{PKI}/issuer/default", "leaf_not_after_behavior=err",
        stdout=DEVNULL, stderr=PASS,
    ).ok:  # fmt: skip
        raise Die(f"could not set leaf_not_after_behavior on {PKI}'s issuer")

    # The service's certificate: server auth only, its fixed common name and the
    # appliance's IP addresses.
    if not openbao.bao(
        n,
        "write",
        f"{PKI}/roles/server",
        "key_type=ec",
        "key_bits=256",
        f"ttl={LEAF_TTL}",
        f"max_ttl={LEAF_TTL}",
        f"allowed_domains={SERVER_COMMON_NAME}",
        "allow_bare_domains=true",
        "allow_subdomains=false",
        "allow_glob_domains=false",
        "allow_localhost=false",
        "allow_ip_sans=true",
        "server_flag=true",
        "client_flag=false",
        "key_usage=DigitalSignature",
        stdout=DEVNULL,
        stderr=PASS,
    ).ok:
        raise Die("could not write the server role")

    # A box's certificate: client auth only, a capture-* common name taken from
    # the request rather than the CSR, and no names from the CSR at all.
    if not openbao.bao(
        n,
        "write",
        f"{PKI}/roles/client",
        "key_type=ec",
        "key_bits=256",
        f"ttl={LEAF_TTL}",
        f"max_ttl={LEAF_TTL}",
        "allowed_domains=capture-*",
        "allow_glob_domains=true",
        "allow_bare_domains=true",
        "allow_subdomains=false",
        "allow_localhost=false",
        "allow_ip_sans=false",
        "enforce_hostnames=false",
        "use_csr_common_name=false",
        "use_csr_sans=false",
        "server_flag=false",
        "client_flag=true",
        "key_usage=DigitalSignature",
        stdout=DEVNULL,
        stderr=PASS,
    ).ok:
        raise Die("could not write the client role")

    openbao.write_import_ca_issuer_policy(n)
    openbao.write_host_policy(n)
    h.warn(f"  roles, {IMPORT_CA_ISSUER_POLICY} policy and filone-host read lines written")

    created = openbao.bao(
        n,
        "token",
        "create",
        f"-policy={IMPORT_CA_ISSUER_POLICY}",
        "-orphan",
        f"-period={ISSUER_PERIOD}",
        "-display-name=import-ca-issuer",
        "-format=json",
        stderr=PASS,
    )
    if not created.ok:
        raise Die("could not mint the issuer token")
    token = _auth_field(created.stdout, "client_token")
    if token is None:
        raise Die("the token response carries no client_token")
    accessor = _auth_field(created.stdout, "accessor")
    if accessor is None:
        raise Die("the token response carries no accessor")
    del created
    # Printed as soon as it is the only one, so a failure below cannot lose it.
    revoke_other_issuer_tokens(n, accessor)
    h.warn("")
    h.warn(f"Issuer token (accessor {accessor}). Store it in 1Password now; it is not shown again:")
    h.say(token)
    del token
    h.warn("")

    fetch_ca(n, work)
    h.warn("  capture CA:")
    summarise(h, work, work("ca.pem"))
    openbao.mark_openbao_written(n)


def revoke_other_issuer_tokens(n: Node, keep: str) -> None:
    """Revoke every issuer token but the one just minted, so a re-run of init
    replaces the token rather than adding one. By accessor, so no other token's
    value is ever read.
    """
    h = n.h
    listed = openbao.bao(n, "list", "-format=json", "auth/token/accessors", stderr=PASS)
    try:
        if not listed.ok:
            raise ValueError
        accessors = "\n".join(json.loads(listed.stdout))
    except (ValueError, TypeError):
        raise Die("could not list token accessors") from None
    for accessor in accessors.split("\n"):
        if not accessor or accessor == keep:
            continue
        lookup = openbao.bao(
            n, "token", "lookup", "-accessor", "-format=json", accessor, stderr=DEVNULL
        )
        if not lookup.ok:
            continue
        try:
            document: Any = json.loads(lookup.stdout)
            policies = " ".join(document["data"].get("policies") or [])
        except (ValueError, KeyError, TypeError, AttributeError):
            continue
        if f" {IMPORT_CA_ISSUER_POLICY} " not in f" {policies} ":
            continue
        if not openbao.bao(
            n, "token", "revoke", "-accessor", accessor, stdout=DEVNULL, stderr=PASS
        ).ok:
            raise Die(f"could not revoke the earlier issuer token {accessor}")
        h.warn(f"  earlier issuer token {accessor} revoked")


# --- sign ----------------------------------------------------------------------

NAME_PATTERN = re.compile(r"capture-[A-Za-z0-9-]+", re.ASCII)
COMMON_NAME_LINE = re.compile(r" *commonName *= *")


def cmd_sign(n: Node, work: Work, args: list[str]) -> None:
    h = n.h
    name = args[0] if args else ""
    csr_file = args[1] if len(args) > 1 else ""
    if not name or len(args) > 2:
        raise Die(f"usage: {prog()} sign <name> [csr-file]")
    # Before the list lookup, so a name holding a comma cannot match two entries.
    if not NAME_PATTERN.fullmatch(name):
        raise Die(f"{name} does not match capture-[A-Za-z0-9-]+, the names the client role signs")
    allowed = n.var("IMPORT_SERVICE_ALLOWED_CLIENTS")
    if f",{name}," not in f",{allowed},":
        raise Die(
            f"{name} is not in IMPORT_SERVICE_ALLOWED_CLIENTS ({allowed or 'empty'});\n"
            "       add it to node.env first, since the service refuses any other name"
        )
    if csr_file and not h.files.is_readable(csr_file):
        raise Die(f"cannot read {csr_file}")

    issuer = read_token(h, "issuer token")
    if csr_file:
        csr = h.files.read_text(csr_file).rstrip("\n")
    else:
        if _is_tty():
            h.warn("  Paste the CSR, then Ctrl-D.")
        csr = _read_rest()
    if not openssl(
        h, "req", "-noout", "-verify", input=f"{csr}\n", stdout=DEVNULL, stderr=DEVNULL
    ).ok:
        raise Die("that is not a CSR openssl can verify")
    require_unsealed(n)

    # The CA under the host token: the issuer token can sign and nothing else.
    fetch_ca(n, work)

    # The name goes in the request: the role ignores the CSR's subject and names.
    response = openbao.bao(
        n,
        "write",
        "-format=json",
        f"{PKI}/sign/client",
        f"common_name={name}",
        f"ttl={LEAF_TTL}",
        "csr=-",
        token=issuer,
        input=f"{csr}\n",
        stderr=PASS,
    )
    if not response.ok:
        raise Die(f"OpenBao refused to sign the CSR for {name}")
    cert = json_data_field(h, response.stdout, "certificate")
    if cert is None:
        raise Die("OpenBao's answer carries no certificate")
    box = work("box.pem")
    h.files.write(box, f"{cert}\n")
    verify_leaf(h, work, "sslclient", box)
    subject = openssl(
        h, "x509", "-in", work.real("box.pem"), "-noout", "-subject", "-nameopt", "multiline"
    )
    names = []
    for line in subject.stdout.splitlines():
        match = COMMON_NAME_LINE.match(line)
        if match:
            names.append(line[match.end() :])
    if "\n".join(names).rstrip("\n") != name:
        raise Die(f"the certificate OpenBao returned does not name {name}")

    # Each use keeps the token alive for another period.
    if not openbao.bao(n, "token", "renew", token=issuer, stdout=DEVNULL, stderr=DEVNULL).ok:
        h.warn("  WARNING: could not renew the issuer token")
    del issuer

    openbao.mark_openbao_written(n)
    with _stdout_to_stderr(h):
        openbao.request_openbao_snapshot(n)
    h.warn(f"  certificate for {name}:")
    summarise(h, work, box)
    h.write_out(h.files.read_text(box))


# --- server --------------------------------------------------------------------


def cmd_server(n: Node, work: Work, args: list[str]) -> None:
    h = n.h
    ip = ""
    rest = list(args)
    while rest:
        if rest[0] == "--ip":
            if len(rest) < 2:
                raise Die("--ip needs an address")
            ip = rest[1]
            rest = rest[2:]
        else:
            raise Die(f"usage: {prog()} server --ip <address>")
    if not ip:
        raise Die(f"usage: {prog()} server --ip <address>")
    # The same check the bash version ran in python3, refusing an IPv4 address
    # with a leading-zero octet.
    try:
        ipaddress.ip_address(ip)
    except ValueError:
        raise Die(f"{ip} is not an IP address") from None

    if _is_tty():
        h.warn(PASTE_ROOT)
    h.env["BAO_TOKEN"] = read_token(h, "root token")
    try:
        _server(n, work, ip)
    finally:
        h.env.pop("BAO_TOKEN", None)
    with _stdout_to_stderr(h):
        openbao.request_openbao_snapshot(n)

    h.warn("  server certificate:")
    summarise(h, work, work("server.pem"))
    h.warn(NEXT)


def _server(n: Node, work: Work, ip: str) -> None:
    h = n.h
    require_unsealed(n)
    fetch_ca(n, work)

    response = openbao.bao(
        n,
        "write",
        "-format=json",
        f"{PKI}/issue/server",
        f"common_name={SERVER_COMMON_NAME}",
        f"ip_sans={ip}",
        f"ttl={LEAF_TTL}",
        stderr=PASS,
    )
    if not response.ok:
        raise Die("OpenBao refused to issue the server certificate")
    cert = json_data_field(h, response.stdout, "certificate")
    if cert is None:
        raise Die("no certificate in the answer")
    issuing_ca = json_data_field(h, response.stdout, "issuing_ca")
    if issuing_ca is None:
        raise Die("no issuing_ca in the answer")
    key = json_data_field(h, response.stdout, "private_key")
    if key is None:
        raise Die("no private_key in the answer")
    del response

    server = work("server.pem")
    h.files.write(server, f"{cert}\n")
    verify_leaf(h, work, "sslserver", server)
    # By the output rather than the exit code, which older openssl leaves 0 on
    # a mismatch.
    checked = openssl(
        h, "x509", "-in", work.real("server.pem"), "-noout", "-checkip", ip, stderr=DEVNULL
    )
    if "does match" not in checked.stdout:
        raise Die(f"the server certificate does not carry {ip}")

    # The certificate with its chain, as the service reads it.
    with _stdout_to_stderr(h):
        openbao.bao_write_fields(
            n, SERVICE_PATH, "tls_cert", f"{cert}\n{issuing_ca}", "tls_key", key
        )
    del key, cert, issuing_ca


# --- trust ---------------------------------------------------------------------


def cmd_trust(n: Node, work: Work, args: list[str]) -> None:
    h = n.h
    # Only the first argument is looked at, as the bash case statement did.
    first = args[0] if args else ""
    if first == "":
        with_old = False
    elif first == "--with-old":
        with_old = True
    else:
        raise Die(f"usage: {prog()} trust [--with-old]")
    require_unsealed(n)
    fetch_ca(n, work)
    client_ca = work("client-ca.pem")
    h.files.write(client_ca, h.files.read_bytes(work("ca.pem")))

    if with_old:
        old = openbao.bao_get(n, OLD_CA_PATH, "ca_cert")
        h.files.write(work("old-ca.pem"), f"{old}\n")
        old_print = openssl(
            h, "x509", "-in", work.real("old-ca.pem"), "-noout", "-fingerprint", "-sha256"
        )
        new_print = openssl(
            h, "x509", "-in", work.real("ca.pem"), "-noout", "-fingerprint", "-sha256"
        )
        if old_print.stdout == new_print.stdout:
            raise Die(f"{BAO_MOUNT}/{OLD_CA_PATH}#ca_cert is this CA already")
        # The boxes already hold certificates under it, so a CA that fails the
        # strict check is still trusted; the warning says to replace it soon.
        if not openssl(
            h, "verify", "-x509_strict", "-CAfile", work.real("old-ca.pem"),
            work.real("old-ca.pem"), stdout=DEVNULL, stderr=DEVNULL,
        ).ok:  # fmt: skip
            h.warn("  WARNING: the old CA fails strict verification")
        h.files.append(client_ca, h.files.read_text(work("old-ca.pem")))

        # Boxes reinstalled during the switch verify the service, strictly,
        # against both CAs while it still presents its current certificate, so
        # that certificate must pass that check before any box is reinstalled.
        live = openbao.bao(
            n, "kv", "get", f"-mount={BAO_MOUNT}", "-field=tls_cert", SERVICE_PATH, stderr=DEVNULL
        )
        if live.ok and live.out:
            count = 0
            first_cert = []
            for line in _lines(f"{live.out}\n"):
                if BEGIN in line:
                    count += 1
                if count == 1:
                    first_cert.append(line + "\n")
            h.files.write(work("live-server.pem"), "".join(first_cert))
            if not openssl(
                h, "verify", "-x509_strict", "-purpose", "sslserver", "-CAfile",
                work.real("client-ca.pem"), work.real("live-server.pem"),
                stdout=DEVNULL, stderr=DEVNULL,
            ).ok:  # fmt: skip
                h.warn(
                    "  WARNING: the service's current certificate fails strict verification"
                    " against these CAs; a reinstalled box on Python 3.13 will refuse it, so"
                    " reissue it under the old CA before reinstalling any box"
                )

    with _stdout_to_stderr(h):
        openbao.bao_replace_fields(
            n, SERVICE_PATH, "client_ca", h.files.read_text(client_ca).rstrip("\n")
        )
        openbao.request_openbao_snapshot(n)
    h.warn("  client_ca now trusts:")
    summarise(h, work, client_ca)
    h.warn(NEXT)


# --- main ----------------------------------------------------------------------

COMMANDS = {"init": cmd_init, "sign": cmd_sign, "server": cmd_server, "trust": cmd_trust}


def main(h: Host, argv: list[str]) -> int:
    command = argv[0] if argv else ""
    args = argv[1:]
    if command in ("-h", "--help"):
        h.write_out(usage())
        return 0
    if command not in COMMANDS:
        h.err.write(usage())
        return 2

    n = Node.load(h)
    work = Work(h)
    try:
        COMMANDS[command](n, work, args)
    finally:
        work.remove()
    return 0
