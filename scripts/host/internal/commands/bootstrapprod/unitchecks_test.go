package bootstrapprod

import "testing"

// Refusing the key unit and Docker drop-in it finds.
func TestUnitChecks(t *testing.T) {
	const overrides = "/etc/systemd/system/docker.service.d/10-zfs-mounted.conf\n/etc/systemd/system/docker.service.d/99-override.conf\n"
	cases(t, []testCase{
		{"key unit not enabled", func(f *fixture) {
			f.enabled["zfs-load-key-data.service"] = "disabled"
			f.expectCheckFailure("key unit")
		}},
		{"key unit static", func(f *fixture) {
			f.enabled["zfs-load-key-data.service"] = "static"
			f.expectCheckFailure("key unit")
		}},
		{"key unit file missing", func(f *fixture) {
			f.Files.Remove("/etc/systemd/system/zfs-load-key-data.service")
			f.resnapshot()
			f.expectCheckFailure("key unit")
		}},
		{"key unit without its boot dependency", func(f *fixture) {
			f.writeKeyUnit("[Unit]\nDescription=Load the ZFS encryption key for the data pool\n\n[Service]\nType=oneshot\nExecStart=/sbin/zfs load-key data\n")
			f.resnapshot()
			f.expectCheckFailure("key unit")
			f.Check(f.said("+WantedBy=zfs-mount.service"), "shows how the unit differs")
		}},
		{"a drop-in replaces the key unit's ExecStart", func(f *fixture) {
			f.keyExecStart = "{ path=/bin/true ; argv[]=/bin/true ; ignore_errors=no ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }\n"
			f.expectCheckFailure("key unit")
		}},
		{"a drop-in ignores the key-loading command's failure", func(f *fixture) {
			f.keyExecStart = execLine("/bin/sh -c "+loadKeyCmd, "yes")
			f.expectCheckFailure("key unit")
		}},
		{"key file does not unlock the pool", func(f *fixture) {
			f.loadKeyFails = true
			f.expectCheckFailure("pool key file")
		}},
		{"Docker drop-in missing", func(f *fixture) {
			f.dropins = ""
			f.expectCheckFailure("docker drop-in")
		}},
		{"Docker drop-in file gone while systemd still lists it", func(f *fixture) {
			f.Files.Remove("/etc/systemd/system/docker.service.d/10-zfs-mounted.conf")
			f.resnapshot()
			f.expectCheckFailure("docker drop-in")
		}},
		{"Docker drop-in without the mount guard", func(f *fixture) {
			f.writeDockerDropin("[Unit]\nWants=zfs-mount.service\nAfter=zfs-mount.service\n")
			f.resnapshot()
			f.expectCheckFailure("docker drop-in")
			f.Check(f.said("+ExecStartPre="), "shows how the drop-in differs")
		}},
		{"a later drop-in empties ExecStartPre", func(f *fixture) {
			f.dropins = overrides
			f.execStartPre = ""
			f.expectCheckFailure("docker drop-in")
		}},
		{"a later drop-in ignores the guard's failure", func(f *fixture) {
			f.dropins = overrides
			f.execStartPre = execLine("/bin/sh -c "+guardCmd, "yes")
			f.expectCheckFailure("docker drop-in")
		}},
	})
}
