"""bootstrap-prod-us-east-2.py: refusing the SSH rules and Docker state it finds.

The Python form of bootstrap-prod-us-east-2.ssh-and-docker-checks.test.sh.
"""

from __future__ import annotations

from bootstrap_prod_fakes import JUMP, OTHER, new_case

DAEMON_JSON = '{\n  "log-driver": "json-file",\n  "log-opts": {\n    "max-size": "50m",\n'
DAEMON_JSON += '    "max-file": "5"\n  }\n}\n'


def test_jump_host_address_unset(tmp_path):
    c = new_case(tmp_path)
    c.expect_check_failure("jump host address", jump=None)


def test_jump_host_address_out_of_range(tmp_path):
    c = new_case(tmp_path)
    c.expect_check_failure("jump host address", jump="192.0.2.300")


def test_no_ssh_rule_for_the_jump_host(tmp_path):
    c = new_case(tmp_path)
    c.write_ufw_status(f"22/tcp                     ALLOW       {OTHER}")
    c.expect_check_failure("ssh rule")


def test_ssh_rule_for_a_network_without_the_jump_host(tmp_path):
    c = new_case(tmp_path)
    c.write_ufw_status("22/tcp                     ALLOW       198.51.100.0/24")
    c.expect_check_failure("ssh rule")


def test_ssh_denied_from_the_jump_host(tmp_path):
    c = new_case(tmp_path)
    c.write_ufw_status(f"22/tcp                     DENY        {JUMP}")
    c.expect_check_failure("ssh rule")


def test_ssh_denied_from_the_jump_host_before_the_rule_admitting_it(tmp_path):
    c = new_case(tmp_path)
    c.write_ufw_status(
        f"Anywhere                   DENY IN     {JUMP}",
        f"22/tcp                     ALLOW       {JUMP}",
    )
    c.expect_check_failure("ssh rule")
    assert c.said(f"Anywhere                   DENY IN     {JUMP}"), (
        "names the rule that comes first"
    )


def test_ssh_rejected_from_everywhere_before_the_rule_admitting_it(tmp_path):
    c = new_case(tmp_path)
    c.write_ufw_status(
        "22/tcp                     REJECT      Anywhere",
        f"22/tcp                     ALLOW       {JUMP}",
    )
    c.expect_check_failure("ssh rule")


def test_ssh_denied_on_a_port_range_before_the_rule_admitting_it(tmp_path):
    c = new_case(tmp_path)
    c.write_ufw_status(
        "20:30/tcp                  DENY        192.0.2.0/24",
        f"22/tcp                     ALLOW       {JUMP}",
    )
    c.expect_check_failure("ssh rule")


def test_ssh_denied_by_a_rule_whose_comment_holds_an_action_word(tmp_path):
    c = new_case(tmp_path)
    c.write_ufw_status(
        f"22/tcp                     DENY        {JUMP}                       # was ALLOW 22",
        f"22/tcp                     ALLOW       {JUMP}",
    )
    c.expect_check_failure("ssh rule")


def test_rule_for_another_port(tmp_path):
    c = new_case(tmp_path)
    c.write_ufw_status(f"2222/tcp                   ALLOW       {JUMP}")
    c.expect_check_failure("ssh rule")


def test_ssh_rule_admitting_the_jump_host_on_one_interface_only(tmp_path):
    c = new_case(tmp_path)
    c.write_ufw_status(f"OpenSSH on eth0            ALLOW       {JUMP}/32")
    c.expect_check_failure("ssh rule")


def test_ssh_rule_admitting_the_jump_host_to_one_address_only(tmp_path):
    c = new_case(tmp_path)
    c.write_ufw_status(f"203.0.113.5 22/tcp         ALLOW       {JUMP}")
    c.expect_check_failure("ssh rule")


def test_ufw_inactive(tmp_path):
    c = new_case(tmp_path)
    c.runner.ufw_status = "Status: inactive\n"
    c.expect_check_failure("ufw active")


def test_filone_network_on_another_subnet(tmp_path):
    c = new_case(tmp_path)
    c.runner.network_subnet = "10.99.0.0/16"
    c.expect_check_failure("filone network")


def test_container_list_unreadable(tmp_path):
    c = new_case(tmp_path)
    c.runner.ps_fails = True
    c.expect_check_failure("docker idle")


def test_no_daemon_json_while_containers_run(tmp_path):
    c = new_case(tmp_path)
    c.runner.containers = "0123456789ab\n"
    c.expect_check_failure("docker idle")


def test_no_daemon_json_while_stopped_containers_exist(tmp_path):
    c = new_case(tmp_path)
    c.runner.stopped_containers = "0123456789ab\n"
    c.expect_check_failure("docker idle")


def test_docker_daemon_down(tmp_path):
    c = new_case(tmp_path)
    c.runner.daemon_down = True
    c.expect_check_failure("docker daemon")


def test_docker_daemon_down_while_daemon_json_matches(tmp_path):
    c = new_case(tmp_path)
    c.files.make_dirs("/etc/docker")
    c.files.write("/etc/docker/daemon.json", DAEMON_JSON)
    c.snapshot()
    c.runner.daemon_down = True
    c.expect_check_failure("docker daemon")
