package node

// The fake behind the WAL archive's tests, the port of walg.test.sh's stubs:
// docker answers pg_controldata, psql and `bao kv get` from the case's state,
// systemctl keeps the base backup timer's state, and every call is recorded
// by the fake runner.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

const (
	lbSysid     = "7300000000000000001"
	lbPublicKey = "-----BEGIN PGP PUBLIC KEY BLOCK-----\n\nmQENBGNotARealKeyJustTheArmourTheChecksRead\n=AbCd\n-----END PGP PUBLIC KEY BLOCK-----"
	lbNodeDir   = "/opt/checkout/nodes/test/node"
)

// lbPrivateKey's armour is built from parts, so that no secret scanner takes
// the fixture for a key.
var lbPrivateKey = "-----BEGIN PGP " + "PRIV" + "ATE KEY BLOCK-----\n\nlQNotARealKeyJustTheArmourTheChecksRead\n-----END PGP " + "PRIV" + "ATE KEY BLOCK-----"

// lbWalg is one case: a node that takes backups, with Postgres running
// cluster lbSysid as a primary with archiving on, an installed WAL-G of the
// pin, and a backup target in OpenBao.
type lbWalg struct {
	*systest.Env
	t *testing.T
	n *Node

	container    string // what docker ps lists
	sysid        string // "" makes pg_controldata fail
	psqlState    string // "" makes the archive_mode query fail
	psqlArchiver string // "" makes the archiver query fail
	bao          map[string]string
	baoDown      bool
	baoJSONDown  bool
	timerEnabled bool
	serviceState string
	hangs        map[string]bool // docker ps, docker exec, psql
	runStatus    int
	duringRun    func()
}

func lbSetup(t *testing.T, version, mode string) *lbWalg {
	t.Helper()
	e := systest.New(t)
	w := &lbWalg{
		Env: e, t: t,
		container: "cid-postgres", sysid: lbSysid, psqlState: "on f",
		bao: map[string]string{
			"bucket": "backups-bucket", "key_prefix": "us-east-2/", "aws_region": "us-east-2",
			"access_key_id": "AKIDEXAMPLE", "secret_access_key": "EXAMPLESECRET/NOTAKEY+0=",
		},
		hangs: map[string]bool{},
	}
	versions := "# pinned images\n"
	if mode != "" {
		versions += "POSTGRES_ARCHIVE_MODE=" + mode + "\n"
	}
	e.Write(lbNodeDir+"/platform/versions.env", versions)
	e.Mkdir("/mnt/fil-one/control/state/metrics")
	e.Mkdir(SecretsDir)
	e.Write(BaoTokenFile, "test-token\n")
	e.Write(DefaultHostCABundle, "-----BEGIN CERTIFICATE-----\ntest\n-----END CERTIFICATE-----\n")
	if version != "" {
		e.WriteMode(WalgLib+"/"+version+"/wal-g", "#!/bin/sh\n", 0o755)
	}
	e.Env.Set("FILONE_TAKES_BACKUPS", "true")
	e.Env.Set("WALG_VERSION", version)
	e.Env.Set("REGION_LABEL", "us-east-2")
	e.Run.Default = w.answer
	w.n = lbNode(e.Host)
	return w
}

// lbNode is a Node as filone_init leaves it for the case's settings.
func lbNode(h *sys.Host) *Node {
	n := New(h)
	n.Name = "test/node"
	n.Checkout = "/opt/checkout"
	n.NodeDir = lbNodeDir
	n.StateDir = n.ControlDir + "/state"
	n.MetricsDir = n.StateDir + "/metrics"
	return n
}

// run calls a step as a script would, keeping its status and output.
func (w *lbWalg) run(fn func()) int {
	w.Output.Reset()
	w.Out.Reset()
	w.Err.Reset()
	return sys.Main(fn)
}

// answer is the fake docker, systemctl and chown.
func (w *lbWalg) answer(c sys.Cmd) sys.Result {
	argv := c.Argv
	if systest.HasPrefix(argv, "timeout", "-s", "KILL") {
		argv = argv[4:]
		// A Docker daemon that has stopped answering, killed at the deadline.
		if len(argv) > 1 && w.hangs[argv[1]] {
			return sys.Result{Code: 137}
		}
		if len(argv) > 1 && argv[1] == "exec" && w.hangs["psql"] && systest.Contains(argv, "psql") {
			return sys.Result{Code: 137}
		}
	}
	switch argv[0] {
	case "docker":
		return w.docker(c, argv[1:])
	case "systemctl":
		switch argv[1] {
		case "is-enabled":
			if !w.timerEnabled {
				return sys.Result{Code: 1}
			}
		case "enable":
			w.timerEnabled = true
		case "disable":
			w.timerEnabled = false
		case "show":
			if w.serviceState == "" {
				return systest.OK("inactive\n")
			}
			return systest.OK(w.serviceState + "\n")
		}
	}
	return sys.Result{}
}

func (w *lbWalg) docker(c sys.Cmd, args []string) sys.Result {
	line := strings.Join(args, " ")
	switch args[0] {
	case "ps":
		if w.container == "" {
			return sys.Result{}
		}
		return systest.OK(w.container + "\n")
	case "inspect":
		return systest.OK("sha256:postgres-image\n")
	case "rm":
		return sys.Result{}
	case "run":
		if w.duringRun != nil {
			w.duringRun()
		}
		return sys.Result{Code: w.runStatus}
	case "exec":
		switch {
		case strings.Contains(line, "pg_controldata"):
			if w.sysid == "" {
				return sys.Result{Code: 1}
			}
			return systest.OK("pg_control version number:            1800\nDatabase system identifier:           " + w.sysid + "\n")
		case strings.Contains(line, "printenv PGDATA"):
			return systest.OK("/var/lib/postgresql/18/docker\n")
		case strings.Contains(line, "pg_stat_archiver"):
			if w.psqlArchiver == "" {
				return sys.Result{Code: 2}
			}
			return systest.OK(w.psqlArchiver + "\n")
		case strings.Contains(line, "psql"):
			if w.psqlState == "" {
				return sys.Result{Code: 2}
			}
			return systest.OK(w.psqlState + "\n")
		case strings.Contains(line, "kv get") && strings.Contains(line, "-format=json"):
			if w.baoDown || w.baoJSONDown {
				return sys.Result{Code: 2}
			}
			doc, _ := json.Marshal(map[string]any{"data": map[string]any{"data": w.bao}})
			return systest.OK(string(doc) + "\n")
		case strings.Contains(line, "kv get"):
			if w.baoDown {
				return sys.Result{Code: 2}
			}
			for _, a := range args {
				if f, ok := strings.CutPrefix(a, "-field="); ok {
					if v, has := w.bao[f]; has {
						return systest.OK(v)
					}
				}
			}
			return sys.Result{Code: 2}
		}
	}
	return sys.Result{Code: 2}
}

// called is grep -E on the calls, as the shell tests' called was.
func (w *lbWalg) called(pattern string) bool {
	re := regexp.MustCompile(pattern)
	for _, l := range w.Run.Lines() {
		if re.MatchString(l) {
			return true
		}
	}
	return false
}

func (w *lbWalg) said(s string) bool { return strings.Contains(w.Output.String(), s) }

func (w *lbWalg) path(p string) string { return w.Files.Path(p) }

// configField is a field of the cluster's rendered config.
func (w *lbWalg) configField(field string) string {
	var m map[string]any
	_ = json.Unmarshal([]byte(w.Read(WalgDir+"/"+lbSysid+".json")), &m)
	s, _ := m[field].(string)
	return s
}

func (w *lbWalg) metric(line string) bool {
	for _, l := range strings.Split(w.Read(w.n.MetricsDir+"/postgres-archive.prom"), "\n") {
		if l == line {
			return true
		}
	}
	return false
}

func (w *lbWalg) noMetric(name string) bool {
	return !strings.Contains("\n"+w.Read(w.n.MetricsDir+"/postgres-archive.prom"), "\n"+name+" ")
}

var lbStampLine = regexp.MustCompile(`(?m)^postgres_basebackup_last_success_timestamp [0-9]`)

func (w *lbWalg) stamped() bool {
	return lbStampLine.MatchString(w.Read(w.n.MetricsDir + "/postgres-backup.prom"))
}

func (w *lbWalg) recorded(archive string) bool {
	return w.Exists(PostgresBackupRecord()) && strings.TrimRight(w.Read(PostgresBackupRecord()), "\n") == archive
}

func (w *lbWalg) record(archive string) {
	w.Write(PostgresBackupRecord(), archive+"\n")
}

// lbRepo is the checkout these tests run from.
func lbRepo(t testing.TB) string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "../../../.."))
}

// lbNodesPinningWalg is each node directory whose node.env pins WAL-G.
func lbNodesPinningWalg(t testing.TB) []string {
	envs, _ := filepath.Glob(filepath.Join(lbRepo(t), "nodes/*/*/node.env"))
	sort.Strings(envs)
	var out []string
	for _, env := range envs {
		data, err := os.ReadFile(env)
		if err != nil {
			t.Fatal(err)
		}
		if regexp.MustCompile(`(?m)^WALG_VERSION=`).Match(data) {
			out = append(out, filepath.Dir(env))
		}
	}
	return out
}
