"""Reading the KEY=value files bash used to source.

/etc/fil-one/node.conf, a node's node.env and the VPN's vpn.conf were read
with `.`, which runs whatever the file holds. These files only ever assign
plain values, so this reads exactly that and refuses any line that would make
bash do something else: an expansion, a command substitution, a second word.
A line refused here names the file and the line, so the fix is plain.

What it accepts, with the value bash would assign:

    NAME=value          value, up to the end of the line
    NAME=               the empty string
    NAME='value'        value, taken literally
    NAME="value"        value, with no $, ` or \\ inside
    export NAME=value   the same; the export is implied anyway
    # comment           nothing, as are blank lines

A later assignment to the same name wins, as it does in bash.
"""

from __future__ import annotations

import re

_NAME = re.compile(r"[A-Za-z_][A-Za-z0-9_]*")
# What bash assigns as it stands: no quoting, expansion, redirection or
# separator. Glob and brace characters are literal in an assignment.
_PLAIN = re.compile(r"[^\s'\"`$\\;&|<>()]*")


class EnvFileError(ValueError):
    pass


def parse(text: str, source: str) -> dict[str, str]:
    values: dict[str, str] = {}
    for number, raw in enumerate(text.split("\n"), start=1):
        line = raw.strip()
        if not line or line.startswith("#"):
            continue
        if line.startswith("export "):
            line = line[len("export ") :].lstrip()
        name, equals, value = line.partition("=")
        if not equals or not _NAME.fullmatch(name):
            raise EnvFileError(f"{source}:{number} is not a NAME=value line")
        values[name] = _value(value, source, number)
    return values


def _value(value: str, source: str, number: int) -> str:
    if len(value) >= 2 and value[0] == value[-1] == "'" and "'" not in value[1:-1]:
        return value[1:-1]
    if (
        len(value) >= 2
        and value[0] == value[-1] == '"'
        and not any(c in value[1:-1] for c in '"$`\\')
    ):
        return value[1:-1]
    # A trailing comment after a blank, which bash drops.
    if " #" in value or "\t#" in value:
        value = re.split(r"[ \t]#", value, maxsplit=1)[0].rstrip()
    if _PLAIN.fullmatch(value) and not value.startswith("~"):
        return value
    raise EnvFileError(
        f"{source}:{number} holds a value bash would expand or split; "
        "quote it with single quotes or remove the special characters"
    )
