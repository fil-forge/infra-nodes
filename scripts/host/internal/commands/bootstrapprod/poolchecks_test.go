package bootstrapprod

import (
	"strings"
	"testing"
)

// Refusing a host, checkout or pool it cannot use.
func TestPoolChecks(t *testing.T) {
	cs := []testCase{
		{"not root", func(f *fixture) {
			f.UID = 1000
			f.expectCheckFailure("root")
		}},
		{"not in a git checkout", func(f *fixture) {
			f.checkout = ""
			f.expectCheckFailure("checkout")
		}},
	}
	for _, elsewhere := range []string{"/root/fil-one/infra-nodes", "/mnt/data/fil-one/infra-nodes"} {
		cs = append(cs, testCase{"checkout at " + elsewhere, func(f *fixture) {
			f.checkout = elsewhere
			f.expectCheckFailure("checkout")
			f.Check(f.said("belongs at /opt/fil-one/infra-nodes"), "names the expected location")
		}})
	}
	cs = append(cs, []testCase{
		{"old Compose", func(f *fixture) {
			f.compose = "2.39.1"
			f.expectCheckFailure("compose version")
		}},
		{"pool not imported", func(f *fixture) {
			f.zpoolImported = false
			f.expectCheckFailure("pool imported")
		}},
		{"pool at another mount point", func(f *fixture) {
			f.zfsSet("data", "mountpoint", "/data")
			f.expectCheckFailure("pool mountpoint")
		}},
		{"pool not mounted", func(f *fixture) {
			f.zfsSet("data", "mounted", "no")
			f.expectCheckFailure("pool mounted")
		}},
		{"pool mounted by hand with canmount=noauto", func(f *fixture) {
			f.zfsSet("data", "canmount", "noauto")
			f.expectCheckFailure("pool canmount")
		}},
		{"pool degraded", func(f *fixture) {
			f.zpool["health"] = "DEGRADED"
			f.expectCheckFailure("pool health")
		}},
		{"pool health unreadable", func(f *fixture) {
			f.zpoolGetFails["health"] = true
			f.expectCheckFailure("pool health")
		}},
		{"one mirror member", func(f *fixture) {
			f.writePoolStatus(poolStatus{}, "nvme-FIRST_DRIVE")
			f.expectCheckFailure("pool mirror")
		}},
		{"member faulted while the pool reads ONLINE", func(f *fixture) {
			f.writePoolStatus(poolStatus{}, "nvme-FIRST_DRIVE", "nvme-SECOND_DRIVE:FAULTED")
			f.expectCheckFailure("pool mirror")
		}},
		{"member named by kernel name", func(f *fixture) {
			f.writePoolStatus(poolStatus{}, "nvme0n1", "nvme-SECOND_DRIVE")
			f.expectCheckFailure("pool mirror")
		}},
		{"pool with a log device", func(f *fixture) {
			f.writePoolStatus(poolStatus{extra: "\tlogs\n\t  nvme-LOG_DRIVE          ONLINE       0     0     0\n"}, "nvme-FIRST_DRIVE", "nvme-SECOND_DRIVE")
			f.expectCheckFailure("pool mirror")
		}},
		{"member counting checksum errors while ONLINE", func(f *fixture) {
			f.writePoolStatus(poolStatus{}, "nvme-FIRST_DRIVE", "nvme-SECOND_DRIVE:ONLINE:3")
			f.expectCheckFailure("pool errors")
			f.Check(f.said("nvme-SECOND_DRIVE=0/0/3"), "names the member and its counts")
		}},
		{"pool row counting write errors", func(f *fixture) {
			f.writePoolStatus(poolStatus{poolRowCounts: "0     2     0"}, "nvme-FIRST_DRIVE", "nvme-SECOND_DRIVE")
			f.expectCheckFailure("pool errors")
			f.Check(f.said("data=0/2/0"), "names the pool and its counts")
		}},
		{"vdev row counting read errors", func(f *fixture) {
			f.writePoolStatus(poolStatus{vdevRowCounts: "1.2K     0     0"}, "nvme-FIRST_DRIVE", "nvme-SECOND_DRIVE")
			f.expectCheckFailure("pool errors")
			f.Check(f.said("mirror-0=1.2K/0/0"), "names the vdev and its counts")
		}},
		{"pool reporting data errors", func(f *fixture) {
			f.writePoolStatus(poolStatus{dataErrors: "1 data errors, use '-v' for a list"}, "nvme-FIRST_DRIVE", "nvme-SECOND_DRIVE")
			f.expectCheckFailure("pool errors")
		}},
		{"pool built with another ashift", func(f *fixture) {
			f.zpool["ashift"] = "9"
			f.expectCheckFailure("pool properties")
		}},
		{"pool without autotrim", func(f *fixture) {
			f.zpool["autotrim"] = "off"
			f.expectCheckFailure("pool properties")
		}},
	}...)
	for _, setting := range []string{"compression=off", "atime=on", "xattr=on", "acltype=off"} {
		property, value, _ := strings.Cut(setting, "=")
		cs = append(cs, testCase{"pool with " + property + " " + value, func(f *fixture) {
			f.zfsSet("data", property, value)
			f.expectCheckFailure("pool properties")
		}})
	}
	cs = append(cs, []testCase{
		{"pool acltype read back as posixacl", func(f *fixture) {
			f.zfsSet("data", "acltype", "posixacl")
			f.expectSuccess()
		}},
		{"zpool status unreadable", func(f *fixture) {
			f.statusFails = true
			f.expectCheckFailure("pool mirror")
		}},
		{"pool unencrypted", func(f *fixture) {
			f.zfsSet("data", "encryption", "off")
			f.expectCheckFailure("pool encryption")
		}},
		{"encryption unreadable", func(f *fixture) {
			f.getFails["encryption"] = true
			f.expectCheckFailure("pool encryption")
		}},
		{"key not loaded", func(f *fixture) {
			f.zfsSet("data", "keystatus", "unavailable")
			f.expectCheckFailure("pool key status")
		}},
		{"key not read from the key file", func(f *fixture) {
			f.zfsSet("data", "keylocation", "prompt")
			f.expectCheckFailure("pool key location")
		}},
		{"pool size unreadable", func(f *fixture) {
			f.zpoolGetFails["size"] = true
			f.expectCheckFailure("pool size")
		}},
	}...)
	cases(t, cs)
}
