"""The rest of lib.sh: rendering, compose, change detection, Caddy and Alloy,
Piri, the apps, health, backups, metrics and the status document.
"""

from __future__ import annotations

from filone.system import Host

# --- Containers ----------------------------------------------------------------


def container_exists(h: Host, name: str) -> int:
    """0 when the container exists, 1 when Docker says there is none, 2 when it did not answer.

    Typed, so an image or network of the same name does not count. A caller
    that has to act on a container can tell a missing one from a daemon it
    could not reach.
    """
    result = h.run("docker", "inspect", "--type", "container", name, stdout="devnull")
    if result.ok:
        return 0
    if "No such container" in result.stderr:
        return 1
    return 2


def container_running(h: Host, name: str) -> bool:
    result = h.run("docker", "inspect", "-f", "{{.State.Running}}", name, stderr="devnull")
    return result.ok and result.out == "true"
