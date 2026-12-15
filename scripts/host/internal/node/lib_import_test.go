package node

import (
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

// laImportCase is import_case: a Node with prod/us-east-2's node.env loaded,
// as Init loads it, and the node directory's versions.env copied so it can be
// edited.
func laImportCase(t *testing.T) (*Node, *systest.Env) {
	n, e := laNew(t)
	laLoadNodeEnv(t, n, "prod/us-east-2")
	e.Write(n.NodeDir+"/apps/versions.env", laReadRepo(t, "nodes/prod/us-east-2/apps/versions.env"))
	return n, e
}

// laPinImage is pin_image <reference>.
func laPinImage(n *Node, e *systest.Env, reference string) {
	p := n.NodeDir + "/apps/versions.env"
	var kept []string
	for _, l := range sys.Lines(e.Read(p)) {
		if !strings.HasPrefix(l, "IMPORT_SERVICE_IMAGE=") {
			kept = append(kept, l)
		}
	}
	e.Write(p, strings.Join(append(kept, "IMPORT_SERVICE_IMAGE="+reference), "\n")+"\n")
}

var laConfigured = []string{"IMPORT_SERVICE_ALLOWED_CLIENTS=box-1", "IMPORT_SERVICE_LEASE_HOLDER=site-a",
	"IMPORT_SERVICE_S3_BUCKET=packs", "IMPORT_SERVICE_RECOVERY_PUBLIC_KEY=00ff"}

// laPlaceholders is placeholders [NAME=value...]: what
// ImportServicePlaceholders names, a line each.
func laPlaceholders(n *Node, assignments ...string) string {
	for _, a := range assignments {
		k, v, _ := strings.Cut(a, "=")
		n.Env.Set(k, v)
	}
	return strings.Join(n.ImportServicePlaceholders(), "\n")
}

func TestImportServicePlaceholders(t *testing.T) {
	t.Parallel()
	pin := "registry.example/import:v1@sha256:" + strings.Repeat("0", 64)
	t.Run("prod/us-east-2 as committed", func(t *testing.T) {
		t.Parallel()
		n, e := laImportCase(t)
		e.Check(laPlaceholders(n) == "", "names nothing")
	})
	t.Run("every setting and the pin filled", func(t *testing.T) {
		t.Parallel()
		n, e := laImportCase(t)
		laPinImage(n, e, pin)
		e.Check(laPlaceholders(n, laConfigured...) == "", "names nothing")
	})
	t.Run("one setting left", func(t *testing.T) {
		t.Parallel()
		n, e := laImportCase(t)
		laPinImage(n, e, pin)
		e.Check(laPlaceholders(n, append(laConfigured, "IMPORT_SERVICE_LEASE_HOLDER=PLACEHOLDER")...) == "IMPORT_SERVICE_LEASE_HOLDER", "names it")
		e.Check(laPlaceholders(n, append(laConfigured, "IMPORT_SERVICE_S3_BUCKET=")...) == "IMPORT_SERVICE_S3_BUCKET", "names an empty one too")
	})
	t.Run("pin left", func(t *testing.T) {
		t.Parallel()
		n, e := laImportCase(t)
		laPinImage(n, e, "PLACEHOLDER")
		e.Check(laPlaceholders(n, laConfigured...) == "IMPORT_SERVICE_IMAGE", "names the image")
	})

	// The deploy that waits on Piri and Ingot leaves the service to
	// deploy-import.sh. lib.test.sh asked a real docker compose for the
	// committed compose.yml's services; this reads them from the file.
	t.Run("the apps deploy's services", func(t *testing.T) {
		t.Parallel()
		n, e := laImportCase(t)
		var services []string
		inServices := false
		top := regexp.MustCompile(`^  ([a-z0-9-]+):`)
		for _, l := range strings.Split(laReadRepo(t, "nodes/prod/us-east-2/apps/compose.yml"), "\n") {
			switch {
			case l == "services:":
				inServices = true
			case l != "" && l[0] != ' ' && l[0] != '#':
				inServices = false
			case inServices && top.MatchString(l):
				services = append(services, top.FindStringSubmatch(l)[1])
			}
		}
		e.Run.On(laOK(strings.Join(services, "\n")+"\n"), "docker", "compose")
		core := strings.Join(n.AppsCoreServices(), "\n")
		e.Check(!laHasLine(core, "import-service"), "leave the import service out")
		e.Check(!laHasLine(core, "import-lb"), "leave its load balancer out")
		e.Check(!laHasLine(core, "import-pgbouncer"), "leave its PgBouncer out")
		e.Check(laHasLine(core, "ingot"), "keep Ingot")
		e.Check(laHasLine(core, "piri-0"), "keep the Piri")
	})
}

func TestImportHelpers(t *testing.T) {
	t.Parallel()
	n, _ := laNew(t)
	check := func(t *testing.T, ok bool, format string, args ...any) {
		t.Helper()
		if !ok {
			t.Errorf(format, args...)
		}
	}
	address := func(subnet string) (string, bool) {
		var b strings.Builder
		m := *n
		h := *n.Host
		h.Stderr = &b
		m.Host = &h
		return m.ImportServiceAddress(subnet)
	}

	t.Run("the import service's address on the filone network", func(t *testing.T) {
		t.Parallel()
		a, _ := address("172.18.0.0/16")
		check(t, a == "172.18.255.254", "is the last usable address of a /16")
		a, _ = address("192.0.2.0/30")
		check(t, a == "192.0.2.2", "is the last usable address of a /30")
		_, ok := address("192.0.2.0/31")
		check(t, !ok, "refuses a network with no room")
		_, ok = address("2001:db8::/64")
		check(t, !ok, "refuses an IPv6 network")
		_, ok = address("filone")
		check(t, !ok, "refuses something that is no network")
	})

	t.Run("the ledger's password file line", func(t *testing.T) {
		t.Parallel()
		check(t, n.ImportPgpassLine("plain") == "*:*:*:*:plain", "matches any host, port, database and user")
		check(t, n.ImportPgpassLine(`a:b\c`) == `*:*:*:*:a\:b\\c`, "escapes a colon and a backslash")
	})

	t.Run("a ledger DSN carrying a password", func(t *testing.T) {
		t.Parallel()
		for _, dsn := range []string{"host=db.example dbname=ledger password=x", "host=db.example PASSWORD=x",
			"postgresql://import:x@db.example/ledger", "postgresql://db.example/ledger?password=x"} {
			check(t, n.LedgerDSNHasPassword(dsn), "is refused: %s", dsn)
		}
		for _, dsn := range []string{"host=db.example dbname=ledger user=import", "postgresql://import@db.example/ledger",
			"postgresql://import@db.example:5432/ledger", "postgresql://db.example:5432/ledger"} {
			check(t, !n.LedgerDSNHasPassword(dsn), "is accepted without one: %s", dsn)
		}
	})

	t.Run("the import service's recovery public key", func(t *testing.T) {
		t.Parallel()
		for _, key := range []string{"00ff", "00FFab"} {
			check(t, n.ImportRecoveryKeyIsHex(key), "is accepted: %s", key)
		}
		for _, key := range []string{"", "0ff", "00f", "00fg", "00 ff", "0x00ff"} {
			check(t, !n.ImportRecoveryKeyIsHex(key), "is refused: '%s'", key)
		}
	})

	t.Run("the import service's replica count", func(t *testing.T) {
		t.Parallel()
		v, ok := n.ImportServiceReplicas("")
		check(t, ok && v == "", "is nothing when empty, one process")
		for _, count := range []string{"2", "16"} {
			v, ok := n.ImportServiceReplicas(count)
			check(t, ok && v == count, "is accepted: %s", count)
		}
		for _, count := range []string{"0", "1", "17", "02", "x", "2x", " 2"} {
			_, ok := n.ImportServiceReplicas(count)
			check(t, !ok, "is refused: '%s'", count)
		}
	})
}

func TestLedgerDSNFields(t *testing.T) {
	t.Parallel()
	t.Run("the ledger DSN's fields for PgBouncer", func(t *testing.T) {
		t.Parallel()
		fields := func(dsn string) (string, string, bool) {
			n, e := laNew(t)
			lines, ok := n.LedgerDSNFields(dsn)
			return strings.Join(lines, "\n"), e.Err.String(), ok
		}
		hasField := func(dsn, line string) bool {
			out, _, _ := fields(dsn)
			return laHasLine(out, line)
		}
		refusedNaming := func(dsn, text string) bool {
			_, stderr, ok := fields(dsn)
			return !ok && strings.Contains(stderr, text)
		}
		check := func(ok bool, description string) {
			t.Helper()
			if !ok {
				t.Errorf("%s", description)
			}
		}
		dsn := "host=db.example port=5433 dbname=ledger user=import sslmode=verify-full"
		check(hasField(dsn, "LEDGER_HOST=db.example"), "reads the host")
		check(hasField(dsn, "LEDGER_PORT=5433"), "reads the port")
		check(hasField(dsn, "LEDGER_DBNAME=ledger"), "reads the database")
		check(hasField(dsn, "LEDGER_USER=import"), "reads the user")
		check(hasField("host=db.example dbname=ledger user=import sslmode=verify-full", "LEDGER_PORT=5432"), "takes 5432 for a port it does not name")
		check(hasField(dsn, "LEDGER_CONNECT_TIMEOUT=10"), "takes ten seconds for a connect timeout it does not name")
		check(hasField(dsn+" connect_timeout=7", "LEDGER_CONNECT_TIMEOUT=7"), "reads a connect timeout")
		check(hasField("host = db.example dbname= ledger user =import sslmode=verify-full", "LEDGER_DBNAME=ledger"), "reads spaces around the equals sign as libpq does")
		check(hasField(dsn, "LEDGER_TCP_KEEPALIVE=1"), "keeps libpq's keepalive defaults when it names none")
		check(hasField(dsn, "LEDGER_TCP_KEEPIDLE=0"), "leaves the keepalive timings to the system when it names none")
		keepalive := dsn + " keepalives=1 keepalives_idle=60 keepalives_interval=15 keepalives_count=4"
		check(hasField(keepalive, "LEDGER_TCP_KEEPALIVE=1"), "maps keepalives")
		check(hasField(keepalive, "LEDGER_TCP_KEEPIDLE=60"), "maps keepalives_idle")
		check(hasField(keepalive, "LEDGER_TCP_KEEPINTVL=15"), "maps keepalives_interval")
		check(hasField(keepalive, "LEDGER_TCP_KEEPCNT=4"), "maps keepalives_count")
		check(hasField(dsn, "LEDGER_CONNECT_QUERY="), "has no connect query without options")
		check(hasField(dsn+" options=-cstatement_timeout=15s", "LEDGER_CONNECT_QUERY=connect_query='SET statement_timeout = ''15s'''"), "turns options into a connect query, quoted for PgBouncer")
		check(hasField(dsn+" options=--lock-timeout=5s", "LEDGER_CONNECT_QUERY=connect_query='SET lock_timeout = ''5s'''"), "reads the --name=value form of options too")
		check(hasField(dsn+" application_name=import", "LEDGER_APPLICATION_NAME=import"), "keeps the application name")
		check(hasField(dsn+" sslrootcert=/etc/roots.pem", "LEDGER_HOST=db.example"), "accepts a root certificate path, which PgBouncer replaces with its own")
		check(refusedNaming("host=db.example dbname=ledger user=import sslmode=require", "verify-full"), "refuses sslmode require, which PgBouncer would tighten unasked")
		check(refusedNaming("host=db.example dbname=ledger user=import", "verify-full"), "refuses a DSN without sslmode")
		check(refusedNaming(dsn+" target_session_attrs=read-write", "target_session_attrs"), "refuses a keyword it does not map, naming it")
		check(refusedNaming(dsn+" password=x", "password"), "refuses a password keyword")
		check(refusedNaming("postgresql://import@db.example/ledger", "keyword form"), "refuses a URI")
		check(refusedNaming("host=db.example dbname=ledger sslmode=verify-full", "user"), "refuses a DSN without a user")
		check(refusedNaming("host=db.example user=import sslmode=verify-full", "dbname"), "refuses a DSN without a database")
		check(refusedNaming("host=a.example,b.example dbname=ledger user=import sslmode=verify-full", "host"), "refuses several hosts")
		check(refusedNaming(dsn+" port=x", "port"), "refuses a port that is no number")
		check(refusedNaming(dsn+" connect_timeout=0", "connect_timeout"), "refuses a connect timeout below one second")
		check(refusedNaming(dsn+" options=-c", "options"), "refuses options it cannot turn into one SET")
		check(refusedNaming(`host=db\.example dbname=ledger user=import sslmode=verify-full`, "backslash"), "refuses a backslash, which libpq reads as an escape")
	})

	t.Run("the ledger DSN's fields, exported for the PgBouncer template", func(t *testing.T) {
		t.Parallel()
		n, e := laNew(t)
		laRun(func() {
			n.ImportLedgerFieldsExport("filone/import-service#ledger_dsn", "host=db.example dbname=ledger user=import sslmode=verify-full")
		})
		got := fmt.Sprintf("%s %s %s %s [%s]", n.Getenv("LEDGER_HOST"), n.Getenv("LEDGER_DBNAME"), n.Getenv("LEDGER_USER"), n.Getenv("LEDGER_PORT"), n.Getenv("LEDGER_CONNECT_QUERY"))
		e.Check(got == "db.example ledger import 5432 []", "exports each field")

		m, f := laNew(t)
		status := laRun(func() { m.ImportLedgerFieldsExport("filone/import-service#ledger_dsn", "host=db.example") })
		f.Check(status != 0 && strings.Contains(f.Err.String(), "filone/import-service#ledger_dsn"), "stops on a refused DSN, naming the field")
	})

	t.Run("PgBouncer's pool", func(t *testing.T) {
		t.Parallel()
		n, e := laNew(t)
		n.ImportPgbouncerPoolExport(2)
		e.Check(n.Getenv("IMPORT_PGBOUNCER_POOL")+" "+n.Getenv("IMPORT_PGBOUNCER_CLIENTS") == "90 180", "is 45 server connections a replica, and twice that in clients")
	})

	t.Run("PgBouncer's auth file line", func(t *testing.T) {
		t.Parallel()
		n, e := laNew(t)
		e.Check(n.ImportPgbouncerAuthLine("import", "p w") == `"import" "p w"`, "quotes the user and password")
		e.Check(n.ImportPgbouncerAuthLine(`a"b`, `c"d`) == `"a""b" "c""d"`, "doubles a double quote")
	})
}

// --- The site secret file ----------------------------------------------------

const laSiteSecret = SecretsDir + "/site-secret"

// laWriteSiteSecret is write_site_secret <base64>: ImportSiteSecretFile's
// status, 0 for a change and 1 for none, as the bash function returned it,
// or the status it died with.
func laWriteSiteSecret(n *Node, value string) int {
	changed := false
	if code := laRun(func() {
		changed = n.ImportSiteSecretFile("filone/import-service#site_secret", laSiteSecret, value)
	}); code != 0 {
		return code
	}
	if changed {
		return 0
	}
	return 1
}

// laNoTempLeft is no_temp_left: nothing but the site secret in the tmpfs.
func laNoTempLeft(e *systest.Env) bool {
	names, _ := e.Files.ReadDir(SecretsDir)
	for _, name := range names {
		if strings.HasPrefix(name, ".") {
			return false
		}
	}
	return true
}

// laServiceReads is service_reads: the service's own check of a site secret
// file, Python's strict decoder on the stripped bytes, which
// TestLibPythonParity compares with Python itself.
func laServiceReads(e *systest.Env) bool {
	secret, err := base64.StdEncoding.DecodeString(strings.Trim(e.Read(laSiteSecret), " \t\n\r\v\f"))
	return err == nil && len(secret) == 32
}

// laRefusedUnwritten is refused_unwritten <value>: the checks every refusal
// passes.
func laRefusedUnwritten(e *systest.Env, status int, value string) {
	e.T.Helper()
	e.Check(status != 0, "is refused")
	e.Check(strings.Contains(e.Err.String(), "filone/import-service#site_secret"), "names the field")
	e.Check(!strings.Contains(e.Output.String(), value), "does not print the value")
	e.Check(!e.Exists(laSiteSecret), "writes no file")
	e.Check(laNoTempLeft(e), "leaves no temp file")
}

func TestImportSiteSecretFile(t *testing.T) {
	t.Parallel()
	secretA := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 32)))
	secretB := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("b", 32)))

	t.Run("a site secret, first written", func(t *testing.T) {
		t.Parallel()
		n, e := laNew(t)
		e.Check(laWriteSiteSecret(n, secretA) == 0, "reports the change")
		e.Check(e.Read(laSiteSecret) == secretA+"\n", "holds the base64 OpenBao holds, with a newline")
		e.Check(laServiceReads(e), "is a file the service reads")
		e.Check(e.Mode(laSiteSecret) == 0o400, "is read-only to its owner alone")
		e.Check(laNoTempLeft(e), "leaves no temp file")
		e.Check(laWriteSiteSecret(n, secretA) == 1, "reports no change when written again")
		e.Check(laNoTempLeft(e), "leaves no temp file then either")
		e.Check(laWriteSiteSecret(n, secretB) == 0, "reports a changed secret as a change")
		e.Check(e.Read(laSiteSecret) == secretB+"\n", "holds the changed secret")
	})

	t.Run("a site secret with whitespace around the base64", func(t *testing.T) {
		t.Parallel()
		n, e := laNew(t)
		e.Check(laWriteSiteSecret(n, " "+secretA+"\n") == 0, "is accepted")
		e.Check(e.Read(laSiteSecret) == secretA+"\n", "is written without it")
		e.Check(laWriteSiteSecret(n, secretA) == 1, "is the same file as the value without it")
	})

	// A secret written as hex is valid base64 too, of 48 bytes, so it is
	// refused rather than read as some other secret.
	for _, length := range []int{31, 33, 48} {
		t.Run(fmt.Sprintf("a site secret of %d bytes", length), func(t *testing.T) {
			t.Parallel()
			n, e := laNew(t)
			value := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("c", length)))
			laRefusedUnwritten(e, laWriteSiteSecret(n, value), value)
			e.Check(strings.Contains(e.Err.String(), "exactly 32 bytes"), "says why")
		})
	}

	t.Run("a site secret written as hex", func(t *testing.T) {
		t.Parallel()
		n, e := laNew(t)
		hex := strings.Repeat("e", 64)
		laRefusedUnwritten(e, laWriteSiteSecret(n, hex), hex)
		e.Check(strings.Contains(e.Err.String(), "hex secret decodes"), "says a hex secret decodes to 48 bytes")
	})

	t.Run("a site secret that is not base64", func(t *testing.T) {
		t.Parallel()
		n, e := laNew(t)
		laRefusedUnwritten(e, laWriteSiteSecret(n, "not base64 at all!"), "not base64 at all!")
		e.Check(strings.Contains(e.Err.String(), "not base64"), "says why")
	})

	// Each of these decodes to 32 bytes with a lenient decoder, and the
	// service's strict one refuses it.
	t.Run("a site secret in URL-safe base64", func(t *testing.T) {
		t.Parallel()
		n, e := laNew(t)
		urlsafe := base64.URLEncoding.EncodeToString([]byte(strings.Repeat("\xfb", 32)))
		laRefusedUnwritten(e, laWriteSiteSecret(n, urlsafe), urlsafe)
	})
	t.Run("a site secret without its padding", func(t *testing.T) {
		t.Parallel()
		n, e := laNew(t)
		unpadded := strings.TrimSuffix(secretA, "=")
		laRefusedUnwritten(e, laWriteSiteSecret(n, unpadded), unpadded)
	})
	t.Run("a site secret wrapped over two lines", func(t *testing.T) {
		t.Parallel()
		n, e := laNew(t)
		laRefusedUnwritten(e, laWriteSiteSecret(n, secretA[:20]+"\n"+secretA[20:]), secretA[:20])
	})

	t.Run("a changed site secret, replacing the file the last deploy wrote", func(t *testing.T) {
		t.Parallel()
		n, e := laNew(t)
		laWriteSiteSecret(n, secretA)
		e.Write(n.StateDir+"/apps-import-service.sha256", "recorded\n")
		changed := false
		status := laRun(func() {
			changed = n.ForgetHashOnChange("apps-import-service",
				n.ImportSiteSecretFile("filone/import-service#site_secret", laSiteSecret, secretB))
		})
		e.Check(status == 0 && changed, "reports the change")
		e.Check(!e.Exists(n.StateDir+"/apps-import-service.sha256"), "forgets the recorded hash, so the service is recreated")
	})
}

// A run that writes one changed secret and dies before the next leaves the
// recorded hash gone, so the retry, which reads that file as unchanged, still
// recreates the service. true and false stand in for a render that changed
// its file and one that did not.
func TestForgetHashOnChange(t *testing.T) {
	t.Parallel()
	renderCase := func(t *testing.T, changed bool) (*Node, *systest.Env, bool) {
		n, e := laNew(t)
		e.Write(n.StateDir+"/apps-import-service.sha256", "recorded\n")
		return n, e, n.ForgetHashOnChange("apps-import-service", changed)
	}
	t.Run("a render that changes a file", func(t *testing.T) {
		t.Parallel()
		n, e, got := renderCase(t, true)
		e.Check(got, "reports the change")
		e.Check(!e.Exists(n.StateDir+"/apps-import-service.sha256"), "forgets the recorded hash at once")
	})
	t.Run("a render that changes nothing", func(t *testing.T) {
		t.Parallel()
		n, e, got := renderCase(t, false)
		e.Check(!got, "reports no change")
		e.Check(e.Exists(n.StateDir+"/apps-import-service.sha256"), "keeps the recorded hash")
	})

	// A hash that cannot be removed would leave a changed render looking
	// unchanged. Here the hash's path is a directory that is not empty,
	// which no unlink removes.
	t.Run("a render that changes a file, with the hash not removable", func(t *testing.T) {
		t.Parallel()
		n, e := laNew(t)
		e.Write(n.StateDir+"/apps-import-service.sha256/held", "recorded\n")
		continued := false
		status := laRun(func() {
			_ = n.ForgetHashOnChange("apps-import-service", true)
			continued = true
		})
		e.Check(status != 0, "stops the run")
		e.Check(!continued, "goes no further")
		e.Check(strings.Contains(e.Err.String(), "could not forget"), "says why")
	})
}

// laDockerContainers is the docker stand-in for ImportServiceRemove,
// ContainerExists and ImportServiceRemoveReplicas: inspect succeeds for a
// container in containers and otherwise answers as Docker does for a
// missing one, ps lists replicas, and with down set every call answers as a
// CLI that cannot reach the daemon.
func laDockerContainers(e *systest.Env, down bool, replicas string, containers ...string) {
	e.Run.Default = func(c sys.Cmd) sys.Result {
		if c.Argv[0] != "docker" {
			return laOK("")
		}
		if down {
			return laFail(1, "Cannot connect to the Docker daemon at unix:///var/run/docker.sock.\n")
		}
		switch c.Argv[1] {
		case "inspect":
			last := c.Argv[len(c.Argv)-1]
			for _, name := range containers {
				if name == last {
					return laOK("")
				}
			}
			return laFail(1, "Error: No such container: "+last+"\n")
		case "rm":
			return laOK("")
		case "ps":
			return laOK(replicas)
		}
		return laFail(1, "")
	}
}

func TestImportServiceRemove(t *testing.T) {
	t.Parallel()
	t.Run("settings back to a placeholder, with the service running", func(t *testing.T) {
		t.Parallel()
		n, e := laNew(t)
		laDockerContainers(e, false, "", "filone-import-service")
		e.Check(laRun(func() { n.ImportServiceRemove("filone-import-service") }) == 0, "succeeds")
		e.Check(laCalled(e, "^docker inspect --type container filone-import-service$"), "inspects it as a container")
		e.Check(laCalled(e, "^docker rm -f filone-import-service$"), "removes the container")
		e.Check(!strings.Contains(e.Out.String(), "still runs"), "does not claim it is running")
		e.Check(strings.Contains(e.Out.String(), "removing filone-import-service"), "says what it removes")
	})
	t.Run("settings back to a placeholder, with no container", func(t *testing.T) {
		t.Parallel()
		n, e := laNew(t)
		laDockerContainers(e, false, "")
		e.Check(laRun(func() { n.ImportServiceRemove("filone-import-service") }) == 0, "succeeds")
		e.Check(!laCalled(e, "^docker rm"), "removes nothing")
	})
	t.Run("settings back to a placeholder, with the Docker daemon not answering", func(t *testing.T) {
		t.Parallel()
		n, e := laNew(t)
		laDockerContainers(e, true, "")
		e.Check(laRun(func() { n.ImportServiceRemove("filone-import-service") }) != 0, "fails")
		e.Check(!laCalled(e, "^docker rm"), "removes nothing")
		e.Check(strings.Contains(e.Err.String(), "could not ask Docker"), "says why")
	})

	t.Run("settings back to a placeholder, with two replicas running", func(t *testing.T) {
		t.Parallel()
		n, e := laNew(t)
		laDockerContainers(e, false, "id-1\nid-2\n")
		e.Check(laRun(n.ImportServiceRemoveReplicas) == 0, "succeeds")
		e.Check(laCalled(e, "^docker ps -aq --filter label=com.docker.compose.project=filone-apps --filter label=com.docker.compose.service=import-service$"), "finds them by the service's compose labels")
		e.Check(laCalled(e, "^docker rm -f id-1$"), "removes the first")
		e.Check(laCalled(e, "^docker rm -f id-2$"), "removes the second")
	})
	t.Run("settings back to a placeholder, with no replica", func(t *testing.T) {
		t.Parallel()
		n, e := laNew(t)
		laDockerContainers(e, false, "")
		e.Check(laRun(n.ImportServiceRemoveReplicas) == 0, "succeeds")
		e.Check(!laCalled(e, "^docker rm"), "removes nothing")
	})
	t.Run("settings back to a placeholder, replicas with the Docker daemon not answering", func(t *testing.T) {
		t.Parallel()
		n, e := laNew(t)
		laDockerContainers(e, true, "")
		e.Check(laRun(n.ImportServiceRemoveReplicas) != 0, "fails")
		e.Check(strings.Contains(e.Err.String(), "could not list"), "says why")
	})

	// ContainerExists tells a missing container from a daemon that did not
	// answer.
	t.Run("container_exists", func(t *testing.T) {
		t.Parallel()
		n, e := laNew(t)
		laDockerContainers(e, false, "")
		e.Check(n.ContainerExists("filone-import-service") == 1, "returns 1 for no such container")
		laDockerContainers(e, false, "", "filone-import-service")
		e.Check(n.ContainerExists("filone-import-service") == 0, "returns 0 for a container")
		laDockerContainers(e, true, "")
		e.Check(n.ContainerExists("filone-import-service") == 2, "returns 2 when the daemon does not answer")
	})
}

// The committed files the import service's definition relies on.
func TestImportComposeDefinition(t *testing.T) {
	t.Parallel()
	t.Run("the import service's compose definition", func(t *testing.T) {
		t.Parallel()
		compose := laReadRepo(t, "nodes/prod/us-east-2/apps/compose.yml")
		envTemplate := laReadRepo(t, "nodes/prod/us-east-2/apps/templates/import-service.env.tpl")
		check := func(ok bool, description string) {
			t.Helper()
			if !ok {
				t.Errorf("%s", description)
			}
		}
		check(laHasLine(compose, "      IST1_PACK_SITE_SECRET: /run/import/site-secret"), "points the service at the rendered site secret")
		check(!strings.Contains(compose+envTemplate, "IST1_PACK_OPENBAO_"), "sets no OpenBao key source, since the service takes exactly one")
		mountsReadOnly := false
		lines := strings.Split(compose, "\n")
		for i, l := range lines {
			if strings.Contains(l, "source: /run/fil-one/secrets/import-service") {
				for j := i; j <= i+3 && j < len(lines); j++ {
					if strings.Contains(lines[j], "read_only: true") {
						mountsReadOnly = true
					}
				}
			}
		}
		check(mountsReadOnly, "mounts the secrets directory read-only")
		check(laHasLine(compose, "      PGSSLROOTCERT: /etc/import-service/rds-us-east-2-bundle.pem"), "points libpq at the RDS roots it mounts")
		check(laHasLine(compose, "      - ./config/import-service/rds-us-east-2-bundle.pem:/etc/import-service/rds-us-east-2-bundle.pem:ro"), "mounts the RDS roots read-only")
		bundle := []byte(laReadRepo(t, "nodes/prod/us-east-2/apps/config/import-service/rds-us-east-2-bundle.pem"))
		rds := false
		for {
			var block *pem.Block
			block, bundle = pem.Decode(bundle)
			if block == nil {
				break
			}
			if cert, err := x509.ParseCertificate(block.Bytes); err == nil && strings.Contains(cert.Subject.String(), "Amazon RDS us-east-2") {
				rds = true
			}
		}
		check(rds, "commits the RDS roots it mounts")
	})
}
