"""deploy-rag.py: Bucket Intelligence's own deploy. No bash test covered it.

Runs against test_deploy_apps's AppsRunner, with rag-embed and rag-engine in
the apps project.
"""

from __future__ import annotations

import pytest
from test_deploy_apps import SECRETS, STATE, AppsRunner, new_node, run_main

from filone import lib
from filone import node as node_mod
from filone.scripts import deploy_rag

RETRY = f"{STATE}/rag-retry"
WARNING = (
    "WARNING: Bucket Intelligence (rag-embed, rag-engine) is not deployed and healthy.\n"
    "         Piri and Ingot are not affected; the next reconcile pass retries it.\n"
)


@pytest.fixture
def root(tmp_path):
    return str(tmp_path)


def rag_node(root, runner=None, apps_env=True):
    runner = runner or AppsRunner(("ingot", "piri-0", "rag-embed", "rag-engine"))
    h, output, files = new_node(root, runner)
    if apps_env:
        files.make_dirs(SECRETS)
        files.write(f"{SECRETS}/apps.env", "X=1\n", 0o400)
    return h, output, files, runner


def again(h, runner, files):
    runner.log.clear()
    runner.calls.clear()
    files.written.clear()
    h.env.pop(node_mod.DEPLOY_LOCK_HELD, None)
    h.locks.release_all()


def test_a_node_without_the_engine(root):
    runner = AppsRunner()
    h, output, files = new_node(root, runner)
    files.make_dirs(STATE)
    files.write(RETRY, "")
    status, error, text = run_main(h, output, deploy_rag.main)
    assert (status, error, text) == (0, None, ""), "exits at once, quietly"
    assert not files.exists(RETRY), "removes the retry marker"
    assert not runner.ran_matching("bao"), "never asks OpenBao"


def test_first_deploy(root):
    h, output, files, runner = rag_node(root)
    status, error, text = run_main(h, output, deploy_rag.main)
    assert (status, error) == (0, None), "succeeds"
    assert text == (
        "=== deploy Bucket Intelligence (testnode) ===\n"
        "[1/3] Rendering the engine's secrets\n"
        "[2/3] Pulling images\n"
        "[3/3] rag-embed, then rag-engine\n"
        "==> waiting for health (timeout 300s)\n"
        "  all services healthy\n"
        "==> waiting for health (timeout 180s)\n"
        "  all services healthy\n"
        "=== Bucket Intelligence deploy complete ===\n"
    ), "prints the bash script's lines"
    assert files.read_text(f"{SECRETS}/rag-engine.env") == (
        "RAG_ENGINE_TOKEN=secret-rag-engine-engine_token\n"
        "ANTHROPIC_API_KEY=secret-rag-engine-anthropic_api_key\n"
    ), "renders the engine's env file"
    assert files.mode(f"{SECRETS}/rag-engine.env") == 0o400, "at 0400"
    assert "RAG_ENGINE_TOKEN" not in h.env and "RAG_ANTHROPIC_API_KEY" not in h.env, (
        "unsets the secrets after the render"
    )
    assert runner.log == [
        "up -d --force-recreate --no-deps rag-embed",
        "up -d --force-recreate --no-deps rag-engine",
    ], "creates rag-embed, then rag-engine"
    n = node_mod.Node.load(h)
    for service in ("rag-embed", "rag-engine"):
        assert files.read_text(f"{STATE}/apps-{service}.sha256") == (
            lib.compose_config_hash(n, lib.compose_apps, service) + "\n"
        ), f"records {service}'s hash"
    assert not files.exists(RETRY), "removes the retry marker"
    assert runner.ran_matching(r" pull --quiet rag-embed rag-engine$"), "pulls both"
    for call in runner.calls:
        assert not any("secret-" in arg for arg in call.argv), f"no secret in an argv: {call.line}"


def test_unchanged_and_healthy(root):
    h, output, files, runner = rag_node(root)
    assert run_main(h, output, deploy_rag.main)[:2] == (0, None)
    again(h, runner, files)
    status, _, text = run_main(h, output, deploy_rag.main)
    assert status == 0, "succeeds"
    assert runner.log == [
        "up -d --no-recreate --no-deps rag-embed",
        "up -d --no-recreate --no-deps rag-engine",
    ], "recreates nothing"
    assert "  rag-embed: nothing changed\n" in text and "  rag-engine: nothing changed\n" in text


def test_unchanged_but_unhealthy_is_recreated(root):
    h, output, files, runner = rag_node(root)
    assert run_main(h, output, deploy_rag.main)[:2] == (0, None)
    again(h, runner, files)
    runner.containers["rag-embed"].health = "unhealthy"
    status, _, text = run_main(h, output, deploy_rag.main)
    assert status == 0, "succeeds"
    assert "  rag-embed: nothing changed, but it is running and unhealthy; recreating it\n" in text
    assert runner.log == [
        "up -d --force-recreate --no-deps rag-embed",
        "up -d --no-recreate --no-deps rag-engine",
    ], "recreates the unhealthy one alone"


def test_a_rotated_secret_recreates_the_engine_alone(root):
    h, output, files, runner = rag_node(root)
    assert run_main(h, output, deploy_rag.main)[:2] == (0, None)
    again(h, runner, files)
    files.write(f"{SECRETS}/rag-engine.env", "stale\n", 0o400)
    assert run_main(h, output, deploy_rag.main)[0] == 0, "succeeds"
    assert runner.log == [
        "up -d --no-recreate --no-deps rag-embed",
        "up -d --force-recreate --no-deps rag-engine",
    ], "recreates the engine alone"


def test_an_engine_that_never_turns_healthy(root):
    runner = AppsRunner(("ingot", "piri-0", "rag-embed", "rag-engine"))
    runner.broken = {"rag-engine"}
    h, output, files, runner = rag_node(root, runner)
    status, error, text = run_main(h, output, deploy_rag.main)
    assert (status, error) == (1, None), "fails"
    assert text.endswith("ERROR: 1 service(s) crash-looping, dead or unhealthy\n" + WARNING), (
        "warns after the error, as the EXIT trap did"
    )
    assert files.exists(RETRY), "leaves the retry marker"
    assert files.exists(f"{STATE}/apps-rag-embed.sha256"), "records the healthy rag-embed"
    assert not files.exists(f"{STATE}/apps-rag-engine.sha256"), "does not record the engine"


def test_a_render_after_a_failed_run_forgets_the_engines_hash(root):
    h, output, files, runner = rag_node(root)
    assert run_main(h, output, deploy_rag.main)[:2] == (0, None)
    again(h, runner, files)
    files.write(f"{SECRETS}/rag-engine.env", "stale\n", 0o400)
    runner.broken = {"rag-embed"}
    runner.containers["rag-embed"].image = "sha256:old"
    assert run_main(h, output, deploy_rag.main)[0] == 1, "fails on rag-embed"
    assert not files.exists(f"{STATE}/apps-rag-engine.sha256"), "forgets the engine's hash"


def test_refuses_without_apps_env(root):
    h, output, files, runner = rag_node(root, apps_env=False)
    status, _error, text = run_main(h, output, deploy_rag.main)
    assert status == 1, "fails"
    assert text.endswith(f"ERROR: {SECRETS}/apps.env is missing; run deploy-apps.py\n" + WARNING)
    assert files.exists(RETRY), "leaves the retry marker"
    assert not runner.log, "starts nothing"


def test_refuses_a_sealed_openbao(root):
    h, output, _files, runner = rag_node(root)
    runner.sealed = True
    status, _, text = run_main(h, output, deploy_rag.main)
    assert status == 1, "fails"
    assert text.endswith("ERROR: OpenBao is sealed; run deploy-platform.py first\n" + WARNING)
