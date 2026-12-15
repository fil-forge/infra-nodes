package bootstrapprod

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The node directory's binds. nodes/prod/us-east-2 binds the datasets this
// command creates. Read statically, without docker: every bind in its
// compose files is written as a source line followed by its target line.
func TestNodeDir(t *testing.T) {
	t.Parallel()
	const nodeDir = "../../../../../nodes/prod/us-east-2"
	t.Run("the node directory matches the datasets", func(t *testing.T) {
		t.Parallel()
		f := newCase(t)
		f.run()
		f.Check(f.succeeded(), "succeeds")

		// Each dataset the run created, as the mount point bootstrap checked
		// it at.
		created := regexp.MustCompile(`^zfs create .* data/(fil-one/[^ ]+)$`)
		var mounts []string
		for _, l := range f.Run.Lines() {
			if m := created.FindStringSubmatch(l); m != nil {
				mounts = append(mounts, "/mnt/data/"+m[1])
			}
		}
		// One per bind: project, source, target.
		type bind struct{ project, source, target string }
		var binds []bind
		for _, project := range []string{"platform", "apps"} {
			data, err := os.ReadFile(nodeDir + "/" + project + "/compose.yml")
			if err != nil {
				t.Fatal(err)
			}
			source := ""
			for _, line := range strings.Split(string(data), "\n") {
				fl := awkFields(line)
				if len(fl) > 0 && fl[0] == "source:" {
					source = ""
					if len(fl) > 1 {
						source = fl[1]
					}
					continue
				}
				if len(fl) > 0 && fl[0] == "target:" && source != "" {
					target := ""
					if len(fl) > 1 {
						target = fl[1]
					}
					binds = append(binds, bind{project, source, target})
				}
				source = ""
			}
		}
		bindSource := func(project, target string) string {
			out := ""
			for _, b := range binds {
				if b.project == project && b.target == target {
					out += b.source
				}
			}
			return out
		}
		mountOf := func(p string) string {
			best := ""
			for _, m := range mounts {
				if strings.HasPrefix(p+"/", m+"/") && len(m) > len(best) {
					best = m
				}
			}
			return best
		}
		env, err := os.ReadFile(nodeDir + "/node.env")
		if err != nil {
			t.Fatal(err)
		}
		nodeValue := func(k string) string {
			v := ""
			for _, line := range strings.Split(string(env), "\n") {
				if strings.HasPrefix(line, k+"=") {
					v = strings.TrimPrefix(line, k+"=")
				}
			}
			return v
		}

		f.Check(nodeValue("FILONE_CONTROL_DIR") == "/mnt/data/fil-one/control", "node.env's control directory is the control datasets' parent")
		f.Check(nodeValue("FILONE_STATE_DIR_IS_MOUNT") == "true", "node.env has filone_init require control/state to be mounted")
		f.Check(nodeValue("FILONE_DATA_DIR") == "/mnt/data/fil-one/ingot", "node.env's data directory is the Ingot datasets' parent")
		f.Check(mountOf(bindSource("platform", "/var/lib/postgresql")) == "/mnt/data/fil-one/control/postgres", "Postgres is bound to control/postgres")
		f.Check(mountOf(bindSource("platform", "/openbao/file")) == "/mnt/data/fil-one/control/openbao", "OpenBao is bound to control/openbao")
		f.Check(mountOf(bindSource("platform", "/srv/filone/.well-known")) == "/mnt/data/fil-one/control/state", "the status document is served from control/state")
		f.Check(mountOf(bindSource("platform", "/metrics")) == "/mnt/data/fil-one/control/state", "the deploy stamps are read from control/state")
		f.Check(mountOf(bindSource("platform", "/data")) == "/mnt/data/fil-one/control/caddy", "Caddy's certificates are on control/caddy")
		f.Check(mountOf(bindSource("platform", "/config")) == "/mnt/data/fil-one/control/caddy", "Caddy's autosaved config is on control/caddy")
		f.Check(bindSource("platform", "/var/lib/alloy/data") == "/mnt/data/fil-one/control/alloy", "Alloy's write-ahead log is control/alloy")
		f.Check(mountOf(bindSource("apps", "/data/piri")) == "/mnt/data/fil-one/piri", "the Piri is bound to a directory on the piri dataset")
		f.Check(bindSource("apps", "/data/piri") != "/mnt/data/fil-one/piri", "the Piri's directory is below the dataset's mount point")
		f.Check(bindSource("apps", "/data") == "/mnt/data/fil-one/ingot/blobs", "Ingot's data directory is ingot/blobs")
		f.Check(bindSource("apps", "/data/segments") == "/mnt/data/fil-one/ingot/segments", "Ingot's segments are ingot/segments")
		// Every bind from /mnt, named above or not, lies on a dataset the run
		// created rather than on a parent such as control, which has no quota
		// of its own.
		off := ""
		for _, b := range binds {
			if strings.HasPrefix(b.source, "/mnt/") && mountOf(b.source) == "" {
				off += " " + b.source
			}
		}
		f.Check(off == "", "binds nothing from /mnt outside the created datasets")
	})
}
