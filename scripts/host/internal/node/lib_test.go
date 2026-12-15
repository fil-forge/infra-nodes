package node

// The port of scripts/host/tests/lib.test.sh's cases for lib.sh's own
// functions. Its cases for lib/openbao.sh are in LIB-B's tests, and its
// checks of other scripts' text go with the ports of those scripts.

import (
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

// A project with two long-running services and a one-shot, as the platform
// project's postgres and postgres-init are.
const laStoppedCompose = `{"services": {
  "caddy": {"restart": "unless-stopped"},
  "postgres": {"restart": "unless-stopped"},
  "postgres-init": {"restart": "no"},
  "unset-restart": {}
}}`

// laDockerCompose answers `docker compose ... config` with definition and
// `docker ps` with ps, as lib.test.sh's docker stub did.
func laDockerCompose(e *systest.Env, definition, ps string) {
	e.Run.OnFunc(func(c sys.Cmd) sys.Result { return laOK(definition) }, "docker", "compose")
	e.Run.OnFunc(func(c sys.Cmd) sys.Result { return laOK(ps) }, "docker", "ps")
}

func TestStoppedServices(t *testing.T) {
	t.Parallel()
	// description | the containers Docker lists, or - for none | the
	// services passed, or - for every one | what it prints, or - for nothing
	cases := []struct{ description, containers, services, expected string }{
		{"all running", "caddy running,postgres running,postgres-init exited", "-", "-"},
		{"one stopped by hand", "caddy exited,postgres running,postgres-init exited", "-", "caddy exited"},
		{"one removed", "postgres running", "-", "caddy missing"},
		{"no container at all", "-", "-", "caddy missing,postgres missing"},
		{"one restarting", "caddy restarting,postgres running", "-", "-"},
		{"one created and never started", "caddy created,postgres running", "-", "caddy created"},
		{"a stopped copy next to a running one", "caddy exited,caddy running,postgres running", "-", "-"},
		{"only the services asked about", "caddy exited,postgres exited", "postgres", "postgres exited"},
	}
	for _, c := range cases {
		t.Run("stopped_services, "+c.description, func(t *testing.T) {
			t.Parallel()
			n, e := laNew(t)
			n.NodeDir = "nodes/test"
			ps := ""
			if c.containers != "-" {
				ps = strings.ReplaceAll(c.containers, ",", "\n") + "\n"
			}
			laDockerCompose(e, laStoppedCompose+"\n", ps)
			var services []string
			if c.services != "-" {
				services = sys.Fields(c.services)
			}
			expected := c.expected
			if expected == "-" {
				expected = ""
			}
			var output string
			var ok bool
			if code := laRun(func() { output, ok = n.StoppedServices("platform", services...) }); code != 0 || !ok {
				output = "failed: " + e.Err.String()
			}
			got := strings.ReplaceAll(output, "\n", ",")
			e.Check(got == expected, "prints '%s' (got '%s')", c.expected, got)
		})
	}

	t.Run("stopped_services, a service the project does not define", func(t *testing.T) {
		t.Parallel()
		n, e := laNew(t)
		laDockerCompose(e, laStoppedCompose, "")
		ok := false
		code := laRun(func() { _, ok = n.StoppedServices("platform", "ingot") })
		e.Check(code != 0 || !ok, "fails")
	})

	t.Run("stopped_services, the containers it lists", func(t *testing.T) {
		t.Parallel()
		n, e := laNew(t)
		n.NodeDir = "nodes/test"
		laDockerCompose(e, laStoppedCompose, "")
		n.StoppedServices("apps")
		e.Check(laCalled(e, "^docker ps -a --filter label=com.docker.compose.project=filone-apps "), "are the project's, by its compose label")
		e.Check(laCalled(e, " --filter label=com.docker.compose.oneoff=False "), "leave out one-off containers")
	})
}

func TestIsAppDataDir(t *testing.T) {
	t.Parallel()
	n, e := laNew(t)
	for _, dir := range []string{"/mnt/fil-one/piri", "/mnt/fil-one/piri-0", "/mnt/data/fil-one/piri/piri-12",
		"/var/lib/fil-one/ingot", "/mnt/data/fil-one/ingot/blobs"} {
		e.Check(n.IsAppDataDir(dir), "is_app_data_dir: accepts %s", dir)
	}
	for _, dir := range []string{"/mnt/data/fil-one/control", "/mnt/data/fil-one/ingot/segments", "/mnt/data/fil-one/blobs",
		"/mnt/data/fil-one/piri/blobs", "/mnt/fil-one/piri-x", "/mnt/fil-one"} {
		e.Check(!n.IsAppDataDir(dir), "is_app_data_dir: refuses %s", dir)
	}
}

// laSetInputs is set_inputs <budget> <endpoint> <path>: an endpoint of -
// leaves both object storage settings unset, as on a node whose Piris keep
// their blobs locally.
func laSetInputs(n *Node, budget, endpoint, path string) {
	n.Env.Set("INGOT_LOCAL_BLOB_MAX_BYTES", budget)
	if endpoint == "-" {
		n.Env.Unset("PIRI_S3_ENDPOINT")
		n.Env.Unset("PIRI_S3_PATH")
	} else {
		n.Env.Set("PIRI_S3_ENDPOINT", endpoint)
		n.Env.Set("PIRI_S3_PATH", path)
	}
}

func TestRequireAppsInputs(t *testing.T) {
	t.Parallel()
	// description | budget | endpoint | path | the name the refusal gives,
	// or - for a pass
	cases := []struct{ description, budget, endpoint, path, refused string }{
		{"budget 0", "0", "-", "", "INGOT_LOCAL_BLOB_MAX_BYTES"},
		{"budget empty", "", "-", "", "INGOT_LOCAL_BLOB_MAX_BYTES"},
		{"budget with a unit", "5GiB", "-", "", "INGOT_LOCAL_BLOB_MAX_BYTES"},
		{"budget negative", "-1", "-", "", "INGOT_LOCAL_BLOB_MAX_BYTES"},
		{"budget set, no object storage", "1000", "-", "", "-"},
		{"endpoint empty", "1000", "", "bucket/piri-0/", "PIRI_S3_ENDPOINT"},
		{"path empty", "1000", "https://objects.example", "", "PIRI_S3_PATH"},
		{"object storage configured", "1000", "https://objects.example", "bucket/piri-0/", "-"},
	}
	for _, c := range cases {
		t.Run("require_apps_inputs, "+c.description, func(t *testing.T) {
			t.Parallel()
			n, e := laNew(t)
			n.NodeDir = "nodes/test"
			laSetInputs(n, c.budget, c.endpoint, c.path)
			status := laRun(n.RequireAppsInputs)
			if c.refused == "-" {
				e.Check(status == 0, "passes")
			} else {
				e.Check(status != 0 && strings.Contains(e.Err.String(), c.refused), "refuses, naming %s", c.refused)
			}
		})
	}

	t.Run("node.env without object storage", func(t *testing.T) {
		t.Parallel()
		n, e := laNew(t)
		e.Check(!n.PiriUsesS3(), "is not a node whose Piris use it")
	})
	t.Run("object storage settings present but empty", func(t *testing.T) {
		t.Parallel()
		n, e := laNew(t)
		laSetInputs(n, "1000", "", "")
		e.Check(n.PiriUsesS3(), "is a node whose Piris use it")
	})

	for _, node := range []string{"staging/eu-central-3", "prod/us-east-2"} {
		t.Run(node, func(t *testing.T) {
			t.Parallel()
			n, e := laNew(t)
			laLoadNodeEnv(t, n, node)
			e.Check(laRun(n.RequireAppsInputs) == 0, "passes require_apps_inputs")
		})
	}

	t.Run("prod/us-east-2", func(t *testing.T) {
		t.Parallel()
		n, e := laNew(t)
		laLoadNodeEnv(t, n, "prod/us-east-2")
		e.Check(n.PiriUsesS3(), "is a node whose Piris use object storage")
		template := laReadRepo(t, "nodes/prod/us-east-2/apps/config/piri/piri-base-config.toml.tpl")
		for _, name := range []string{"PIRI_S3_ENDPOINT", "PIRI_S3_PATH", "PIRI_S3_ACCESS_KEY_ID", "PIRI_S3_SECRET_ACCESS_KEY"} {
			e.Check(strings.Contains(template, "${"+name+"}"), "its Piri base config renders %s", name)
		}
	})
}

// laBaoFields answers bao kv get for the external fields stored, as
// lib.test.sh's bao_has did from files.
func laBaoFields(n *Node, e *systest.Env, stored ...string) {
	n.Env.Set("BAO_TOKEN", "test-token")
	have := map[string]bool{}
	for _, f := range stored {
		have["external#"+f] = true
	}
	e.Run.OnFunc(func(c sys.Cmd) sys.Result {
		if !systest.Contains(c.Argv, "kv") {
			return laFail(2, "")
		}
		path := c.Argv[len(c.Argv)-1]
		for _, a := range c.Argv {
			if f, ok := strings.CutPrefix(a, "-field="); ok && have[path+"#"+f] {
				return laOK("value\n")
			}
		}
		return laFail(2, "No value found\n")
	}, "docker", "exec")
}

func TestRequireAppsSecrets(t *testing.T) {
	t.Parallel()
	// description | object storage | the external fields OpenBao holds | the
	// field the refusal names, or - for a pass
	cases := []struct{ description, objectStorage, stored, refused string }{
		{"no object storage, nothing stored", "no", "-", "chain_rpc_token"},
		{"no object storage, chain.love token stored", "no", "chain_rpc_token", "-"},
		{"object storage, access key id missing", "yes", "chain_rpc_token piri_s3_secret_access_key", "piri_s3_access_key_id"},
		{"object storage, secret key missing", "yes", "chain_rpc_token piri_s3_access_key_id", "piri_s3_secret_access_key"},
		{"object storage, chain.love token missing", "yes", "piri_s3_access_key_id piri_s3_secret_access_key", "chain_rpc_token"},
		{"object storage, all three stored", "yes", "chain_rpc_token piri_s3_access_key_id piri_s3_secret_access_key", "-"},
	}
	for _, c := range cases {
		t.Run("require_apps_secrets, "+c.description, func(t *testing.T) {
			t.Parallel()
			n, e := laNew(t)
			if c.objectStorage == "yes" {
				laSetInputs(n, "1000", "https://objects.example", "bucket/piri-0/")
			} else {
				laSetInputs(n, "1000", "-", "")
			}
			var stored []string
			if c.stored != "-" {
				stored = sys.Fields(c.stored)
			}
			laBaoFields(n, e, stored...)
			status := laRun(n.RequireAppsSecrets)
			if c.refused == "-" {
				e.Check(status == 0, "passes")
			} else {
				e.Check(status != 0 && strings.Contains(e.Err.String(), "external#"+c.refused), "refuses, naming %s", c.refused)
			}
		})
	}
}

func TestRequireStateMount(t *testing.T) {
	t.Parallel()
	// description | FILONE_STATE_DIR_IS_MOUNT, or - to leave it unset | the
	// state directory | what the refusal says, or - for a pass
	cases := []struct{ description, setting, stateDir, refused string }{
		{"required, state directory a mount point", "true", "mount", "-"},
		{"required, state directory on the control directory's filesystem", "true", "plain", "is not a mount point"},
		{"required, state directory missing", "true", "absent", "is not a mount point"},
		{"not required, state directory on the control directory's filesystem", "false", "plain", "-"},
		{"left out, state directory missing", "-", "absent", "-"},
		{"empty", "", "", "must be true or false"},
		{"not true or false", "yes", "mount", "must be true or false"},
	}
	for _, c := range cases {
		t.Run("require_state_mount, "+c.description, func(t *testing.T) {
			t.Parallel()
			n, e := laNew(t)
			n.StateDir = "/case/control/state"
			e.Mkdir("/case/control")
			if c.setting != "-" {
				n.Env.Set("FILONE_STATE_DIR_IS_MOUNT", c.setting)
			}
			switch c.stateDir {
			case "mount":
				e.Mkdir(n.StateDir)
				laMounts(e, n.StateDir)
			case "plain":
				e.Mkdir(n.StateDir)
			}
			status := laRun(n.RequireStateMount)
			if c.refused == "-" {
				e.Check(status == 0, "passes")
			} else {
				e.Check(status != 0 && strings.Contains(e.Err.String(), c.refused), "refuses, saying '%s'", c.refused)
			}
		})
	}
}

// laInitNode writes node.conf and the node's node.env for Init.
func laInitNode(e *systest.Env, nodeEnv string) {
	e.Write(NodeConf, "FILONE_NODE=test/node\nFILONE_CHECKOUT=/srv/infra-nodes\nFILONE_MACHINE=box-1\n")
	e.Write("/srv/infra-nodes/nodes/test/node/node.env", "FILONE_NODE=test/node\nREGION_LABEL=test-1\n"+nodeEnv)
	e.Mkdir(DefaultControlDir)
}

func TestFiloneInit(t *testing.T) {
	t.Parallel()
	// lib.test.sh checked the order of these lines in lib.sh; this checks
	// what the order is for.
	t.Run("filone_init", func(t *testing.T) {
		t.Parallel()
		t.Run("mount required", func(t *testing.T) {
			t.Parallel()
			e := systest.New(t)
			laInitNode(e, "FILONE_STATE_DIR_IS_MOUNT=true\n")
			n := New(e.Host)
			status := laRun(n.Init)
			e.Check(status != 0 && !e.Exists(DefaultControlDir+"/state"),
				"checks the state directory's mount before it creates the directory")
		})
		t.Run("node.conf's machine", func(t *testing.T) {
			t.Parallel()
			e := systest.New(t)
			laInitNode(e, "")
			n := New(e.Host)
			status := laRun(n.Init)
			e.Check(status == 0 && n.Env.Get("FILONE_MACHINE") == "box-1", "exports FILONE_MACHINE after it reads node.conf")
		})
	})
}

// The require_configured lines of deploy-apps.sh and deploy-platform.sh,
// which lib.test.sh read out of the scripts. The ports of those scripts must
// keep this list current.
var laRequireConfigured = [][2]string{
	{"PDP_VERIFIER_ADDRESS", "0x0000000000000000000000000000000000000000"},
	{"FWSS_VIEW_ADDRESS", "0x0000000000000000000000000000000000000000"},
	{"LOTUS_RPC_URL", "PLACEHOLDER"},
	{"OPERATOR_EMAIL", "PLACEHOLDER"},
	{"GRAFANA_LOGS_URL", "PLACEHOLDER"},
	{"GRAFANA_METRICS_URL", "PLACEHOLDER"},
}

func TestRequireConfigured(t *testing.T) {
	t.Parallel()
	// Each require_configured line run against each node's node.env. Every
	// node passes every one now.
	for _, node := range []string{"staging/eu-central-3", "prod/us-east-2"} {
		t.Run(node, func(t *testing.T) {
			t.Parallel()
			ships := strings.Contains("\n"+laReadRepo(t, "nodes/"+node+"/node.env"), "\nGRAFANA_LOGS_URL=")
			for _, line := range laRequireConfigured {
				// deploy-platform.sh checks the Grafana values only on a node
				// that ships its own telemetry, which staging does not.
				if strings.HasPrefix(line[0], "GRAFANA_") && !ships {
					continue
				}
				n, e := laNew(t)
				laLoadNodeEnv(t, n, node)
				result := "pass"
				if laRun(func() { n.RequireConfigured(line[0], line[1]) }) != 0 {
					result = "refuse"
				}
				e.Check(result == "pass", "%s %s: pass", line[0], line[1])
			}
		})
	}

	// No committed node.env holds a placeholder, so each line is also run
	// with its value set to the placeholder it names.
	t.Run("a value left at its placeholder", func(t *testing.T) {
		t.Parallel()
		for _, line := range laRequireConfigured {
			n, e := laNew(t)
			n.NodeDir = "nodes/staging/eu-central-3"
			n.Env.Set(line[0], line[1])
			result := "pass"
			if laRun(func() { n.RequireConfigured(line[0], line[1]) }) != 0 {
				result = "refuse"
			}
			e.Check(result == "refuse", "%s %s: refuse", line[0], line[1])
		}
	})
}

func TestPiriDID(t *testing.T) {
	t.Parallel()
	// laDID is piri_did_of <suffix> <url> <service>: the DID of a service,
	// or "" when it dies.
	did := func(t *testing.T, suffix, url, service string) string {
		n, _ := laNew(t)
		n.Name = "test-node"
		n.Env.Set("PIRI_HOSTNAME_SUFFIX", suffix)
		n.Env.Set("PIRI_PUBLIC_URL", url)
		out := ""
		laRun(func() { out = n.PiriDID(service) })
		return out
	}
	t.Run("piri_did", func(t *testing.T) {
		t.Parallel()
		check := func(ok bool, description string) {
			if !ok {
				t.Errorf("%s", description)
			}
		}
		check(did(t, "eu-central-3.staging.example.com", "", "piri-1") == "did:web:piri-1.eu-central-3.staging.example.com", "a Piri named by the hostname suffix")
		check(did(t, "", "https://piri.example.com", "piri") == "did:web:piri.example.com", "a single Piri with its own public URL")
		check(did(t, "", "https://piri.example.com/", "piri") == "did:web:piri.example.com", "a trailing slash is not part of the DID")
		check(did(t, "", "https://Piri.Example.com", "piri") == "did:web:piri.example.com", "the host is lower case")
		check(did(t, "", "https://piri.example.com:8443", "piri") == "did:web:piri.example.com%3A8443", "a port is percent-encoded")
		check(did(t, "", "https://piri.example.com:443", "piri") == "did:web:piri.example.com", "the default port is left out")
		for _, url := range []string{"http://piri.example.com", "https://piri.example.com/piri", "https://piri.example.com?x=1", "https://user@piri.example.com", "https://"} {
			check(did(t, "", url, "piri") == "", url+": refuse")
		}
	})
}
