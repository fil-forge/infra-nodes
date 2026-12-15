package backuppostgres

// The fake behind backup-postgres's tests, the port of walg.test.sh's stubs:
// docker answers pg_controldata, psql and `bao kv get` from the case's state,
// systemctl keeps the base backup timer's state, and every call is recorded
// by the fake runner. The node is a checkout's node directory and node.conf
// under the test's root, so Main runs filone_init's port as on a node.

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

const (
	sysid   = "7300000000000000001"
	nodeDir = "/opt/checkout/nodes/test/node"
	metrics = "/mnt/fil-one/control/state/metrics"
)

type fake struct {
	*systest.Env
	t *testing.T

	container    string
	sysid        string
	psqlState    string
	psqlArchiver string
	bao          map[string]string
	timerEnabled bool
	runStatus    int
	duringRun    func()
	status       int
}

// setup is a node that takes backups, with Postgres running cluster sysid as
// a primary with archiving on, an installed WAL-G of the pin, and a backup
// target in OpenBao.
func setup(t *testing.T, version, mode string) *fake {
	t.Helper()
	e := systest.New(t)
	f := &fake{
		Env: e, t: t,
		container: "cid-postgres", sysid: sysid, psqlState: "on f",
		bao: map[string]string{
			"bucket": "backups-bucket", "key_prefix": "us-east-2/", "aws_region": "us-east-2",
			"access_key_id": "AKIDEXAMPLE", "secret_access_key": "EXAMPLESECRET/NOTAKEY+0=",
		},
	}
	e.Write(node.NodeConf, "FILONE_NODE=test/node\nFILONE_CHECKOUT=/opt/checkout\n")
	e.Write(nodeDir+"/node.env", "FILONE_NODE=test/node\nFILONE_TAKES_BACKUPS=true\nWALG_VERSION="+version+"\nREGION_LABEL=us-east-2\n")
	versions := "# pinned images\n"
	if mode != "" {
		versions += "POSTGRES_ARCHIVE_MODE=" + mode + "\n"
	}
	e.Write(nodeDir+"/platform/versions.env", versions)
	e.Mkdir(metrics)
	e.Write(node.BaoTokenFile, "test-token\n")
	e.Write(node.DefaultHostCABundle, "-----BEGIN CERTIFICATE-----\ntest\n-----END CERTIFICATE-----\n")
	if version != "" {
		e.WriteMode(node.WalgLib+"/"+version+"/wal-g", "#!/bin/sh\n", 0o755)
	}
	e.Run.Default = f.answer
	return f
}

// backup runs backup-postgres as the timer would.
func (f *fake) backup() {
	f.Output.Reset()
	f.status = sys.Main(func() { Main(f.Host, nil) })
}

// passSeesSwitchDuringRun is a reconcile pass, run while the backup uploads:
// the off switch is set, a pass finds it, and it is cleared again.
func (f *fake) passSeesSwitchDuringRun() {
	f.duringRun = func() {
		f.Write(node.WalgDiscard, "")
		sys.Catch(func() {
			n := node.New(f.Host)
			n.Init()
			n.StampPostgresArchive()
		})
		f.Files.Remove(node.WalgDiscard)
	}
}

func (f *fake) answer(c sys.Cmd) sys.Result {
	argv := c.Argv
	if systest.HasPrefix(argv, "timeout", "-s", "KILL") {
		argv = argv[4:]
	}
	switch argv[0] {
	case "docker":
		return f.docker(argv[1:])
	case "systemctl":
		switch argv[1] {
		case "is-enabled":
			if !f.timerEnabled {
				return sys.Result{Code: 1}
			}
		case "show":
			return systest.OK("inactive\n")
		}
	}
	return sys.Result{}
}

func (f *fake) docker(args []string) sys.Result {
	line := strings.Join(args, " ")
	switch args[0] {
	case "ps":
		if f.container == "" {
			return sys.Result{}
		}
		return systest.OK(f.container + "\n")
	case "inspect":
		return systest.OK("sha256:postgres-image\n")
	case "rm":
		return sys.Result{}
	case "run":
		if f.duringRun != nil {
			f.duringRun()
		}
		return sys.Result{Code: f.runStatus}
	case "exec":
		switch {
		case strings.Contains(line, "pg_controldata"):
			return systest.OK("pg_control version number:            1800\nDatabase system identifier:           " + f.sysid + "\n")
		case strings.Contains(line, "printenv PGDATA"):
			return systest.OK("/var/lib/postgresql/18/docker\n")
		case strings.Contains(line, "pg_stat_archiver"):
			if f.psqlArchiver == "" {
				return sys.Result{Code: 2}
			}
			return systest.OK(f.psqlArchiver + "\n")
		case strings.Contains(line, "psql"):
			return systest.OK(f.psqlState + "\n")
		case strings.Contains(line, "kv get") && strings.Contains(line, "-format=json"):
			doc, _ := json.Marshal(map[string]any{"data": map[string]any{"data": f.bao}})
			return systest.OK(string(doc) + "\n")
		case strings.Contains(line, "kv get"):
			for _, a := range args {
				if field, ok := strings.CutPrefix(a, "-field="); ok {
					if v, has := f.bao[field]; has {
						return systest.OK(v)
					}
				}
			}
			return sys.Result{Code: 2}
		}
	}
	return sys.Result{Code: 2}
}

func (f *fake) called(pattern string) bool {
	re := regexp.MustCompile(pattern)
	for _, l := range f.Run.Lines() {
		if re.MatchString(l) {
			return true
		}
	}
	return false
}

func (f *fake) said(s string) bool { return strings.Contains(f.Output.String(), s) }

func (f *fake) recorded(archive string) bool {
	return f.Exists(node.PostgresBackupRecord()) && strings.TrimRight(f.Read(node.PostgresBackupRecord()), "\n") == archive
}

var stampLine = regexp.MustCompile(`(?m)^postgres_basebackup_last_success_timestamp [0-9]`)

func (f *fake) stamped() bool {
	return stampLine.MatchString(f.Read(metrics + "/postgres-backup.prom"))
}
