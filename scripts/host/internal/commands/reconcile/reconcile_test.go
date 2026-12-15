package reconcile

// The port of tests/reconcile.test.sh: what a pass deploys (the platform and
// the apps, the Bucket Intelligence and import service retries, the import
// service's firewall, an unhealthy import replica restarted alone), and that a
// failed apps deploy or an unreachable OpenBao fails the pass. Also the
// Postgres WAL report every pass writes, which no failure of its own fails the
// pass with, and which a failed fetch, token renewal or deploy does not skip.
// Then the checks lib.test.sh made on reconcile.sh's source, as behaviour.

import (
	"strings"
	"testing"
)

func TestOnboarded(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.baoPut("ingot", "hilt_proof", "proof")
	c.run()
	c.check(t, "exits zero", c.succeeded())
	c.check(t, "deploys the platform", c.deployed("deploy-platform"))
	c.check(t, "deploys the apps", c.deployed("deploy-apps"))
	// Not in the bash test, whose deploys were stubs in the checkout: the
	// deploy-lock contract, since a deploy now runs as a child of this binary.
	held := true
	for _, v := range c.s.lockHeld {
		held = held && v == "1"
	}
	c.check(t, "runs each deploy under its own lock", held && len(c.s.lockHeld) == 2)
}

func TestNotOnboarded(t *testing.T) {
	t.Parallel()
	// No hilt proof, so the apps deploy refuses. The pass has to fail rather
	// than go green with the apps down.
	c := newCase(t, "")
	c.run()
	c.check(t, "exits non-zero", c.failed())
	c.check(t, "attempts the apps deploy", c.deployed("deploy-apps"))
}

func TestOpenBaoSealedOrUnreachable(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.touch("bao-down")
	c.run()
	c.check(t, "exits non-zero", c.failed())
	c.check(t, "deploys nothing", !c.deployed("deploy-platform"))
	c.check(t, "does not stamp the reconcile pass", !c.stamped("reconcile"))
}

func TestDeployedNothingToRetry(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	c.run()
	c.check(t, "exits zero", c.succeeded())
	c.check(t, "deploys nothing", c.noDeploys())
}

func TestDeployedAnImportServiceDeployToRetry(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	c.Write(stateDir+"/import-retry", "")
	t.Run("deployed, an import service deploy to retry", func(t *testing.T) {
		c.run()
		c.check(t, "exits zero", c.succeeded())
		c.check(t, "retries the import service", c.deployed("deploy-import"))
		c.check(t, "and nothing else", c.onlyDeployed("deploy-import"))
		c.check(t, "says so", c.said("the import service has a deploy to retry"))
	})
	t.Run("deployed, the import service retry fails", func(t *testing.T) {
		c.touch("fail-deploy-import")
		c.run()
		c.check(t, "exits zero", c.succeeded())
		c.check(t, "retried it", c.deployed("deploy-import"))
		c.check(t, "stamps the reconcile pass", c.stamped("reconcile"))
	})
}

func TestDeployedTheImportServiceDeployedBefore(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	c.Write(stateDir+"/apps-import-service.sha256", "")
	c.touch("import-container")
	t.Run("deployed, the import service deployed before", func(t *testing.T) {
		c.run()
		c.check(t, "exits zero", c.succeeded())
		c.check(t, "applies the import service's firewall", c.deployed("import-firewall"))
		c.check(t, "and deploys nothing", c.onlyDeployed("import-firewall"))
	})
	t.Run("deployed, the import service deployed before, its firewall fails with the table loaded", func(t *testing.T) {
		c.touch("fail-import-firewall", "firewall-loaded")
		c.run()
		c.check(t, "exits zero", c.succeeded())
		c.check(t, "tried the firewall", c.deployed("import-firewall"))
		c.check(t, "warns", c.said("WARNING: the import service's firewall"))
		c.check(t, "says the loaded table stays", c.said("the loaded table stays in force as it is"))
		c.check(t, "leaves the service running", c.notStopped())
		c.check(t, "asks for no retry", !c.Exists(stateDir+"/import-retry"))
		c.check(t, "stamps the reconcile pass", c.stamped("reconcile"))
	})
}

func TestDeployedFirewallFailsWithNoTable(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	c.Write(stateDir+"/apps-import-service.sha256", "")
	c.touch("fail-import-firewall", "import-container")
	t.Run("deployed, the import service deployed before, its firewall fails with no table", func(t *testing.T) {
		c.run()
		c.check(t, "exits zero", c.succeeded())
		c.check(t, "asks whether the table is loaded", c.deployed("import-firewall loaded"))
		c.check(t, "warns", c.said("stopping the import service so its port is not open to every address"))
		c.check(t, "stops the service", c.stopped("filone-import-service"))
		c.check(t, "leaves a retry for the next pass", c.Exists(stateDir+"/import-retry"))
		c.check(t, "stamps the reconcile pass", c.stamped("reconcile"))
	})
	t.Run("deployed, the import service's firewall fails with no table, the next pass", func(t *testing.T) {
		c.rm("fail-import-firewall")
		c.resetCalls()
		c.run()
		c.check(t, "exits zero", c.succeeded())
		c.check(t, "runs the service's deploy, which loads the table and starts it", c.deployed("deploy-import"))
		c.check(t, "stops nothing", c.notStopped())
	})
}

// A deploy that rendered a changed file forgot the hash, then failed before
// it recreated the service, so the old container still runs with no hash.
func TestDeployedOldContainerWithoutHash(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	c.touch("import-container")
	t.Run("deployed, an old import service container left without the recorded hash", func(t *testing.T) {
		c.run()
		c.check(t, "exits zero", c.succeeded())
		c.check(t, "applies the import service's firewall", c.deployed("import-firewall"))
		c.check(t, "and deploys nothing", c.onlyDeployed("import-firewall"))
	})
	t.Run("deployed, an old import service container left without the recorded hash, its firewall fails with no table", func(t *testing.T) {
		c.touch("fail-import-firewall")
		c.resetCalls()
		c.run()
		c.check(t, "exits zero", c.succeeded())
		c.check(t, "warns", c.said("stopping the import service so its port is not open to every address"))
		c.check(t, "stops the service", c.stopped("filone-import-service"))
		c.check(t, "leaves a retry for the next pass", c.Exists(stateDir+"/import-retry"))
	})
}

// With IMPORT_SERVICE_REPLICAS set, the load balancer publishes the port, and
// the replicas, which Compose names itself, publish nothing.
func TestDeployedWithReplicasFirewallFailsWithNoTable(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	c.Write(stateDir+"/apps-import-service.sha256", "")
	c.touch("fail-import-firewall", "import-lb-container")
	c.run()
	c.check(t, "exits zero", c.succeeded())
	c.check(t, "stops the load balancer", c.stopped("filone-import-lb"))
	c.check(t, "says there is no single process to stop", c.said("filone-import-service does not exist"))
	c.check(t, "leaves a retry for the next pass", c.Exists(stateDir+"/import-retry"))
}

func TestDeployedWithReplicasLoadBalancerWithoutHash(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	c.touch("import-lb-container")
	t.Run("deployed with replicas, a load balancer left without the recorded hash", func(t *testing.T) {
		c.run()
		c.check(t, "exits zero", c.succeeded())
		c.check(t, "applies the import service's firewall", c.deployed("import-firewall"))
		c.check(t, "and deploys nothing", c.onlyDeployed("import-firewall"))
	})
	t.Run("deployed with replicas, a load balancer left without the recorded hash, its firewall fails with no table", func(t *testing.T) {
		c.touch("fail-import-firewall")
		c.resetCalls()
		c.run()
		c.check(t, "exits zero", c.succeeded())
		c.check(t, "stops the load balancer", c.stopped("filone-import-lb"))
	})
}

func TestDeployedNoContainerNoHashDockerNotAnswering(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	c.touch("docker-not-answering")
	c.run()
	c.check(t, "exits zero", c.succeeded())
	c.check(t, "leaves the import service's firewall alone", !c.deployed("import-firewall"))
}

func TestDeployedFirewallFailsCannotStop(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	c.touch("import-container")
	c.Write(stateDir+"/apps-import-service.sha256", "")
	c.touch("fail-import-firewall", "docker-stop-fails")
	c.run()
	c.check(t, "exits non-zero", c.failed())
	c.check(t, "says why", c.said("could not stop filone-import-service"))
	c.check(t, "does not stamp the reconcile pass", !c.stamped("reconcile"))
}

// What a node set back to placeholders leaves: deploy-import removed the
// container and kept the configuration hash.
func TestDeployedFirewallFailsNoContainer(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	c.Write(stateDir+"/apps-import-service.sha256", "")
	c.touch("fail-import-firewall", "docker-no-container")
	c.run()
	c.check(t, "exits zero", c.succeeded())
	c.check(t, "says there is nothing to stop", c.said("filone-import-service does not exist"))
	c.check(t, "stops nothing", c.notStopped())
	c.check(t, "leaves a retry for the next pass", c.Exists(stateDir+"/import-retry"))
	c.check(t, "stamps the reconcile pass", c.stamped("reconcile"))
}

func TestDeployedFirewallFailsDockerNotAnswering(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	c.Write(stateDir+"/apps-import-service.sha256", "")
	c.touch("fail-import-firewall", "docker-not-answering")
	c.run()
	c.check(t, "exits non-zero", c.failed())
	c.check(t, "says why", c.said("could not ask Docker whether filone-import-service exists"))
	c.check(t, "does not stamp the reconcile pass", !c.stamped("reconcile"))
}

// The marker is a link into a directory that does not exist, so it cannot be
// written.
func TestDeployedFirewallFailsRetryCannotBeWritten(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	c.touch("import-container")
	c.Write(stateDir+"/apps-import-service.sha256", "")
	c.touch("fail-import-firewall")
	if err := c.Files.Symlink(c.Files.Path("/nowhere/import-retry"), stateDir+"/import-retry"); err != nil {
		t.Fatal(err)
	}
	c.run()
	c.check(t, "stops the service first", c.stopped("filone-import-service"))
	c.check(t, "exits non-zero", c.failed())
	c.check(t, "says why", c.said("could not write "+stateDir+"/import-retry"))
	c.check(t, "does not stamp the reconcile pass", !c.stamped("reconcile"))
}

// A replica whose healthcheck fails keeps running, and Docker's restart
// policy acts only on one that exits, so each pass restarts it, alone.
func TestDeployedWithReplicasOneUnhealthy(t *testing.T) {
	t.Parallel()
	c := newCase(t, "2")
	c.deployedAtHead()
	c.s.replicas = "id-1\nid-2\n"
	c.s.unhealthy["id-2"] = true
	t.Run("deployed with replicas, one replica unhealthy", func(t *testing.T) {
		c.run()
		c.check(t, "exits zero", c.succeeded())
		c.check(t, "restarts the unhealthy replica", c.restarted("id-2"))
		c.check(t, "leaves the healthy one", !c.restarted("id-1"))
		c.check(t, "says so", c.said("import-service: container id-2 is unhealthy; restarting it alone"))
		c.check(t, "deploys nothing", c.noDeploys())
	})
	t.Run("deployed with replicas, one replica unhealthy, the restart fails", func(t *testing.T) {
		c.touch("docker-restart-fails")
		c.resetCalls()
		c.run()
		c.check(t, "exits zero", c.succeeded())
		c.check(t, "warns", c.said("WARNING: could not restart the import service's unhealthy replicas"))
		c.check(t, "stamps the reconcile pass", c.stamped("reconcile"))
	})
}

func TestDeployedWithReplicasEveryReplicaHealthy(t *testing.T) {
	t.Parallel()
	c := newCase(t, "2")
	c.deployedAtHead()
	c.s.replicas = "id-1\nid-2\n"
	c.run()
	c.check(t, "exits zero", c.succeeded())
	c.check(t, "restarts nothing", c.restartedNone())
}

// One process carries the same compose label. Its deploy recreates it when
// it is unhealthy; a pass leaves it alone.
func TestDeployedAsOneProcessUnhealthy(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	c.s.replicas = "id-1\n"
	c.s.unhealthy["id-1"] = true
	c.run()
	c.check(t, "exits zero", c.succeeded())
	c.check(t, "restarts nothing", c.restartedNone())
	c.check(t, "deploys nothing", c.noDeploys())
}

func TestDeployedBothRetries(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	c.Write(stateDir+"/import-retry", "")
	c.Write(stateDir+"/rag-retry", "")
	c.run()
	c.check(t, "exits zero", c.succeeded())
	c.check(t, "retries Bucket Intelligence", c.deployed("deploy-rag"))
	c.check(t, "retries the import service", c.deployed("deploy-import"))
	c.check(t, "deploys no app", !c.deployed("deploy-apps"))
}

func TestAnAppsDeployWithAnImportRetryPending(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.baoPut("ingot", "hilt_proof", "proof")
	c.Write(stateDir+"/import-retry", "")
	c.run()
	c.check(t, "deploys the apps", c.deployed("deploy-apps"))
	c.check(t, "leaves the import service to the apps deploy", !c.deployed("deploy-import"))
}

// --- The Postgres WAL report -------------------------------------------------

func TestPostgresRunning(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	c.postgresRunning("123456789 987654")
	t.Run("Postgres running", func(t *testing.T) {
		c.run()
		c.check(t, "exits zero", c.succeeded())
		c.check(t, "reports the WAL position", c.reports("postgres_wal_position_bytes 123456789"))
		c.check(t, "as a counter", c.reports("# TYPE postgres_wal_position_bytes counter"))
		c.check(t, "and the databases' size", c.reports("postgres_databases_size_bytes 987654"))
		c.check(t, "as a gauge", c.reports("# TYPE postgres_databases_size_bytes gauge"))
		c.check(t, "readable by Alloy", c.Mode(report)&0o644 == 0o644)
		c.check(t, "leaves no file half-written", c.noTempReport())
		c.check(t, "gives psql a time limit", c.called(" pg-container timeout 10 psql "))
		c.check(t, "and its query one on the server", c.called("docker exec -e PGOPTIONS=-c statement_timeout=8s pg-container "))
		c.check(t, "warns of nothing", !c.said("WARNING"))
	})
	t.Run("Postgres running, then stopped", func(t *testing.T) {
		c.rm("postgres-running")
		c.run()
		c.check(t, "exits zero", c.succeeded())
		c.check(t, "warns", c.said("WARNING: Postgres is not running"))
		c.check(t, "removes the last report", c.notReported())
		c.check(t, "stamps the reconcile pass", c.stamped("reconcile"))
	})
}

func TestPostgresNotAnswering(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	c.postgresRunning("123456789 987654")
	c.run()
	c.check(t, "reports on the pass before", c.reported())
	c.touch("psql-error")
	c.s.psqlError = "psql: error: the database system is starting up\n"
	c.run()
	c.check(t, "exits zero", c.succeeded())
	c.check(t, "warns with psql's answer", c.said("the database system is starting up"))
	c.check(t, "removes the last report", c.notReported())
	c.check(t, "stamps the reconcile pass", c.stamped("reconcile"))
}

// timeout stops psql without a word, with status 124 from GNU's on Debian and
// 143 from BusyBox's on Alpine.
func TestPostgresNotAnsweringInTime(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	c.postgresRunning("123456789 987654")
	t.Run("Postgres not answering in time on Debian", func(t *testing.T) {
		c.run()
		c.check(t, "reports on the pass before", c.reported())
		c.touch("psql-error")
		c.s.psqlError, c.s.psqlStatus = "", 124
		c.run()
		c.check(t, "exits zero", c.succeeded())
		c.check(t, "warns that it timed out", c.said("no WAL position (status 124): no answer in time (psql has 10s, Docker 20s)"))
		c.check(t, "removes the last report", c.notReported())
	})
	t.Run("Postgres not answering in time on Alpine", func(t *testing.T) {
		c.rm("psql-error")
		c.run()
		c.check(t, "reports on the pass before", c.reported())
		c.touch("psql-error")
		c.s.psqlError, c.s.psqlStatus = "", 143
		c.run()
		c.check(t, "exits zero", c.succeeded())
		c.check(t, "warns that it timed out", c.said("no WAL position (status 143): no answer in time (psql has 10s, Docker 20s)"))
		c.check(t, "removes the last report", c.notReported())
	})
}

func TestDockerNotListingThePostgresContainer(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	c.postgresRunning("123456789 987654")
	c.run()
	c.check(t, "reports on the pass before", c.reported())
	c.touch("docker-ps-fails")
	c.run()
	c.check(t, "exits zero", c.succeeded())
	c.check(t, "warns", c.said("WARNING: Docker did not list the Postgres container"))
	c.check(t, "removes the last report", c.notReported())
}

// A Docker call that runs past its deadline is killed, so the pass goes on
// with the deploy lock rather than waiting out the unit's start timeout. Each
// case shortens the deadline to a second; the stub answers as the runner does
// when it kills a command at its deadline.
func deadlineOf(c *rc, fragment string) bool {
	for _, call := range c.Run.Calls() {
		if call.Timeout.Seconds() == 1 && strings.Contains(call.Line(), fragment) {
			return true
		}
	}
	return false
}

func TestDockerNotListingThePostgresContainerInTime(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	c.postgresRunning("123456789 987654")
	c.run()
	c.check(t, "reports on the pass before", c.reported())
	c.touch("docker-ps-hangs")
	c.base.Set("FILONE_POSTGRES_WAL_DOCKER_WAIT", "1")
	c.run()
	c.base.Unset("FILONE_POSTGRES_WAL_DOCKER_WAIT")
	c.check(t, "exits zero", c.succeeded())
	c.check(t, "goes on at the deadline", deadlineOf(c, "docker ps -q --filter label=com.docker.compose.project=filone-platform"))
	c.check(t, "warns", c.said("WARNING: Docker did not list the Postgres container within 1s"))
	c.check(t, "removes the last report", c.notReported())
	c.check(t, "stamps the reconcile pass", c.stamped("reconcile"))
}

func TestDockerNotAnsweringTheExecInTime(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	c.postgresRunning("123456789 987654")
	c.run()
	c.check(t, "reports on the pass before", c.reported())
	c.touch("docker-exec-hangs")
	c.base.Set("FILONE_POSTGRES_WAL_DOCKER_WAIT", "1")
	c.run()
	c.base.Unset("FILONE_POSTGRES_WAL_DOCKER_WAIT")
	c.check(t, "exits zero", c.succeeded())
	c.check(t, "goes on at the deadline", deadlineOf(c, " pg-container timeout 10 psql "))
	c.check(t, "warns", c.said("no answer in time (psql has 10s, Docker 1s)"))
	c.check(t, "removes the last report", c.notReported())
	c.check(t, "stamps the reconcile pass", c.stamped("reconcile"))
}

func TestPostgresAnsweringWithOneNumber(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	c.postgresRunning("123456789 987654")
	c.run()
	c.check(t, "reports on the pass before", c.reported())
	c.postgresRunning("123456789")
	c.run()
	c.check(t, "exits zero", c.succeeded())
	c.check(t, "warns", c.said("Postgres gave no WAL position (status 0): 123456789"))
	c.check(t, "removes the last report", c.notReported())
}

// The bash case made mktemp fail on the report's temporary file. The Go
// report is written through Files.WriteAtomic, which has no separate mktemp
// step a test can fail while running as root, so this case fails the write
// itself: an empty directory stands where the report goes.
func TestPostgresRunningTheReportCannotBeWritten(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	c.postgresRunning("123456789 987654")
	c.run()
	c.check(t, "reports on the pass before", c.reported())
	if err := c.Files.Remove(report); err != nil {
		t.Fatal(err)
	}
	c.Mkdir(report)
	c.run()
	c.check(t, "exits zero", c.succeeded())
	c.check(t, "warns", c.said("could not write "+report))
	c.check(t, "removes the last report", c.notReported())
	c.check(t, "stamps the reconcile pass", c.stamped("reconcile"))
}

// A rename that fails, as the stub mv did: an empty directory stands where
// the report goes.
func TestPostgresRunningTheReportCannotBePutInPlace(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	c.postgresRunning("123456789 987654")
	c.run()
	c.check(t, "reports on the pass before", c.reported())
	if err := c.Files.Remove(report); err != nil {
		t.Fatal(err)
	}
	c.Mkdir(report)
	c.run()
	c.check(t, "exits zero", c.succeeded())
	c.check(t, "warns", c.said("could not write "+report))
	c.check(t, "removes the last report", c.notReported())
	c.check(t, "leaves no file half-written", c.noTempReport())
	c.check(t, "stamps the reconcile pass", c.stamped("reconcile"))
}

func TestPostgresRunningTheFetchFails(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.postgresRunning("123456789 987654")
	c.touch("origin-gone")
	c.run()
	c.check(t, "exits non-zero", c.failed())
	c.check(t, "deploys nothing", c.noDeploys())
	c.check(t, "still reports the WAL position", c.reports("postgres_wal_position_bytes 123456789"))
}

func TestPostgresRunningTheAppsDeployFails(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.postgresRunning("123456789 987654")
	c.run()
	c.check(t, "exits non-zero", c.failed())
	c.check(t, "still reports the WAL position", c.reports("postgres_wal_position_bytes 123456789"))
}

func TestPostgresRunningOpenBaoSealedOrUnreachable(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.touch("bao-down")
	c.postgresRunning("123456789 987654")
	c.run()
	c.check(t, "exits non-zero", c.failed())
	c.check(t, "still reports the WAL position", c.reports("postgres_wal_position_bytes 123456789"))
}

// --- What lib.test.sh checked in reconcile.sh's source -----------------------

// lib.test.sh: "checks the platform's containers".
func TestChecksThePlatformsContainers(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	c.s.platformDefinition = `{"services": {"caddy": {"restart": "unless-stopped"}, "postgres-init": {}}}`
	c.s.containers["platform"] = "caddy exited\n"
	c.run()
	c.check(t, "exits zero", c.succeeded())
	c.check(t, "says which", c.said("  platform: caddy is not running (exited); deploying platform to start it\n"))
	c.check(t, "deploys the platform alone", c.onlyDeployed("deploy-platform"))
}

// lib.test.sh: "checks the Piris' and Ingot's containers".
func TestChecksThePirisAndIngotsContainers(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	// rag-engine is not a core service: deploy-rag's own, so its stopped
	// container deploys no app.
	c.s.appsServices = "ingot\npiri-0\nrag-engine\n"
	c.s.appsDefinition = `{"services": {"ingot": {"restart": "unless-stopped"}, "piri-0": {"restart": "unless-stopped"}, "rag-engine": {"restart": "unless-stopped"}}}`
	c.s.containers["apps"] = "ingot running\nrag-engine exited\n"
	c.run()
	c.check(t, "exits zero", c.succeeded())
	c.check(t, "says which", c.said("  apps: piri-0 has no container; deploying apps to start it\n"))
	c.check(t, "names no other", !c.said("rag-engine") && !c.said("apps: ingot"))
	c.check(t, "deploys the apps alone", c.onlyDeployed("deploy-apps"))
}

// lib.test.sh: "leaves token renewal to the platform deploy while OpenBao is
// down".
func TestLeavesTokenRenewalWhileOpenBaoIsDown(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	c.touch("bao-not-running", "bao-down")
	c.run()
	c.check(t, "exits zero", c.succeeded())
	c.check(t, "renews no token", !c.called(" bao token renew"))
	c.check(t, "stamps the reconcile pass", c.stamped("reconcile"))
}

// lib.test.sh: "deploys the apps after a failed platform deploy".
func TestDeploysTheAppsAfterAFailedPlatformDeploy(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.baoPut("ingot", "hilt_proof", "proof")
	c.touch("fail-deploy-platform")
	c.run()
	c.check(t, "warns", c.said("WARNING: the platform deploy failed; deploying the apps anyway"))
	c.check(t, "deploys the apps", c.deployed("deploy-apps"))
	c.check(t, "exits non-zero", c.failed())
	c.check(t, "says why", c.said("ERROR: the platform deploy failed; its output above says why"))
	c.check(t, "does not stamp the reconcile pass", !c.stamped("reconcile"))
}

// --- Not in the bash test: what a new commit deploys -------------------------

func TestACommitDeploysWhatItTouches(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.deployedAtHead()
	before := c.s.git.commits[0]
	t.Run("an apps commit", func(t *testing.T) {
		c.s.git.commit("apps", "nodes/"+testNode+"/apps/compose.yml")
		c.run()
		c.check(t, "exits zero", c.succeeded())
		c.check(t, "says where it moved", c.said("  "+before[:8]+" -> "+c.s.git.commits[1][:8]+"\n"))
		c.check(t, "says what changed", c.said("  apps changed since "+before[:8]+"\n"))
		c.check(t, "deploys the apps alone", c.onlyDeployed("deploy-apps"))
	})
	t.Run("a shared commit, the apps recorded", func(t *testing.T) {
		c.Write(stateDir+"/revisions/apps", c.s.git.commits[1]+"\n")
		c.s.git.commit("lib", "scripts/host/lib.sh")
		c.run()
		c.check(t, "deploys both", c.deployed("deploy-platform") && c.deployed("deploy-apps"))
	})
	t.Run("a revision the repository no longer has", func(t *testing.T) {
		c.Write(stateDir+"/revisions/platform", sha("gone")+"\n")
		c.Write(stateDir+"/revisions/apps", c.s.git.commits[2]+"\n")
		c.run()
		c.check(t, "says so", c.said("  platform has no deployed revision to compare against\n"))
		c.check(t, "deploys the platform alone", c.onlyDeployed("deploy-platform"))
	})
	t.Run("a host Caddy snippet commit", func(t *testing.T) {
		c.Write(stateDir+"/revisions/platform", c.s.git.commits[2]+"\n")
		c.s.git.commit("caddy", "nodes/"+testNode+"/platform/config/caddy/host-caddy.caddy")
		c.base.Set("FILONE_HOST_CADDY", "true")
		c.run()
		c.base.Unset("FILONE_HOST_CADDY")
		c.check(t, "reloads the host Caddy before it deploys", len(c.s.deploys) == 2 &&
			c.s.deploys[0] == "reload-staging-host-caddy" && c.s.deploys[1] == "deploy-platform")
	})
}

// What scripts/host/reconcile.sh relies on: the pass checks out the commit it
// is handed, the one its binary was verified against, and leaves the fetch to
// the script.
func TestHandedACommit(t *testing.T) {
	t.Parallel()
	c := newCase(t, "")
	c.baoPut("ingot", "hilt_proof", "proof")
	verified := c.s.git.commit("verified", "nodes/"+testNode+"/apps/compose.yml")
	c.s.git.commit("merged after the binary was verified", "nodes/"+testNode+"/apps/compose.yml")
	c.base.Set(CommitEnv, verified)
	// A fetch would fail the pass, so a pass that succeeds did not fetch.
	c.touch("origin-gone")
	c.run()
	c.check(t, "exits zero", c.succeeded())
	c.check(t, "checks out that commit, not the ref's newest", c.s.git.commits[c.s.git.head] == verified)
}
