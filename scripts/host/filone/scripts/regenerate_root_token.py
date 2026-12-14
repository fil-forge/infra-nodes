"""Generate a new root token for this node's OpenBao from its recovery key, when
no valid root token exists. docs/runbook/replace-openbao-root-token.md says
when to run it.

OpenBao 2.6 serves root generation only to an authenticated caller, so this
runs as the host token, whose filone-host policy allows the attempt. Only the
recovery key completes it. Paste it from 1Password, or from central's copy.

It refuses to run while an attempt it did not start is in progress: whoever
started that attempt chose its one-time password, and a recovery key given to
it would hand them the new root token.

Prints the new root token once. Store it in 1Password and at central, together
with the unchanged recovery key.

Usage:
  scripts/host/regenerate-root-token.py
"""

from __future__ import annotations

import json
import signal
from collections.abc import Generator
from contextlib import contextmanager, suppress
from typing import Any

from filone import openbao
from filone.node import BAO_CONTAINER, BAO_TOKEN_FILE, Node
from filone.system import DEVNULL, PASS, Die, Host, Result, Stream

STATUS_REFUSED = (
    "could not read the root generation status. A host\n"
    "     token minted before its policy allowed root generation is refused; only\n"
    "     provision-host-token.py, which takes a root token, grants it."
)
ALREADY_STARTED = (
    "a root generation attempt is already in\n"
    "     progress, and this script did not start it. Do not give it the recovery key.\n"
    "     Find out who started it before cancelling it with\n"
    "     'bao operator generate-root -cancel'."
)


def jq_raw(h: Host, text: str, key: str, or_empty: bool = False) -> tuple[int, str]:
    """`jq -r .<key>` of text, or `jq -r '.<key> // empty'` with or_empty: (status, $(...)).

    No input gives no output, as jq does. Input that is not one JSON document,
    or not an object or null, fails, with a message on stderr where jq printed
    its own: status 2 for unreadable input and 5 for the wrong type, as jq's.
    """
    if not text.strip():
        return 0, ""
    try:
        document: Any = json.loads(text)
    except ValueError as error:
        h.warn(f"jq: error (at <stdin>): {error}")
        return 2, ""
    if document is None:
        value: Any = None
    elif isinstance(document, dict):
        value = document.get(key)
    else:
        h.warn(f'jq: error (at <stdin>): Cannot index {type(document).__name__} with "{key}"')
        return 5, ""
    if value is None or value is False:
        return 0, "" if or_empty else json.dumps(value)
    if isinstance(value, str):
        return 0, value.rstrip("\n")
    return 0, json.dumps(value, indent=2, ensure_ascii=False)


@contextmanager
def _interrupted_on_term_and_hup() -> Generator[None]:
    """trap 'exit 130' INT TERM HUP: TERM and HUP raise KeyboardInterrupt, as INT does.

    So the cleanup in main's finally runs on all three, as bash's EXIT trap
    did, and the entry point exits 130. Left alone where signals cannot be
    set, off the main thread.
    """

    def interrupt(signum: int, frame: object) -> None:
        raise KeyboardInterrupt

    saved: dict[int, Any] = {}
    for signum in (signal.SIGTERM, signal.SIGHUP):
        with suppress(ValueError):
            saved[signum] = signal.signal(signum, interrupt)
    try:
        yield
    finally:
        for signum, handler in saved.items():
            signal.signal(signum, handler)


def main(h: Host, argv: list[str], reader: openbao.SecretReader | None = None) -> int:
    """reader reads the recovery key; openbao.read_secret, the terminal, by default."""
    # ${1:-}: only the first argument is looked at, as in bash.
    arg = argv[0] if argv else ""
    if arg in ("-h", "--help"):
        h.write_out(__doc__ or "")
        return 0
    if arg:
        raise Die(f"unknown option: {arg}")

    n = Node.load(h)

    if not openbao.bao_is_unsealed(n):
        raise Die("OpenBao is sealed; root generation needs it unsealed")
    if not h.files.is_readable(BAO_TOKEN_FILE):
        raise Die(f"no host token at {BAO_TOKEN_FILE}")

    # $(cat ...): every call below runs as the host token, by name in docker's
    # environment.
    host_token = h.files.read_text(BAO_TOKEN_FILE).rstrip("\n")

    def gen(
        *args: str, input: str | None = None, stdout: Stream = "capture", stderr: Stream = PASS
    ) -> Result:
        # stdin is /dev/null where no input is given, as `</dev/null` made it.
        return openbao.bao_in(
            n,
            BAO_CONTAINER,
            "operator",
            "generate-root",
            *args,
            token=host_token,
            input=input,
            stdout=stdout,
            stderr=stderr,
        )

    h.say(f"=== regenerate root token ({n.name}) ===", "")

    status = gen("-status", "-format=json")
    if not status.ok:
        raise Die(STATUS_REFUSED)
    # jq's failure inside `[ "$(...)" = false ]` stopped nothing; its empty
    # output then failed the comparison.
    if jq_raw(h, status.out, "started")[1] != "false":
        raise Die(ALREADY_STARTED)

    otp_result = gen("-generate-otp")
    if not otp_result.ok:
        # set -e, before the trap below was set: nothing to cancel.
        return otp_result.status
    otp = otp_result.out

    # Cancel this script's own attempt unless it completes, so a wrong key or
    # an interrupted run leaves nothing in progress. Armed before -init, which
    # may start the attempt even when its output never arrives.
    completed = False
    try:
        with _interrupted_on_term_and_hup():
            init = gen("-init", f"-otp={otp}", "-format=json")
            # set -o pipefail: jq's status where it failed, else -init's.
            jq_status, nonce = jq_raw(h, init.out, "nonce")
            if jq_status or not init.ok:
                return jq_status or init.status
            if not nonce:
                raise Die("OpenBao started no attempt")

            h.say("  Paste this node's recovery key. It is not echoed here.")
            recovery_key = (reader or openbao.read_secret)(h, "recovery key: ")
            h.say("")
            if not recovery_key:
                raise Die("no recovery key given")

            # The key reaches OpenBao on stdin and is never an argument of any
            # process.
            answer = gen(f"-nonce={nonce}", "-format=json", "-", input=recovery_key)
            del recovery_key
            jq_status, encoded = jq_raw(h, answer.out, "encoded_token", or_empty=True)
            if jq_status or not answer.ok:
                return jq_status or answer.status
            if not encoded:
                raise Die(
                    "OpenBao returned no token; check that the key is this node's recovery key"
                )
            completed = True
    finally:
        if not completed:
            gen("-cancel", stdout=DEVNULL, stderr=DEVNULL)
    openbao.mark_openbao_written(n)

    h.say("", "  New root token, shown once:", "")
    decoded = gen("-decode=-", f"-otp={otp}", input=encoded, stdout=PASS)
    if not decoded.ok:
        return decoded.status
    h.say(
        "",
        "",
        "  Store it in 1Password, replacing the lost one, and at central with the",
        "  unchanged recovery key: 'make store-appliance-root-credentials' in",
        "  infra-central. Then clear this terminal's scrollback.",
        "",
    )
    openbao.request_openbao_snapshot(n)
    return 0
