"""report-import-certs.py: the import service's certificate expiries as import_certs.prom.

The port of report-import-certs.test.sh, case for case. A fake docker answers
`compose config` with the services in a list, and `bao list` and `bao read`
from a dict of certificate records, as OpenBao 2.6 does with -format=json. The
certificates are real ones, made once for these tests with fixed dates. A fake
openssl answers for each of them what the real one prints, which
test_fake_openssl_answers_as_openssl_does checks against the real openssl.

EC P-256, made with `openssl x509 -not_before ... -not_after ...`. The CN and
validity of each, and notAfter as Unix time:

  newca      import-ca-2026   2026-12-01 to 2028-12-01   1859241600
  oldca      import-ca        2025-11-01 to 2027-06-01   1811808000
  server     import-service   2026-12-01 to 2027-05-31   1811721600
  c1old      capture-1        2026-06-01 to 2026-12-01   1796083200
  c1new      capture-1        2026-12-05 to 2027-06-03   1811980800
  c2         capture-2        2026-12-02 to 2027-05-31T12:00   1811764800
  c2revoked  capture-2        2026-12-10 to 2027-06-08   (revoked in the store)
  c9         capture-9        2026-12-02 to 2027-01-01   (not allow-listed)
"""

from __future__ import annotations

import json
import os
import re
import shutil

import pytest
from fakes import Call, FakeRunner, MountedFiles, make_host, write_node

from filone.scripts import report_import_certs
from filone.system import Die, Result, SubprocessRunner

CONTROL = "/mnt/data/fil-one/control"
METRICS = f"{CONTROL}/state/metrics"
PROM = f"{METRICS}/import_certs.prom"
SECRETS = "/run/fil-one/secrets/import-service"
NODE_ENV = (
    "FILONE_NODE=testnode\nSTAGE=test\nREGION_LABEL=test-1\n"
    "FILONE_CONTROL_DIR=/mnt/data/fil-one/control\n"
    "IMPORT_SERVICE_ALLOWED_CLIENTS=capture-1,capture-2\n"
)

# --- Certificates ------------------------------------------------------------------

PEM_NEWCA = """\
-----BEGIN CERTIFICATE-----
MIIBQzCB6aADAgECAgIBhDAKBggqhkjOPQQDAjAZMRcwFQYDVQQDDA5pbXBvcnQt
Y2EtMjAyNjAeFw0yNjEyMDEwMDAwMDBaFw0yODEyMDEwMDAwMDBaMBkxFzAVBgNV
BAMMDmltcG9ydC1jYS0yMDI2MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEBQek
EoUmqIL1fKm0LbgDV6SBrWApV6vWld+BaU4hPjO5ovn7qX71wHf8FYR/lPqkUq2U
Yq+lHoZKfFni1bNXaqMhMB8wHQYDVR0OBBYEFPepdNmGWapa5xB0XvlZyK7o0uNd
MAoGCCqGSM49BAMCA0kAMEYCIQDV7xfJjjlzeR+qfdEFyVUhf7qkyxvkcXXvsXNT
BMAG1QIhALvCf9kv3B/ToGEH+EKFcYXuK/nfEQ7LMtVpDm/VIFUR
-----END CERTIFICATE-----
"""

PEM_OLDCA = """\
-----BEGIN CERTIFICATE-----
MIIBOjCB4KADAgECAgMCEWEwCgYIKoZIzj0EAwIwFDESMBAGA1UEAwwJaW1wb3J0
LWNhMB4XDTI1MTEwMTAwMDAwMFoXDTI3MDYwMTAwMDAwMFowFDESMBAGA1UEAwwJ
aW1wb3J0LWNhMFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEjgmBu8016PoQ6NGV
oyfWymKHub09i8Nc/gBzEWF6ugBshyQIxnRfBtW3aAgnrAagL/YjbRcuaGITO+P5
YS10HKMhMB8wHQYDVR0OBBYEFDOArWImtxLCa6Fbs8yEU6Jq3q9nMAoGCCqGSM49
BAMCA0kAMEYCIQDRD+KYSX/thxTdH716Fryb4fN/zFvOqWEcz1zLea6+kAIhAPG7
ScQmT6EEBLiN1DY4Z9Y2DQXScp2m3S789fcCY0s7
-----END CERTIFICATE-----
"""

PEM_SERVER = """\
-----BEGIN CERTIFICATE-----
MIIBYzCCAQqgAwIBAgICOZMwCgYIKoZIzj0EAwIwGTEXMBUGA1UEAwwOaW1wb3J0
LWNhLTIwMjYwHhcNMjYxMjAxMDAwMDAwWhcNMjcwNTMxMDAwMDAwWjAZMRcwFQYD
VQQDDA5pbXBvcnQtc2VydmljZTBZMBMGByqGSM49AgEGCCqGSM49AwEHA0IABC8a
GNfbXmNlx7DnW7Ib7AOuE+KjwURn9kJsDpfXbhRcbcyTkUzAPk4KCUgNnpBtTQ++
lYRfQ11GebqVZUdgkfejQjBAMB0GA1UdDgQWBBST26yR+8Sh3O4iNfikOEfIo6ZK
pzAfBgNVHSMEGDAWgBT3qXTZhlmqWucQdF75Wciu6NLjXTAKBggqhkjOPQQDAgNH
ADBEAiAOyakGfBZj1xGrTuWaVAhvnKiQbdCreduZV4CXE8vyIgIgYCESOVUU0Dlk
ztgSg1SfUO5QA+nHe6cxiKinVVHZflU=
-----END CERTIFICATE-----
"""

PEM_C1OLD = """\
-----BEGIN CERTIFICATE-----
MIIBYDCCAQagAwIBAgIDAWUmMAoGCCqGSM49BAMCMBkxFzAVBgNVBAMMDmltcG9y
dC1jYS0yMDI2MB4XDTI2MDYwMTAwMDAwMFoXDTI2MTIwMTAwMDAwMFowFDESMBAG
A1UEAwwJY2FwdHVyZS0xMFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEYBInb6oT
ZIs+36GyThdGfBeVniUXme0ajtuX6MwyfjVZlErXlDxiocURmPWsOaZAMyQLs+U/
8YGUaZkF1kM446NCMEAwHQYDVR0OBBYEFFclh5Br1IUGUuk2jpBpwwfrCuLIMB8G
A1UdIwQYMBaAFPepdNmGWapa5xB0XvlZyK7o0uNdMAoGCCqGSM49BAMCA0gAMEUC
IBuYFH7sAXAS5l2ROIZYnZMegUjzfwvo8IOdmfcG7D9oAiEA9EBddWfoxMWUpock
c45xzAksIJNcR/+o5OLDO72wa/A=
-----END CERTIFICATE-----
"""

PEM_C1NEW = """\
-----BEGIN CERTIFICATE-----
MIIBYTCCAQagAwIBAgIDAVeYMAoGCCqGSM49BAMCMBkxFzAVBgNVBAMMDmltcG9y
dC1jYS0yMDI2MB4XDTI2MTIwNTAwMDAwMFoXDTI3MDYwMzAwMDAwMFowFDESMBAG
A1UEAwwJY2FwdHVyZS0xMFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEigmAV0KX
CkbSin4tvMqwE4cc16/fNwSc+8lixMtmRJNXe+E7xH9aekeU5j77D+zPe3hKE83i
agW6VbBXiVBk9KNCMEAwHQYDVR0OBBYEFNRV+gpTxn6gMBTnTwppSorqUa23MB8G
A1UdIwQYMBaAFPepdNmGWapa5xB0XvlZyK7o0uNdMAoGCCqGSM49BAMCA0kAMEYC
IQDb6bHxjmh1atVbVDoCJe/Yt9XhJS/lGyFm7kZqhPtPswIhAOJdjGXOluAU8i8R
hqjZfghLfqgtifxTyslMNbUFFdfK
-----END CERTIFICATE-----
"""

PEM_C2 = """\
-----BEGIN CERTIFICATE-----
MIIBXzCCAQWgAwIBAgICMAIwCgYIKoZIzj0EAwIwGTEXMBUGA1UEAwwOaW1wb3J0
LWNhLTIwMjYwHhcNMjYxMjAyMDAwMDAwWhcNMjcwNTMxMTIwMDAwWjAUMRIwEAYD
VQQDDAljYXB0dXJlLTIwWTATBgcqhkjOPQIBBggqhkjOPQMBBwNCAASl+0/NgiBy
KJf822juyUwbNXSNEx8oFvUiCcAZW1NDisFLt0Ee5ixxOkmHZl4wEXSIdV5iPg9l
kk3SkIel2atfo0IwQDAdBgNVHQ4EFgQUTJQvHOA+nOCIW5nxmpsn6DFo4Y0wHwYD
VR0jBBgwFoAU96l02YZZqlrnEHRe+VnIrujS410wCgYIKoZIzj0EAwIDSAAwRQIh
AIMtU1sUTjx3M+mduQFWXt1LYrY37MW8/FzHvkvglK8gAiBlFT/FmMJ7rKnz60cc
VzJibqyocnArjL25ZRXuoiglgQ==
-----END CERTIFICATE-----
"""

PEM_C2REVOKED = """\
-----BEGIN CERTIFICATE-----
MIIBXzCCAQWgAwIBAgICRJkwCgYIKoZIzj0EAwIwGTEXMBUGA1UEAwwOaW1wb3J0
LWNhLTIwMjYwHhcNMjYxMjEwMDAwMDAwWhcNMjcwNjA4MDAwMDAwWjAUMRIwEAYD
VQQDDAljYXB0dXJlLTIwWTATBgcqhkjOPQIBBggqhkjOPQMBBwNCAAQCn4kte3tE
UoW1lvAtCab0aOJiW+8R39NHTV1Kwa6U96S9MxCsxI3dRdUDRQJdTP+t88mIZrqV
a68zHuD/eT45o0IwQDAdBgNVHQ4EFgQUazNrzGRueAG97yuBtLSAwThUacYwHwYD
VR0jBBgwFoAU96l02YZZqlrnEHRe+VnIrujS410wCgYIKoZIzj0EAwIDSAAwRQIh
AMJ8FkEvEMTQDL4k0+B8xpEcUqCtNXxRY/SaJPsm4xKiAiBQUJr3p9ZtBTk8D0Ua
eU1er3jQJulr6Qa/8NAmtfz/OQ==
-----END CERTIFICATE-----
"""

PEM_C9 = """\
-----BEGIN CERTIFICATE-----
MIIBYDCCAQagAwIBAgIDAjUTMAoGCCqGSM49BAMCMBkxFzAVBgNVBAMMDmltcG9y
dC1jYS0yMDI2MB4XDTI2MTIwMjAwMDAwMFoXDTI3MDEwMTAwMDAwMFowFDESMBAG
A1UEAwwJY2FwdHVyZS05MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEoVBgzt4r
QfhHebahWae1ddLs1nY34A+zq5hQpfLFBRvwdC7T0FtluJr2U7+olUViS/rtbXXc
rV7/52wg6s3zAKNCMEAwHQYDVR0OBBYEFOA2Npno4Ez45HJhohvjRyf9Eg2HMB8G
A1UdIwQYMBaAFPepdNmGWapa5xB0XvlZyK7o0uNdMAoGCCqGSM49BAMCA0gAMEUC
IFy5UYlV4i2OyUkOvt5/C4wh6RjGZLFGDQSvLpqlU52LAiEAyCT/DIloCKzfOX6Q
Uye7yGx8T4ZoKFrhHtINxzWK7T0=
-----END CERTIFICATE-----
"""

# What `openssl x509 -noout -startdate -enddate` and `-subject -nameopt RFC2253`
# print for each.
OPENSSL = {
    PEM_NEWCA: ("Dec  1 00:00:00 2026 GMT", "Dec  1 00:00:00 2028 GMT", "import-ca-2026"),
    PEM_OLDCA: ("Nov  1 00:00:00 2025 GMT", "Jun  1 00:00:00 2027 GMT", "import-ca"),
    PEM_SERVER: ("Dec  1 00:00:00 2026 GMT", "May 31 00:00:00 2027 GMT", "import-service"),
    PEM_C1OLD: ("Jun  1 00:00:00 2026 GMT", "Dec  1 00:00:00 2026 GMT", "capture-1"),
    PEM_C1NEW: ("Dec  5 00:00:00 2026 GMT", "Jun  3 00:00:00 2027 GMT", "capture-1"),
    PEM_C2: ("Dec  2 00:00:00 2026 GMT", "May 31 12:00:00 2027 GMT", "capture-2"),
    PEM_C2REVOKED: ("Dec 10 00:00:00 2026 GMT", "Jun  8 00:00:00 2027 GMT", "capture-2"),
    PEM_C9: ("Dec  2 00:00:00 2026 GMT", "Jan  1 00:00:00 2027 GMT", "capture-9"),
}

LIST_403 = (
    "Error listing import-pki/certs: Error making API request.\n\n"
    "URL: GET http://127.0.0.1:8200/v1/import-pki/certs?list=true\n"
    "Code: 403. Errors:\n\n* permission denied\n"
)
CA_403 = (
    "Error reading import-pki/cert/ca: Error making API request.\n\n"
    "URL: GET http://127.0.0.1:8200/v1/import-pki/cert/ca\n"
    "Code: 403. Errors:\n\n* permission denied\n"
)


# --- Stubs -------------------------------------------------------------------------


class ImportRunner(FakeRunner):
    """docker compose and the bao CLI through docker exec, and openssl.

    services: what compose config lists. pki: serial -> record, as `bao read
    -format=json import-pki/cert/<serial>` prints it. bao_down fails every
    exec as Docker does when the container is gone; no_mount stands for a node
    with no import-pki engine, and list_403 for a host token whose policy does
    not cover it. bao_calls logs each bao command line, as the stub did.
    """

    def __init__(self) -> None:
        super().__init__()
        self.services = ["ingot", "import-service"]
        self.pki: dict[str, str] = {}
        self.bao_down = False
        self.no_mount = False
        self.list_403 = False
        self.bao_calls: list[str] = []

    def cmd_docker(self, call: Call) -> Result:
        args = call.argv[1:]
        if args[0] == "compose":
            return Result(0, "".join(f"{s}\n" for s in self.services))
        assert args[0] == "exec", f"unexpected docker {call.line}"
        if self.bao_down:
            return Result(1, "", "Error response from daemon: container is not running\n")
        bao = list(args[args.index("bao") + 1 :])
        self.bao_calls.append(" ".join(bao))
        path = bao[-1]
        if bao[0] == "list" and path == "import-pki/certs":
            if self.list_403:
                return Result(2, "", LIST_403)
            if self.no_mount or not self.pki:
                return Result(2, "{}\n")
            return Result(0, json.dumps(sorted(self.pki), indent=2) + "\n")
        if bao[0] == "read" and path == "import-pki/cert/ca":
            if self.no_mount:
                if self.list_403:
                    return Result(2, "", CA_403)
                return Result(2, "", "No value found at import-pki/cert/ca\n")
            return Result(0, '{"data": {"certificate": "", "revocation_time": 0}}\n')
        if bao[0] == "read" and path.startswith("import-pki/cert/"):
            record = self.pki.get(path.rsplit("/", 1)[-1])
            if record is None:
                return Result(2, "", f"No value found at {path}\n")
            return Result(0, record)
        return Result(2, "", f"unexpected bao {' '.join(bao)}\n")

    def cmd_openssl(self, call: Call) -> Result:
        pem = (call.input or "").rstrip("\n") + "\n"
        if pem not in OPENSSL:
            return Result(1, "", "Could not read certificate from <stdin>\n")
        not_before, not_after, cn = OPENSSL[pem]
        if "-subject" in call.argv:
            return Result(0, f"subject=CN={cn}\n")
        return Result(0, f"notBefore={not_before}\nnotAfter={not_after}\n")


# --- Fixtures ----------------------------------------------------------------------


class Case:
    def __init__(self, root: str) -> None:
        self.files = MountedFiles(root)
        write_node(self.files, node_env=NODE_ENV)
        self.files.make_dirs(CONTROL)
        self.files.make_dirs(SECRETS)
        self.files.write("/etc/fil-one/bao-token", "host-token\n", 0o600)
        self.runner = ImportRunner()
        self.env = {"PATH": "/usr/bin:/bin"}
        self.status = 0
        self.output = ""

    def store_cert(self, serial: str, pem: str, revoked: int = 0) -> None:
        """Put a certificate in the PKI store, revoked at the given time if any."""
        self.runner.pki[serial] = (
            json.dumps(
                {
                    "data": {
                        "certificate": pem,
                        "revocation_time": revoked,
                        "revocation_time_rfc3339": "",
                    }
                }
            )
            + "\n"
        )

    def full_store(self) -> None:
        """A store whose engine signed its CA, the server certificate and a few
        clients, one of them twice and one revoked.
        """
        self.store_cert("01", PEM_NEWCA)
        self.store_cert("02", PEM_SERVER)
        self.store_cert("03", PEM_C1OLD)
        self.store_cert("04", PEM_C1NEW)
        self.store_cert("05", PEM_C2)
        self.store_cert("06", PEM_C2REVOKED, 1765400000)
        self.store_cert("07", PEM_C9)

    def render_ca(self, *pems: str) -> None:
        self.files.write(f"{SECRETS}/client-ca.pem", "".join(pems))

    def render_server(self, pem: str) -> None:
        self.files.write(f"{SECRETS}/server.pem", pem)

    def run(self, *argv: str) -> None:
        h, output = make_host(self.files.root, runner=self.runner, files=self.files, env=self.env)
        try:
            self.status = report_import_certs.main(h, list(argv))
        except Die as error:
            output.write(f"ERROR: {error.message}\n")
            self.status = error.status
        self.output = output.getvalue()

    # --- Checks ------------------------------------------------------------

    def prom(self) -> str | None:
        return self.files.read_text(PROM) if self.files.is_file(PROM) else None

    def has_line(self, line: str) -> bool:
        prom = self.prom()
        return prom is not None and line in prom.split("\n")

    def lacks(self, text: str) -> bool:
        prom = self.prom()
        return prom is not None and text not in prom

    def samples(self) -> int:
        prom = self.prom() or ""
        return sum(1 for line in prom.split("\n")[:-1] if not line.startswith("#"))

    def no_temp_files(self) -> bool:
        return not [
            name
            for name in self.files.listdir(METRICS)
            if name.startswith(".") and self.files.is_file(f"{METRICS}/{name}")
        ]

    def well_formed(self) -> bool:
        """One HELP and one TYPE line, and every sample a gauge with labels."""
        prom = self.prom()
        if prom is None:
            return False
        lines = prom.split("\n")[:-1]
        if sum(line.startswith("# HELP import_tls_not_after_timestamp ") for line in lines) != 1:
            return False
        if lines.count("# TYPE import_tls_not_after_timestamp gauge") != 1:
            return False
        sample = r'import_tls_not_after_timestamp\{cert="(ca|server|client)",name="[^"]*"\} [0-9]+'
        return all(line.startswith("#") or re.fullmatch(sample, line) for line in lines)


@pytest.fixture
def case(tmp_path) -> Case:
    return Case(str(tmp_path))


# --- Cases -------------------------------------------------------------------------


@pytest.mark.skipif(shutil.which("openssl") is None, reason="needs openssl")
def test_fake_openssl_answers_as_openssl_does():
    runner = SubprocessRunner()
    for pem, (not_before, not_after, cn) in OPENSSL.items():
        dates = runner.run("openssl", "x509", "-noout", "-startdate", "-enddate", input=pem + "\n")
        assert dates.stdout == f"notBefore={not_before}\nnotAfter={not_after}\n", cn
        subject = runner.run(
            "openssl", "x509", "-noout", "-subject", "-nameopt", "RFC2253", input=pem + "\n"
        )
        assert subject.stdout == f"subject=CN={cn}\n", cn


def test_both_cas_trusted_every_client_signed(case):
    case.render_ca(PEM_NEWCA, PEM_OLDCA)
    case.render_server(PEM_SERVER)
    case.full_store()
    case.run()
    assert case.status == 0, "succeeds"
    assert case.files.mode(PROM) == 0o644, "writes import_certs.prom readable by Alloy"
    assert case.well_formed(), "the file parses as one family"
    assert case.has_line(
        'import_tls_not_after_timestamp{cert="ca",name="import-ca-2026"} 1859241600'
    ), "reports the new CA"
    assert case.has_line('import_tls_not_after_timestamp{cert="ca",name="import-ca"} 1811808000'), (
        "reports the old CA alongside it"
    )
    assert case.has_line(
        'import_tls_not_after_timestamp{cert="server",name="import-service"} 1811721600'
    ), "reports the server certificate"
    assert case.has_line(
        'import_tls_not_after_timestamp{cert="client",name="capture-1"} 1811980800'
    ), "reports a client's newest certificate"
    assert case.has_line(
        'import_tls_not_after_timestamp{cert="client",name="capture-2"} 1811764800'
    ), "skips a revoked certificate"
    assert case.lacks("capture-9"), "leaves out a name the service does not allow"
    assert case.lacks('cert="client",name="import'), (
        "leaves out the store's CA and server certificates as clients"
    )
    assert case.samples() == 5, "reports nothing else"
    assert "list -format=json import-pki/certs" in case.runner.bao_calls, (
        "lists the certificates in the store"
    )
    assert "read -format=json import-pki/cert/04" in case.runner.bao_calls, "reads each certificate"
    assert case.no_temp_files(), "leaves no temporary file behind"


def test_two_certificates_with_one_name_in_the_bundle(case):
    case.render_ca(PEM_C1OLD, PEM_C1NEW)
    case.render_server(PEM_SERVER)
    case.run()
    assert case.status == 0, "succeeds"
    assert case.has_line('import_tls_not_after_timestamp{cert="ca",name="capture-1"} 1796083200'), (
        "reports the earlier expiry"
    )
    assert case.samples() == 2, "and only that"


def test_a_german_locale(case):
    """A hand run over SSH brings the caller's locale, which bash's jq had to be kept from."""
    case.render_ca(PEM_NEWCA)
    case.render_server(PEM_SERVER)
    case.full_store()
    case.env["LC_ALL"] = "de_DE.UTF-8"
    case.run()
    assert case.status == 0, "succeeds"
    assert case.has_line(
        'import_tls_not_after_timestamp{cert="server",name="import-service"} 1811721600'
    ), "reads the dates all the same"


def test_host_policy_covers_the_engine_which_is_not_mounted_yet(case):
    case.render_ca(PEM_OLDCA)
    case.render_server(PEM_SERVER)
    case.runner.no_mount = True
    case.run()
    assert case.status == 0, "succeeds"
    assert (
        "holds no certificates, or is not mounted yet; the client series are left out"
        in case.output
    ), "says the client series are left out"
    assert case.has_line('import_tls_not_after_timestamp{cert="ca",name="import-ca"} 1811808000'), (
        "still reports the CA"
    )
    assert case.has_line(
        'import_tls_not_after_timestamp{cert="server",name="import-service"} 1811721600'
    ), "still reports the server"
    assert case.lacks('cert="client"'), "reports no client"
    assert case.well_formed(), "the file parses as one family"


def test_neither_the_engine_nor_the_host_policy_for_it_yet(case):
    case.render_ca(PEM_OLDCA)
    case.render_server(PEM_SERVER)
    case.runner.no_mount = True
    case.runner.list_403 = True
    case.run()
    assert case.status == 0, "succeeds"
    assert "no import-pki engine yet; the client series are left out" in case.output, (
        "says the client series are left out"
    )
    assert "read -format=json import-pki/cert/ca" in case.runner.bao_calls, (
        "asks for the engine's CA to tell"
    )
    assert case.lacks('cert="client"'), "reports no client"
    assert case.has_line(
        'import_tls_not_after_timestamp{cert="server",name="import-service"} 1811721600'
    ), "still reports the server"


def test_engine_mounted_host_token_may_not_list_it(case):
    case.render_ca(PEM_NEWCA)
    case.render_server(PEM_SERVER)
    case.full_store()
    case.run()
    previous = case.prom() or "no first report\n"
    case.runner.list_403 = True
    case.run()
    assert case.status != 0, "exits non-zero"
    assert "mounted but the host token may not list its certificates" in case.output, (
        "says the host token could not list it"
    )
    assert "Code: 403" in case.output, "passes on OpenBao's answer"
    assert case.prom() == previous, "leaves the last report in place"
    assert case.no_temp_files(), "leaves no temporary file behind"


def test_openbao_unreachable(case):
    case.render_ca(PEM_NEWCA)
    case.render_server(PEM_SERVER)
    case.full_store()
    case.run()
    previous = case.prom() or "no first report\n"
    case.runner.bao_down = True
    case.run()
    assert case.status != 0, "exits non-zero"
    assert "could not list the certificates in OpenBao's import-pki" in case.output, (
        "says it could not list the store"
    )
    assert "container is not running" in case.output, "passes on Docker's answer"
    assert case.prom() == previous, "leaves the last report in place"
    assert case.no_temp_files(), "leaves no temporary file behind"


def test_secrets_not_rendered_yet(case):
    case.full_store()
    case.run()
    assert case.status == 0, "succeeds"
    assert "client-ca.pem; the CA series are left out" in case.output, (
        "says the CA bundle is missing"
    )
    assert "server.pem; the server series is left out" in case.output, (
        "says the server certificate is missing"
    )
    assert case.has_line(
        'import_tls_not_after_timestamp{cert="client",name="capture-1"} 1811980800'
    ), "still reports the clients"
    assert case.samples() == 2, "reports no CA or server"


def test_node_without_the_import_service(case):
    case.render_ca(PEM_NEWCA)
    case.render_server(PEM_SERVER)
    case.full_store()
    case.run()
    case.runner.services = ["ingot", "piri-0"]
    case.runner.bao_calls.clear()
    case.run()
    assert case.status == 0, "succeeds"
    assert not os.path.lexists(case.files.path(PROM)), "removes the report an earlier run wrote"
    assert not case.runner.bao_calls, "never asks OpenBao"


def test_no_host_token(case):
    case.render_ca(PEM_NEWCA)
    case.render_server(PEM_SERVER)
    case.full_store()
    case.files.remove("/etc/fil-one/bao-token")
    case.run()
    assert case.status != 0, "exits non-zero"
    assert "no OpenBao token" in case.output, "says there is no token"
    assert not os.path.lexists(case.files.path(PROM)), "writes nothing"


def test_control_volume_not_mounted(case):
    case.render_server(PEM_SERVER)
    case.files.unmounted.add(CONTROL)
    case.run()
    assert case.status != 0, "exits non-zero"
    assert "control volume is not mounted" in case.output, "says the control volume is not mounted"
    assert not os.path.lexists(case.files.path(PROM)), "writes nothing"


def test_help_and_unknown_options(case):
    case.run("--help")
    assert case.status == 0, "help succeeds"
    assert "Usage:" in case.output, "help prints the header"
    case.run("--bogus")
    assert case.status != 0, "an unknown option fails"
    assert "unknown option: --bogus" in case.output, "and names it"
