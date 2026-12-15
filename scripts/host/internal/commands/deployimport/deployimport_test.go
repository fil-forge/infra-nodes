package deployimport

// The port of scripts/host/tests/deploy-import.test.sh, and of the eight
// deploy-import.sh checks of lib.test.sh. Each case starts from an earlier
// deploy, which stands for the hashes the bash test recorded: the files it
// rendered and the hashes it recorded are what this run finds.

import (
	"os"
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
)

const (
	pgbouncerIni = PgbouncerSecrets + "/pgbouncer.ini"
	serviceEnv   = node.SecretsDir + "/import-service.env"
	retry        = state + "/import-retry"
)

// after is a case that starts after a deploy with replicas, "" for one
// process, which must succeed.
func after(t *testing.T, replicas string) *fake {
	t.Helper()
	f := newFake(t)
	f.replicas = replicas
	f.prior()
	return f
}

// hasLine reports whether a file under the root holds line.
func (f *fake) hasLine(p, line string) bool {
	for _, l := range strings.Split(f.Read(p), "\n") {
		if l == line {
			return true
		}
	}
	return false
}

func TestReplicas(t *testing.T) {
	t.Parallel()

	t.Run("two replicas, nothing changed", func(t *testing.T) {
		t.Parallel()
		f := after(t, "2")
		serviceHash := f.inode(state + "/apps-import-service.sha256")
		recordedBeforeLB, lbHashAtHealthy := false, uint64(0)
		f.onEvent = func(event string) {
			if strings.HasSuffix(event, " up -d --no-recreate --no-deps import-lb") {
				recordedBeforeLB = f.inode(state+"/apps-import-service.sha256") != serviceHash
			}
			if event == "healthy import-lb" && lbHashAtHealthy == 0 {
				lbHashAtHealthy = f.inode(state + "/apps-import-lb.sha256")
			}
		}
		f.deploy()
		f.Check(f.status == 0, "succeeds")
		f.Check(f.before(`^image-check registry.example/import:v1@`, `^compose .* up `),
			"asks the image whether it keeps its state in the ledger before starting anything")
		f.Check(f.Read(pgbouncerIni) == "pool=90 clients=180 db=ledger\n", "sizes PgBouncer's pool by the replica count")
		f.Check(f.Read(PgbouncerSecrets+"/userlist.txt") == "\"import\" \"value\"\n", "writes PgBouncer's auth file")
		f.Check(f.called(`^chown 998:996 [^ ]*/import-pgbouncer/pgbouncer.ini [^ ]*/import-pgbouncer/userlist.txt$`),
			"gives PgBouncer's config and auth file to its user")
		f.Check(f.before(`^firewall$`, `^install -d -m 0555 [^ ]*/secrets/import-lb$`),
			"creates the load balancer's bind only after loading the firewall table")
		f.Check(f.hasLine(serviceEnv, "dsn=host=import-pgbouncer port=6432 dbname=ledger user=import sslmode=disable connect_timeout=10"),
			"points the replicas at PgBouncer, without TLS on the local hop")
		f.Check(f.notCalled(`^network-inspect$`), "derives no fixed address")
		f.Check(f.called(`^compose .*`+replicaFile+` up -d --no-recreate --no-deps import-pgbouncer$`), "starts PgBouncer with the replica file")
		f.Check(f.before(`^healthy import-pgbouncer$`, ` up .* import-service$`), "waits for PgBouncer before starting the replicas")
		f.Check(f.called(`^compose .*`+replicaFile+` up -d --no-recreate --no-deps import-service$`), "starts the replicas with the replica file")
		f.Check(f.before(`^healthy import-service$`, ` up .* import-lb$`), "waits for the replicas before starting the load balancer")
		f.Check(recordedBeforeLB, "records the replicas before starting the load balancer")
		f.Check(f.called(`^compose .*`+replicaFile+` up -d --no-recreate --no-deps import-lb$`), "starts the load balancer with the replica file")
		f.Check(lbHashAtHealthy != 0 && f.inode(state+"/apps-import-lb.sha256") != lbHashAtHealthy,
			"records the load balancer once it is healthy")
		f.Check(f.notCalled(`^restart `), "restarts nothing")
		f.Check(f.notCalled(`^remove `), "removes nothing")
		f.Check(!f.Exists(retry), "leaves no retry")
	})

	t.Run("an image that keeps its state in memory", func(t *testing.T) {
		t.Parallel()
		f := after(t, "2")
		f.inMemory = true
		f.deploy()
		f.Check(f.status != 0, "fails")
		f.Check(f.said("keeps its imports in process memory"), "says why")
		f.Check(f.notCalled(` up `), "starts nothing")
		f.Check(f.Exists(retry), "leaves the retry")
	})

	t.Run("a replica count out of range", func(t *testing.T) {
		t.Parallel()
		f := after(t, "2")
		f.replicas = "17"
		f.deploy()
		f.Check(f.status != 0, "fails")
		f.Check(f.said("set a number from 2 to 16"), "says why")
		f.Check(f.notCalled(` up `), "starts nothing")
	})

	t.Run("a changed PgBouncer config", func(t *testing.T) {
		t.Parallel()
		f := after(t, "2")
		os.Remove(f.Files.Path(pgbouncerIni))
		f.WriteMode(pgbouncerIni, "an earlier config\n", 0o400)
		f.deploy()
		f.Check(f.status == 0, "succeeds")
		f.Check(f.called(`up -d --force-recreate --no-deps import-pgbouncer$`), "recreates PgBouncer")
		f.Check(f.called(`up -d --no-recreate --no-deps import-service$`), "leaves the replicas, which connect anew for every request")
		f.Check(f.called(`up -d --no-recreate --no-deps import-lb$`), "leaves the load balancer")
	})

	t.Run("one of two replicas unhealthy, nothing changed", func(t *testing.T) {
		t.Parallel()
		f := after(t, "2")
		f.unhealthy["id-import-service-2"] = true
		f.deploy()
		f.Check(f.status == 0, "succeeds")
		f.Check(f.called(`^restart id-import-service-2$`), "restarts the unhealthy replica")
		f.Check(f.notCalled(`^restart id-import-service-1$`), "leaves the healthy one")
		f.Check(f.notCalled(`force-recreate --no-deps import-service$`), "recreates no replica")
		f.Check(f.before(`^restart id-import-service-2$`, `up -d --no-recreate --no-deps import-service$`),
			"then brings the service to its replica count")
	})

	t.Run("a PgBouncer that never turns healthy", func(t *testing.T) {
		t.Parallel()
		f := after(t, "2")
		recorded := f.inode(state + "/apps-import-pgbouncer.sha256")
		f.broken["import-pgbouncer"] = true
		f.deploy()
		f.Check(f.status != 0, "fails")
		f.Check(f.notCalled(` up .* import-service$`), "starts no replica")
		f.Check(f.inode(state+"/apps-import-pgbouncer.sha256") == recorded, "does not record PgBouncer")
		f.Check(f.Exists(retry), "leaves the retry")
	})
}

// leftFromReplicas is what a replica deploy left behind a one-process
// deploy: the load balancer and PgBouncer, their directories on the tmpfs
// and their recorded hashes.
func (f *fake) leftFromReplicas() {
	f.containers["filone-import-lb"] = true
	f.containers["filone-import-pgbouncer"] = true
	f.Mkdir(LBGate)
	f.Write(pgbouncerIni, "pool=90\n")
	f.Write(state+"/apps-import-lb.sha256", "hash\n")
	f.Write(state+"/apps-import-pgbouncer.sha256", "hash\n")
}

func TestOneProcess(t *testing.T) {
	t.Parallel()

	t.Run("back to one process", func(t *testing.T) {
		t.Parallel()
		f := after(t, "")
		f.leftFromReplicas()
		f.deploy()
		f.Check(f.status == 0, "succeeds")
		f.Check(f.notCalled(`^image-check `), "asks the image nothing")
		f.Check(f.called(`^network-inspect$`), "derives the fixed address")
		f.Check(f.notCalled(`^install -d -m 0500 -o 998 `), "renders no PgBouncer config")
		f.Check(f.hasLine(serviceEnv, "dsn=host=db.example dbname=ledger user=import sslmode=verify-full"),
			"gives the service the ledger's own DSN")
		f.Check(f.before(`^remove filone-import-lb$`, ` up .* import-service$`), "removes the load balancer before starting the service")
		f.Check(f.called(`^remove filone-import-pgbouncer$`), "removes PgBouncer")
		f.Check(!f.Exists(state+"/apps-import-lb.sha256"), "forgets the load balancer's hash")
		f.Check(!f.Exists(state+"/apps-import-pgbouncer.sha256"), "forgets PgBouncer's hash")
		f.Check(!f.Exists(PgbouncerSecrets), "removes PgBouncer's files")
		f.Check(!f.Exists(LBGate), "removes the load balancer's bind, so a reboot cannot start it")
		f.Check(f.called(`^compose up -d --no-recreate --no-deps import-service$`), "starts the service without the replica file")
		f.Check(f.notCalled(` up .* import-lb$`), "starts no load balancer")
	})

	t.Run("one process, unhealthy, nothing changed", func(t *testing.T) {
		t.Parallel()
		f := after(t, "")
		f.unhealthy["id-import-service"] = true
		f.deploy()
		f.Check(f.status == 0, "succeeds")
		f.Check(f.called(`^compose up -d --force-recreate --no-deps import-service$`), "recreates it, as before replicas")
		f.Check(f.notCalled(`^restart `), "restarts nothing")
	})
}

func TestBucketList(t *testing.T) {
	t.Parallel()

	t.Run("a bucket list in OpenBao", func(t *testing.T) {
		t.Parallel()
		f := after(t, "")
		f.buckets = "estate-p001 did:key:z6MkOne\nestate-p002 did:key:z6MkTwo"
		f.deploy()
		f.Check(f.status == 0, "succeeds")
		f.Check(f.Read(ServiceSecrets+"/buckets") == f.buckets+"\n", "renders the list for the service, with a final newline")
		f.Check(f.hasLine(serviceEnv, "buckets_file=/run/import/buckets"), "points the service at it")
		f.Check(f.called(`^chown 10001:10001 .*/import-service/buckets`), "gives it to the service's user")
	})

	t.Run("a bucket list that names a bucket twice", func(t *testing.T) {
		t.Parallel()
		f := after(t, "")
		f.buckets = "estate-p001 did:key:z6MkOne\nestate-p001 did:key:z6MkTwo"
		f.deploy()
		f.Check(f.status != 0, "fails")
		f.Check(f.said("line 2 lists estate-p001 again"), "says why")
		f.Check(f.notCalled(` up `), "starts nothing")
	})

	t.Run("no bucket list, after one was rendered", func(t *testing.T) {
		t.Parallel()
		f := newFake(t)
		f.buckets = "estate-p001 did:key:z6MkOne"
		f.prior()
		f.buckets = ""
		f.deploy()
		f.Check(f.status == 0, "succeeds")
		f.Check(!f.Exists(ServiceSecrets+"/buckets"), "removes the rendered list")
		f.Check(f.hasLine(serviceEnv, "buckets_file="), "leaves the service's setting empty")
		f.Check(f.called(`^compose up -d --force-recreate --no-deps import-service$`), "recreates the service, which read the list at start")
	})
}

func TestPlaceholders(t *testing.T) {
	t.Parallel()

	t.Run("a setting back to a placeholder, with replicas", func(t *testing.T) {
		t.Parallel()
		f := after(t, "2")
		f.placeholder = true
		f.deploy()
		f.Check(f.status == 0, "succeeds")
		f.Check(f.said("IMPORT_SERVICE_LEASE_HOLDER"), "says which")
		f.Check(f.called(`^remove filone-import-lb$`), "removes the load balancer")
		f.Check(f.called(`^remove filone-import-pgbouncer$`), "removes PgBouncer")
		f.Check(f.called(`^remove id-import-service-1$`) && f.called(`^remove id-import-service-2$`), "removes the replicas")
		f.Check(!f.Exists(PgbouncerSecrets), "removes PgBouncer's files")
		f.Check(!f.Exists(LBGate), "removes the load balancer's bind")
		f.Check(f.notCalled(` up `), "starts nothing")
	})
}

// The six files rendered through the hash-forgetting render, and the site
// secret, each of which forgets the recorded hash when it changes.
var renderedFiles = []string{
	ServiceSecrets + "/server.pem", ServiceSecrets + "/server-key.pem", ServiceSecrets + "/client-ca.pem",
	ServiceSecrets + "/pgpass", ServiceSecrets + "/s3-secret-key", serviceEnv,
}

// forgets reports whether a run that finds file changed, and stops after it
// has rendered, leaves the service's hash forgotten: "" changes no file.
func forgets(t *testing.T, file string) bool {
	f := after(t, "")
	if file != "" {
		os.Remove(f.Files.Path(file))
		f.WriteMode(file, "an earlier render\n", 0o400)
	}
	f.imageAbsent, f.loginFails = true, true
	f.deploy()
	if f.status == 0 || !f.said("could not log in") {
		t.Fatalf("the run did not stop at the login:\n%s", f.Output.String())
	}
	return !f.Exists(state + "/apps-import-service.sha256")
}

// The checks of lib.test.sh that read deploy-import.sh's text, made on what
// it does.
func TestLibChecks(t *testing.T) {
	t.Parallel()
	t.Run("deploy-import.sh", func(t *testing.T) {
		t.Parallel()

		f := after(t, "")
		f.placeholder = true
		f.deploy()
		f.Check(f.called(`^remove filone-import-service$`), "removes the service while a setting is a placeholder")

		every := true
		for _, file := range append(renderedFiles, ServiceSecrets+"/site-secret") {
			every = every && forgets(t, file)
		}
		f.Check(every, "renders every secret through forget_hash_on_change")
		f.Check(!forgets(t, ""), "defines render() through forget_hash_on_change")

		six := true
		for _, file := range renderedFiles {
			six = six && forgets(t, file)
		}
		f.Check(six, "renders all six files that way")
		f.Check(forgets(t, ServiceSecrets+"/site-secret"), "renders the site secret that way too")

		g := after(t, "")
		g.deploy()
		g.Check(g.called(`^chown 10001:10001 .*/import-service/site-secret`),
			"renders the site secret before giving the files to the service's user")
		keys := false
		for _, l := range g.Run.Lines() {
			keys = keys || strings.Contains(l, "keys_role_id") || strings.Contains(l, "keys_secret_id") || strings.Contains(l, "KEYS_ADDR")
		}
		for _, c := range g.Run.Calls() {
			for _, kv := range c.Env {
				keys = keys || strings.HasPrefix(kv, "KEYS_ADDR=")
			}
		}
		g.Check(!keys, "reads no key service login")
	})
}
