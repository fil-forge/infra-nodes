"""bootstrap-prod-us-east-2.py: the SSH rules it accepts.

The Python form of bootstrap-prod-us-east-2.ssh-rules.test.sh.
"""

from __future__ import annotations

from bootstrap_prod_fakes import JUMP, OTHER, new_case


def test_denials_for_other_ports_protocols_and_addresses_before_the_ssh_rule(tmp_path):
    c = new_case(tmp_path)
    c.write_ufw_status(
        f"80,443/tcp                 DENY        {JUMP}",
        "53/udp                     DENY        Anywhere",
        f"22/tcp                     DENY        {OTHER}",
        f"Anywhere                   DENY OUT    {JUMP}",
        f"22/tcp                     ALLOW       {JUMP}",
    )
    c.expect_success()


def test_a_denial_after_the_ssh_rule(tmp_path):
    c = new_case(tmp_path)
    c.write_ufw_status(
        f"22/tcp                     ALLOW       {JUMP}",
        "Anywhere                   DENY        Anywhere",
    )
    c.expect_success()


def test_ssh_rule_with_limit(tmp_path):
    c = new_case(tmp_path)
    c.write_ufw_status(f"22/tcp                     LIMIT IN    {JUMP}")
    c.expect_success()


def test_ssh_rule_for_a_network_holding_the_jump_host(tmp_path):
    c = new_case(tmp_path)
    c.write_ufw_status("22                         ALLOW IN    192.0.2.0/24")
    c.expect_success()


def test_ssh_rule_by_profile(tmp_path):
    c = new_case(tmp_path)
    c.write_ufw_status(f"OpenSSH                    ALLOW       {JUMP}/32")
    c.expect_success()


def test_ssh_rule_with_a_comment(tmp_path):
    c = new_case(tmp_path)
    c.write_ufw_status(
        f"22/tcp                     ALLOW       {JUMP}"
        "                       # jump host DENY nothing"
    )
    c.expect_success()
