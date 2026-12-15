"""bootstrap-prod-us-east-2.py: the datasets.

The Python form of bootstrap-prod-us-east-2.datasets.test.sh.
"""

from __future__ import annotations

import pytest
from bootstrap_prod_fakes import (
    EXPECT_BLOBS_QUOTA,
    EXPECT_POSTGRES_RESERVATION,
    EXPECT_STATE_QUOTA,
    new_case,
)


def test_datasets_with_other_values_beside_missing_ones(tmp_path):
    c = new_case(tmp_path)
    c.zfs_set("data/fil-one/ingot/blobs", "quota", 1000000)
    c.zfs_set("data/fil-one/control/postgres", "reservation", 2000000)
    c.run()
    assert c.failed(), "exits non-zero"
    assert c.said(f"data/fil-one/ingot/blobs: quota is 1000000, expected {EXPECT_BLOBS_QUOTA}"), (
        "reports the blobs quota"
    )
    assert c.said(
        "data/fil-one/control/postgres: reservation is 2000000,"
        f" expected {EXPECT_POSTGRES_RESERVATION}"
    ), "reports the postgres reservation as well"
    assert c.prop_is("data/fil-one/ingot/blobs", "quota", 1000000), "leaves the blobs quota alone"
    assert c.prop_is("data/fil-one/control/postgres", "reservation", 2000000), (
        "leaves the postgres reservation alone"
    )
    assert c.not_called(r"^zfs create"), "creates none of the missing ones"
    assert c.changed_nothing(), "changes nothing"
    assert c.only_ufw_status(), "calls ufw only to read its status"


def test_data_fil_one_mounted_elsewhere(tmp_path):
    c = new_case(tmp_path)
    c.zfs_set("data/fil-one", "mountpoint", "/srv/fil-one")
    c.run()
    assert c.failed(), "exits non-zero"
    assert c.said("data/fil-one: mountpoint is /srv/fil-one, expected /mnt/data/fil-one"), (
        "reports the mount point"
    )
    assert c.changed_nothing(), "changes nothing"


def test_existing_parent_dataset_unmounted_beside_missing_ones(tmp_path):
    c = new_case(tmp_path)
    c.zfs_set("data/fil-one", "mountpoint", "/mnt/data/fil-one")
    c.zfs_set("data/fil-one", "mounted", "yes")
    c.zfs_set("data/fil-one/control", "mounted", "no")
    c.run()
    assert c.failed(), "exits non-zero"
    assert c.said("data/fil-one/control: mounted is no, expected yes"), (
        "reports the unmounted parent"
    )
    assert c.not_called(r"^zfs create"), "creates none of the missing ones"
    assert c.changed_nothing(), "changes nothing"


def test_existing_dataset_with_an_encryption_root_of_its_own(tmp_path):
    c = new_case(tmp_path)
    c.zfs_set("data/fil-one/control/state", "quota", EXPECT_STATE_QUOTA)
    c.zfs_set("data/fil-one/control/state", "mounted", "yes")
    c.zfs_set("data/fil-one/control/state", "encryptionroot", "data/fil-one/control/state")
    c.run()
    assert c.failed(), "exits non-zero"
    assert c.said(
        "data/fil-one/control/state: encryptionroot is data/fil-one/control/state, expected data"
    ), "reports the encryption root"
    assert c.not_called(r"^zfs create"), "creates none of the missing ones"
    assert c.changed_nothing(), "changes nothing"


def test_existing_dataset_mounted_by_hand_with_canmount_noauto(tmp_path):
    c = new_case(tmp_path)
    c.zfs_set("data/fil-one/control/state", "quota", EXPECT_STATE_QUOTA)
    c.zfs_set("data/fil-one/control/state", "mounted", "yes")
    c.zfs_set("data/fil-one/control/state", "canmount", "noauto")
    c.run()
    assert c.failed(), "exits non-zero"
    assert c.said("data/fil-one/control/state: canmount is noauto, expected on"), "reports canmount"
    assert c.not_called(r"^zfs create"), "creates none of the missing ones"
    assert c.changed_nothing(), "changes nothing"


def test_existing_parent_dataset_mounted_by_hand_with_canmount_noauto(tmp_path):
    c = new_case(tmp_path)
    c.zfs_set("data/fil-one", "mounted", "yes")
    c.zfs_set("data/fil-one", "canmount", "noauto")
    c.run()
    assert c.failed(), "exits non-zero"
    assert c.said("data/fil-one: canmount is noauto, expected on"), "reports canmount"
    assert c.changed_nothing(), "changes nothing"


@pytest.mark.parametrize("prop", ["quota", "reservation"])
@pytest.mark.parametrize("dataset", ["data", "data/fil-one", "data/fil-one/ingot"])
def test_dataset_with_a_size_property(tmp_path, prop, dataset):
    c = new_case(tmp_path)
    c.zfs_set(dataset, "mounted", "yes")
    c.zfs_set(dataset, prop, 1000000)
    c.run()
    assert c.failed(), "exits non-zero"
    assert c.said(f"{dataset}: {prop} is 1000000, expected 0"), f"reports the {prop}"
    assert c.prop_is(dataset, prop, 1000000), f"leaves the {prop} alone"
    assert c.not_called(r"^zfs create"), "creates none of the missing ones"
    assert c.changed_nothing(), "changes nothing"


def test_created_datasets_that_do_not_mount(tmp_path):
    c = new_case(tmp_path)
    c.runner.create_unmounted = True
    c.run()
    assert c.failed(), "exits non-zero"
    assert c.said("check 'datasets mounted' failed"), "names the check 'datasets mounted'"
    assert c.not_called(r"^systemctl restart"), "goes no further than the datasets"


def test_docker_restart_fails(tmp_path):
    c = new_case(tmp_path)
    c.runner.restart_fails = True
    c.run()
    assert c.failed(), "exits non-zero"
    assert c.said("check 'docker restart' failed"), "names the check 'docker restart'"
