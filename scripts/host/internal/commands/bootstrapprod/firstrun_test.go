package bootstrapprod

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// A clean first run, a second, and daemon.json.
func TestFirstRun(t *testing.T) {
	t.Parallel()
	t.Run("clean first run", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.run()
		f.Check(f.succeeded(), "succeeds")
		for _, c := range []struct {
			name, ds, property string
			want               int64
		}{
			{"control/postgres with its reservation", "control/postgres", "reservation", expectPostgresReservation},
			{"control/openbao with its reservation", "control/openbao", "reservation", expectOpenbaoReservation},
			{"control/state with its quota", "control/state", "quota", expectStateQuota},
			{"control/caddy with its quota", "control/caddy", "quota", expectCaddyQuota},
			{"control/alloy with its quota", "control/alloy", "quota", expectAlloyQuota},
			{"piri with its quota", "piri", "quota", expectPiriQuota},
			{"ingot/segments with its quota", "ingot/segments", "quota", expectSegmentsQuota},
			{"ingot/blobs with its quota", "ingot/blobs", "quota", expectBlobsQuota},
		} {
			f.Check(f.propIs("data/fil-one/"+c.ds, c.property, fmt.Sprint(c.want)), "creates %s", c.name)
		}
		nodeConf := f.Read("/etc/fil-one/node.conf")
		hasLine := func(text, line string) bool {
			for _, l := range strings.Split(text, "\n") {
				if l == line {
					return true
				}
			}
			return false
		}
		f.Check(f.called(`^zfs load-key -n data$`), "tries the key file without loading it")
		f.Check(f.callCount(`^zfs create`) == 8, "creates exactly eight datasets")
		f.Check(f.called(`^zfs get .*mountpoint data/fil-one/ingot/blobs$`), "checks where the blobs dataset mounted")
		f.Check(strings.Contains(f.Read("/etc/docker/daemon.json"), `"log-driver": "json-file"`), "writes daemon.json with json-file rotation")
		f.Check(f.called(`^systemctl restart docker`), "restarts Docker for the new daemon.json")
		f.Check(f.called(`^docker network create --subnet 172\.18\.0\.0/16 filone`), "creates the filone network")
		f.Check(hasLine(nodeConf, "FILONE_NODE=prod/us-east-2"), "writes node.conf for prod/us-east-2")
		f.Check(hasLine(nodeConf, "FILONE_MACHINE=a"), "node.conf names machine a")
		f.Check(hasLine(nodeConf, "FILONE_GIT_REF=main"), "node.conf tracks main")
		f.Check(hasLine(nodeConf, "FILONE_CHECKOUT=/opt/fil-one/infra-nodes"), "node.conf names the checkout")
		f.Check(hasLine(f.Read("/etc/modprobe.d/zfs.conf"), expectZFSConf), "caps the ARC from the next boot")
		f.Check(!f.called(`/sys/module/zfs`) && !f.Exists("/sys/module/zfs"), "leaves the running ARC alone")
		f.Check(f.called(`^lsinitramfs /boot/initrd\.img-7\.0\.0-1-generic$`), "looks for the zfs module in the running kernel's initramfs")
		f.Check(!f.called(`^update-initramfs`), "leaves an initramfs without the zfs module alone")
		f.Check(hasLine(f.Read("/etc/tmpfiles.d/filone.conf"), "d /run/fil-one/secrets 0700 root root -"), "writes the tmpfiles.d entries")
		f.Check(f.Files.IsDir("/run/fil-one/secrets"), "creates the secrets tmpfs directory")
		f.Check(f.Files.IsFile("/etc/systemd/system/filone-reconcile.timer"), "installs the systemd units")
		f.Check(!f.called(`^systemctl enable`), "does not enable any unit")
		f.Check(f.Files.NonEmpty("/etc/fil-one/bootstrap-complete"), "writes the completion stamp")
		f.Check(f.printed(fmt.Sprintf("INGOT_LOCAL_BLOB_MAX_BYTES=%d", expectBlobBudget)), "prints the Ingot blob budget")
		f.Check(noTempFiles(f), "leaves no temporary file")
		f.Check(f.onlyUFWStatus(), "calls ufw only to read its status")

		t.Run("second run", func(t *testing.T) {
			f.T = t
			f.Run.Reset()
			f.Output.Reset()
			f.Out.Reset()
			f.Err.Reset()
			before := f.rootFiles()
			f.run()
			f.Check(f.succeeded(), "succeeds")
			f.Check(!f.called(changesPattern), "changes nothing")
			f.Check(f.rootFiles() == before, "leaves every file as it was, the stamp included")
			f.Check(f.printed(fmt.Sprintf("INGOT_LOCAL_BLOB_MAX_BYTES=%d", expectBlobBudget)), "still prints the Ingot blob budget")
			f.Check(f.onlyUFWStatus(), "calls ufw only to read its status")
		})

		t.Run("daemon.json matches while containers run", func(t *testing.T) {
			f.T = t
			f.Run.Reset()
			f.containers = "0123456789ab\n"
			f.run()
			f.Check(f.succeeded(), "succeeds")
			f.Check(!f.called(changesPattern), "changes nothing")
		})
	})

	// --- daemon.json someone else wrote ---

	t.Run("daemon.json with other settings", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.Write("/etc/docker/daemon.json", "{\"data-root\": \"/srv/docker\", \"iptables\": false}\n")
		f.run()
		f.Check(f.failed(), "exits non-zero")
		f.Check(f.said("check 'docker log config' failed"), "names the check 'docker log config'")
		f.Check(f.said(`"data-root": "/srv/docker"`), "shows how the file differs")
		f.Check(f.Read("/etc/docker/daemon.json") == "{\"data-root\": \"/srv/docker\", \"iptables\": false}\n", "leaves daemon.json as it was")
		f.Check(!f.called(changesPattern), "changes nothing")
		f.Check(f.onlyUFWStatus(), "calls ufw only to read its status")
	})
}

// noTempFiles: WriteAtomic writes through a temporary file beside the
// destination, named after it with a leading dot, and none may remain.
func noTempFiles(f *fixture) bool {
	clean := true
	filepath.WalkDir(f.Root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && strings.HasPrefix(d.Name(), ".") {
			clean = false
		}
		return nil
	})
	return clean
}
