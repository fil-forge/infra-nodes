package bootstrapprod

import (
	"fmt"
	"testing"
)

// The datasets.
func TestDatasets(t *testing.T) {
	cs := []testCase{
		{"datasets with other values beside missing ones", func(f *fixture) {
			f.zfsSet("data/fil-one/ingot/blobs", "quota", "1000000")
			f.zfsSet("data/fil-one/control/postgres", "reservation", "2000000")
			f.run()
			f.Check(f.failed(), "exits non-zero")
			f.Check(f.said(fmt.Sprintf("data/fil-one/ingot/blobs: quota is 1000000, expected %d", expectBlobsQuota)), "reports the blobs quota")
			f.Check(f.said(fmt.Sprintf("data/fil-one/control/postgres: reservation is 2000000, expected %d", expectPostgresReservation)), "reports the postgres reservation as well")
			f.Check(f.propIs("data/fil-one/ingot/blobs", "quota", "1000000"), "leaves the blobs quota alone")
			f.Check(f.propIs("data/fil-one/control/postgres", "reservation", "2000000"), "leaves the postgres reservation alone")
			f.Check(!f.called(`^zfs create`), "creates none of the missing ones")
			f.Check(f.changedNothing(), "changes nothing")
			f.Check(f.onlyUFWStatus(), "calls ufw only to read its status")
		}},
		{"data/fil-one mounted elsewhere", func(f *fixture) {
			f.zfsSet("data/fil-one", "mountpoint", "/srv/fil-one")
			f.run()
			f.Check(f.failed(), "exits non-zero")
			f.Check(f.said("data/fil-one: mountpoint is /srv/fil-one, expected /mnt/data/fil-one"), "reports the mount point")
			f.Check(f.changedNothing(), "changes nothing")
		}},
		{"existing parent dataset unmounted beside missing ones", func(f *fixture) {
			f.zfsSet("data/fil-one", "mountpoint", "/mnt/data/fil-one")
			f.zfsSet("data/fil-one", "mounted", "yes")
			f.zfsSet("data/fil-one/control", "mounted", "no")
			f.run()
			f.Check(f.failed(), "exits non-zero")
			f.Check(f.said("data/fil-one/control: mounted is no, expected yes"), "reports the unmounted parent")
			f.Check(!f.called(`^zfs create`), "creates none of the missing ones")
			f.Check(f.changedNothing(), "changes nothing")
		}},
		{"existing dataset with an encryption root of its own", func(f *fixture) {
			f.zfsSet("data/fil-one/control/state", "quota", fmt.Sprint(expectStateQuota))
			f.zfsSet("data/fil-one/control/state", "mounted", "yes")
			f.zfsSet("data/fil-one/control/state", "encryptionroot", "data/fil-one/control/state")
			f.run()
			f.Check(f.failed(), "exits non-zero")
			f.Check(f.said("data/fil-one/control/state: encryptionroot is data/fil-one/control/state, expected data"), "reports the encryption root")
			f.Check(!f.called(`^zfs create`), "creates none of the missing ones")
			f.Check(f.changedNothing(), "changes nothing")
		}},
		{"existing dataset mounted by hand with canmount=noauto", func(f *fixture) {
			f.zfsSet("data/fil-one/control/state", "quota", fmt.Sprint(expectStateQuota))
			f.zfsSet("data/fil-one/control/state", "mounted", "yes")
			f.zfsSet("data/fil-one/control/state", "canmount", "noauto")
			f.run()
			f.Check(f.failed(), "exits non-zero")
			f.Check(f.said("data/fil-one/control/state: canmount is noauto, expected on"), "reports canmount")
			f.Check(!f.called(`^zfs create`), "creates none of the missing ones")
			f.Check(f.changedNothing(), "changes nothing")
		}},
		{"existing parent dataset mounted by hand with canmount=noauto", func(f *fixture) {
			f.zfsSet("data/fil-one", "mounted", "yes")
			f.zfsSet("data/fil-one", "canmount", "noauto")
			f.run()
			f.Check(f.failed(), "exits non-zero")
			f.Check(f.said("data/fil-one: canmount is noauto, expected on"), "reports canmount")
			f.Check(f.changedNothing(), "changes nothing")
		}},
	}
	for _, property := range []string{"quota", "reservation"} {
		for _, ds := range []string{"data", "data/fil-one", "data/fil-one/ingot"} {
			cs = append(cs, testCase{ds + " with a " + property, func(f *fixture) {
				f.zfsSet(ds, "mounted", "yes")
				f.zfsSet(ds, property, "1000000")
				f.run()
				f.Check(f.failed(), "exits non-zero")
				f.Check(f.said(ds+": "+property+" is 1000000, expected 0"), "reports the %s", property)
				f.Check(f.propIs(ds, property, "1000000"), "leaves the %s alone", property)
				f.Check(!f.called(`^zfs create`), "creates none of the missing ones")
				f.Check(f.changedNothing(), "changes nothing")
			}})
		}
	}
	cs = append(cs,
		testCase{"created datasets that do not mount", func(f *fixture) {
			f.createUnmounted = true
			f.run()
			f.Check(f.failed(), "exits non-zero")
			f.Check(f.said("check 'datasets mounted' failed"), "names the check 'datasets mounted'")
			f.Check(!f.called(`^systemctl restart`), "goes no further than the datasets")
		}},
		testCase{"Docker restart fails", func(f *fixture) {
			f.restartFails = true
			f.run()
			f.Check(f.failed(), "exits non-zero")
			f.Check(f.said("check 'docker restart' failed"), "names the check 'docker restart'")
		}},
	)
	cases(t, cs)
}
