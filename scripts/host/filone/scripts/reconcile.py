"""Make the node match the ref it tracks. Deploy only what changed, and a
project with a container that should be running and is not.

Runs every five minutes from filone-reconcile.timer. This is how a change
reaches a node: merge it, and within five minutes the node is running it.

Deliberately narrow. It updates the checkout, works out which of the two
compose projects the new commits touch, and calls the ordinary deploy scripts.
It creates nothing and prompts for nothing. The one secret it touches is the
node's own host token, which it renews and never prints.

It also deploys the apps when none has succeeded since boot. A reboot empties
the tmpfs that holds their keys and rendered configs, and no Piri or Ingot can
start without them.

And it deploys a project with a container that should be running and is not,
so a container stopped by hand, or removed, comes back within five minutes
whether or not anything was merged. Stopping filone-reconcile.timer is how an
operator keeps one down; docs/RUNBOOK.md says how.

The ref it tracks is FILONE_GIT_REF in /etc/fil-one/node.conf, which is the
only statement of it. Point a node at a feature branch by editing that file.

Reconcile replaces the very files it is executing from. The bash version had
to copy itself to /run and re-exec from the copy, because bash reads a script
as it runs it. Python has compiled every module it needs before the checkout
is touched: everything this script and the helpers it calls use is imported
at the top of this module, so nothing is first imported after `git reset
--hard`. Keep it that way when adding a call.
"""

from __future__ import annotations

import re

# Every module of the checkout this pass calls into, imported here, before the
# checkout is reset under it. See the module docstring.
from filone import import_service, lib, openbao, walg
from filone import node as node_mod
from filone.node import APPS_DEPLOYED_MARKER, BAO_CONTAINER, Node
from filone.system import DEVNULL, PASS, Die, Host, Result, Stream


class _Exit(Exception):
    """Leave with a command's status and no message of our own, as `set -e` did."""

    def __init__(self, status: int) -> None:
        super().__init__(status)
        self.status = status


def _must(result: Result) -> Result:
    if not result.ok:
        raise _Exit(result.status)
    return result


def _git(n: Node, *args: str, stdout: Stream = "capture", stderr: Stream = PASS) -> Result:
    """git -C <checkout> <args>, its stderr passed through as the bash left it."""
    return n.h.run("git", "-C", n.h.files.path(n.checkout), *args, stdout=stdout, stderr=stderr)


def _script(n: Node, name: str) -> str:
    return f"{n.checkout}/scripts/host/{name}"


def _run_script(n: Node, name: str, *args: str) -> Result:
    """Run one of the checkout's host scripts, its output passed through."""
    return n.h.run(_script(n, name), *args, stdout=PASS, stderr=PASS)


def main(h: Host, argv: list[str]) -> int:
    try:
        reconcile(h)
    except _Exit as stop:
        return stop.status
    return 0


def reconcile(h: Host) -> None:
    n = node_mod.load(h)

    ref = n.var("FILONE_GIT_REF") or "main"

    h.say(f"=== reconcile ({n.name}) ===")

    # Before the checkout is touched and until this script exits, so a manual
    # deploy started from a shell reads one revision from end to end. The
    # deploy scripts below take the same lock when they are run on their own.
    node_mod.take_deploy_lock(n)

    # Report Postgres's WAL position first, so that a pass that fails later, in
    # the fetch, a token renewal or a deploy, still measures it. It only reads,
    # warns instead of failing, and bounds both psql and its Docker calls;
    # filone.lib says what it writes and how long each part may take.
    lib.stamp_postgres_wal(n)

    # And the WAL archiver's state, on a node that archives, for the same
    # reason: it only reads and warns (filone/walg.py).
    walg.stamp_postgres_archive(n)

    # --- 1. Update the checkout ---------------------------------------------

    # Refuse to clobber hand edits. The reset below would discard uncommitted
    # changes to tracked files without saying so, and a node someone is
    # debugging on is exactly where that hurts. Untracked files are left alone
    # on purpose.
    if not _git(n, "diff", "--quiet").ok or not _git(n, "diff", "--cached", "--quiet").ok:
        status = _git(n, "status", "--short", "--untracked-files=no")
        h.err.write(status.stdout)
        raise Die(f"{n.checkout} has uncommitted changes to tracked files; not reconciling")

    before = _must(_git(n, "rev-parse", "HEAD")).out
    _must(_git(n, "fetch", "--quiet", "--tags", "--force", "origin", stdout=PASS))
    # origin/<ref> for a branch. A tag or a commit sha has no origin/ prefix,
    # and the fetch above brought both local, so fall back to the bare ref.
    if not _git(n, "reset", "--quiet", "--hard", f"origin/{ref}", stdout=PASS, stderr=DEVNULL).ok:
        _must(_git(n, "reset", "--quiet", "--hard", ref, stdout=PASS))
    after = _must(_git(n, "rev-parse", "HEAD")).out

    if before == after:
        h.say(f"  already at {after[:8]}")
    else:
        h.say(f"  {before[:8]} -> {after[:8]}")

    # --- 2. Reconcile the systemd units -------------------------------------

    node_mod.sync_systemd_units(h, n.checkout)

    # The staging appliance uses the host's Caddy. Its snippet is imported
    # directly from this checkout, so a changed snippet takes effect only after
    # the combined host configuration validates and caddy-guppy reloads.
    if (
        (n.var("FILONE_HOST_CADDY") or "false") == "true"
        and before != after
        and f"nodes/{n.name}/platform/config/caddy/host-caddy.caddy"
        in _changed_files(n, before, after)
    ):
        _must(_run_script(n, "reload-staging-host-caddy.py"))

    # --- 3. Work out what changed -------------------------------------------

    # The shared helpers and the node's own non-secret configuration feed both
    # projects, so a change to either deploys both.
    shared_paths = rf"^scripts/host/|^nodes/{n.name}/node\.env$"

    deploy_platform = _project_is_stale(
        n, "platform", after, rf"{shared_paths}|^nodes/{n.name}/platform/"
    )
    deploy_apps = _project_is_stale(n, "apps", after, rf"{shared_paths}|^nodes/{n.name}/apps/")
    # A reboot empties the tmpfs that holds the rendered secrets, and Docker
    # cannot start a Piri or Ingot without them. No commit changed, so the
    # staleness check above sees nothing to do. The marker lives on the same
    # tmpfs and is written only by an apps deploy that finished healthy.
    if not deploy_apps and not h.files.exists(APPS_DEPLOYED_MARKER):
        h.say("  no apps deploy has succeeded since boot")
        deploy_apps = True
    # A container that should be running and is not: stopped by hand, killed,
    # or removed. No commit changed, so nothing above notices, and Docker's
    # restart policy never starts a container someone stopped. The deploy
    # scripts start it the way they start one on any pass; for a Piri or Ingot
    # that means rendering their keys and config first. Bucket Intelligence's
    # two are deploy-rag.py's.
    if not deploy_platform:
        stopped = lib.stopped_services(n, "platform")
        if stopped:
            _log_stopped(h, "platform", stopped)
            deploy_platform = True
    if not deploy_apps:
        core_services = lib.apps_core_services(n)
        # With no core service, every service is checked, as the bash's
        # unquoted empty list passed none.
        stopped = lib.stopped_services(n, "apps", *core_services)
        if stopped:
            _log_stopped(h, "apps", stopped)
            deploy_apps = True
    # Left by a Bucket Intelligence deploy that did not finish healthy, so the
    # engine is retried without waiting for a commit. With no apps commit to
    # deploy, the retry is deploy-rag.py alone, which never starts, stops or
    # recreates a Piri or Ingot. A full apps deploy runs deploy-rag.py itself.
    retry_rag = False
    if not deploy_apps and h.files.exists(f"{n.state_dir}/rag-retry"):
        h.say("  Bucket Intelligence has a deploy to retry")
        retry_rag = True
    # The same for the import service, whose deploy-import.py never starts,
    # stops or recreates any other container either.
    retry_import = False
    if not deploy_apps and h.files.exists(f"{n.state_dir}/import-retry"):
        h.say("  the import service has a deploy to retry")
        retry_import = True

    # --- 4. Renew the local OpenBao token -----------------------------------

    # Every pass, including a pass that deploys nothing, because a node can go
    # days without a platform commit and the token's period is shorter than
    # that. While OpenBao's container is not running, both renewals are left to
    # the platform deploy this pass makes to start it, which renews once
    # OpenBao is up. A renewal here would fail the pass before that deploy
    # could run.
    if lib.container_running(h, BAO_CONTAINER):
        openbao.renew_bao_token(n)

        # After the host token, so a node that has no region token yet still
        # keeps its host token alive. Every five minutes against a 72h period,
        # which leaves plenty of room: a reconcile stalled for three days is
        # already alarmed through deploy_last_success_timestamp.
        openbao.renew_ingot_regionkey_token(n)

        # WAL-G's config lives on tmpfs, so after a reboot nothing else would
        # put it back until the next platform deploy, and archive_command fails
        # without it. Only on a node that archives. A failure only warns, so it
        # cannot hold up the deploys below.
        walg.refresh_walg_config(n)

    # --- 5. Deploy ----------------------------------------------------------

    # From the checkout, as it now stands. A commit that fixes a deploy script
    # has to take effect on the pass that pulls it: the checkout HEAD has
    # already moved, so a later pass sees nothing to do.
    #
    # A failed platform deploy does not skip the apps. A platform service that
    # is broken until someone steps in, an Alloy with a bad config say, must
    # not keep every Piri and Ingot down with it. Where what failed is
    # something the apps need, OpenBao or Postgres, the apps deploy fails on
    # its own. The pass still fails at the end, so it is retried and stamps no
    # success.
    platform_failed = False
    if deploy_platform:
        h.say("==> deploying platform")
        if not _run_script(n, "deploy-platform.py").ok:
            h.warn("WARNING: the platform deploy failed; deploying the apps anyway")
            platform_failed = True

    if deploy_apps:
        h.say("==> deploying apps")
        _must(_run_script(n, "deploy-apps.py"))
    else:
        # A failure is logged as a warning and leaves the marker for the next
        # pass. It does not fail this one: Piri and Ingot are not involved.
        if retry_rag:
            h.say("==> retrying Bucket Intelligence")
            _run_script(n, "deploy-rag.py")
        if retry_import:
            h.say("==> retrying the import service")
            _run_script(n, "deploy-import.py")

    if not (deploy_platform or deploy_apps or retry_rag or retry_import):
        h.say("  nothing to deploy")

    # An import replica whose healthcheck fails keeps running, out of the load
    # balancer's rotation, and Docker's restart policy acts only on a process
    # that exits. Every pass that did not run deploy-import.py, which does the
    # same itself, restarts each unhealthy replica alone, with no commit or
    # retry marker needed. Only with IMPORT_SERVICE_REPLICAS set: the single
    # process carries the same compose label and is left to its deploy, which
    # recreates it. A failure is a warning, as for the service's retry: Piri
    # and Ingot are not involved.
    if (
        not deploy_apps
        and not retry_import
        and import_service.import_service_replicas(n.var("IMPORT_SERVICE_REPLICAS"))
    ):
        ids = import_service.import_service_containers(h)
        unhealthy = None if ids is None else import_service.unhealthy_containers(h, ids)
        if unhealthy is None or not import_service.restart_unhealthy(
            h, "import-service", unhealthy
        ):
            h.warn("WARNING: could not restart the import service's unhealthy replicas. See above.")

    _guard_import_firewall(n)

    if platform_failed:
        raise Die("the platform deploy failed; its output above says why")

    # Stamped on every pass that gets this far, including a pass that deployed
    # nothing. That is what makes it a deadman: the metric goes stale when the
    # node stops reconciling, whether or not anyone was shipping.
    lib.stamp_deploy_success(n, "reconcile")

    # Every pass, so a write whose snapshot failed, or one made by a script
    # that does not ask for a snapshot itself, goes up within five minutes
    # rather than at the next daily run.
    openbao.request_openbao_snapshot(n)
    # The same for the Postgres base backups: the timer follows versions.env,
    # and an archive with no base backup yet gets one (filone/walg.py).
    walg.sync_postgres_backups(n)
    h.say("=== reconcile complete ===")


def _changed_files(n: Node, base: str, after: str) -> list[str]:
    """`git diff --name-only base after`, one path a line.

    Read through a process substitution in the bash, so a git that failed
    listed nothing rather than failing the pass.
    """
    return _git(n, "diff", "--name-only", base, after).stdout.splitlines()


def _deployed_rev(n: Node, project: str) -> str:
    """The revision project was last deployed from, or "".

    Per project, against the revision that project was last deployed from
    rather than against the checkout's previous HEAD. A deploy that failed
    leaves its revision unrecorded, so the next pass sees the same work still
    to do; diffing HEAD to HEAD would report nothing and stamp the pass a
    success.
    """
    rev = n.h.files.read_or(f"{n.revisions_dir}/{project}").rstrip("\n")
    if not rev:
        return ""
    # Report none for a recorded revision this repository no longer has, after
    # a force-push or a gc. That deploys the project, which is the safe way to
    # be wrong; diffing against a missing object fails the pass instead.
    exists = _git(n, "cat-file", "-e", f"{rev}^{{commit}}", stdout=PASS, stderr=DEVNULL)
    return rev if exists.ok else ""


def _project_is_stale(n: Node, project: str, after: str, pattern: str) -> bool:
    h = n.h
    base = _deployed_rev(n, project)
    if not base:
        h.say(f"  {project} has no deployed revision to compare against")
        return True
    if base == after:
        return False
    if not any(re.search(pattern, path) for path in _changed_files(n, base, after)):
        return False
    h.say(f"  {project} changed since {base[:8]}")
    return True


def _log_stopped(h: Host, project: str, stopped: list[str]) -> None:
    for line in stopped:
        service, _, state = line.partition(" ")
        if state == "missing":
            h.say(f"  {project}: {service} has no container; deploying {project} to start it")
        else:
            h.say(
                f"  {project}: {service} is not running ({state}); deploying {project} to start it"
            )


def _guard_import_firewall(n: Node) -> None:
    """Keep the import service's port closed to everyone its firewall does not admit.

    Every pass on a node where the import service has a container, or has
    come up healthy, whose deploy records its configuration hash. Its port is
    open to every address whenever its firewall table is gone, and
    deploy-import.py loads the table only when it runs. The container counts
    as well as the hash because a deploy forgets the hash as soon as it
    renders a changed file, so a render or pull that fails after that leaves
    the old container running without one. When Docker cannot say whether the
    container exists, the hash alone decides.

    The script loads nothing when the table matches the list. A failure that
    leaves the table loaded, such as a refused edit to the list, is a warning,
    as for the service's own deploy: the loaded table stays in force as it is,
    which is the last list applied unless its client set was changed by hand,
    and Piri and Ingot are not involved. A failure that leaves no table stops
    the service, so its port is never open to every address. That fires the
    container alert, and the retry marker has the next pass run
    deploy-import.py, which loads the table before it starts the service
    again. The service is stopped before the marker is written, so a marker
    that cannot be written still leaves the port closed. A node set back to
    placeholders has no container, since deploy-import.py removes it, and
    there is nothing to stop. With IMPORT_SERVICE_REPLICAS set, the port is
    the load balancer's, filone-import-lb, and the replicas publish nothing.
    Both names are in nodes/<node>/apps/compose.yml.
    """
    h = n.h
    deployed = (
        h.files.exists(f"{n.state_dir}/apps-import-service.sha256")
        or lib.container_exists(h, "filone-import-service") == 0
        or lib.container_exists(h, "filone-import-lb") == 0
    )
    if not deployed or _run_script(n, "import-firewall.py").ok:
        return
    if _run_script(n, "import-firewall.py", "loaded").ok:
        h.warn(
            "WARNING: the import service's firewall table could not be applied; the loaded "
            "table stays in force as it is. import-firewall.py status says what it admits. "
            "See above."
        )
        return
    h.warn(
        "WARNING: the import service's firewall table is gone and could not be loaded; "
        "stopping the import service so its port is not open to every address. See above."
    )
    # Whichever publishes the port: the single process, or the load balancer
    # when replicas run. Only one of the two exists outside a deploy.
    for container in ("filone-import-service", "filone-import-lb"):
        exists = lib.container_exists(h, container)
        if exists == 0:
            if not h.run("docker", "stop", container, stdout=DEVNULL, stderr=PASS).ok:
                raise Die(f"could not stop {container}, whose port is open to every address")
        elif exists == 1:
            h.say(f"  {container} does not exist; nothing to stop")
        else:
            raise Die(
                f"could not ask Docker whether {container} exists, "
                "whose port may be open to every address"
            )
    retry = f"{n.state_dir}/import-retry"
    try:
        h.files.touch(retry)
    except OSError as error:
        # touch(1)'s own complaint, which the bash printed before the die.
        h.warn(f"touch: cannot touch '{retry}': {error.strerror}")
        raise Die(
            f"could not write {retry}, which has the next pass load the firewall table"
        ) from None
