// Package deployimport is the port of scripts/host/deploy-import.sh: bring the
// import service to what the checkout says, on a node whose apps compose.yml
// defines it. It touches the import service's containers (the one process, or
// the replicas with their load balancer and PgBouncer) and nothing else: it
// never starts, stops or recreates a Piri, Ingot or Bucket Intelligence.
//
// deploy-apps runs it last, after the Piris and Ingot are deployed and their
// hashes recorded. reconcile runs it on its own while the retry marker is
// present and no commit has touched the apps project. Neither caller fails
// when this does: it logs a warning, exits non-zero and leaves the marker,
// and the next reconcile pass runs it again.
//
// Until every setting ImportServicePlaceholders checks is filled in, it says
// which are left, removes a container an earlier deploy left running, and
// exits 0 without starting anything and without a marker: there is nothing to
// retry until a commit fills them, and that commit deploys the apps, which
// runs this.
//
// In order: the firewall table from the host's client list, so the published
// port is never open without it (with replicas, then the load balancer's
// bind, which keeps it from starting until then); the service's address on
// the filone network; its secrets from OpenBao; its image, pulled with a
// registry login that lives only in the secrets tmpfs for the length of the
// pull; then the container, recreated only when something it reads changed.
//
// IMPORT_SERVICE_REPLICAS in node.env picks how it runs. Empty, the service is
// one process with a fixed address that publishes the port, and no import-lb
// or import-pgbouncer container is left. Set, the service runs as that many
// replicas (apps/import-replicas.yml), each terminating its own mutual TLS,
// behind import-lb, which publishes the port, with import-pgbouncer in front
// of the ledger. That needs an image that keeps its state in the ledger, which
// this checks before it starts anything. PgBouncer is deployed and healthy
// first, then the replicas, then the load balancer, which takes the port the
// single process gives up.
package deployimport

import (
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/importfirewall"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// Name is the command's name.
const Name = "deploy-import"

const (
	service            = "import-service"
	container          = "filone-import-service"
	lb                 = "import-lb"
	lbContainer        = "filone-import-lb"
	pgbouncer          = "import-pgbouncer"
	pgbouncerContainer = "filone-import-pgbouncer"
	// PgBouncer's image user and group, which compose.yml runs it as. It
	// reads its config and auth file from the tmpfs, so they are its own.
	pgbouncerUID = "998"
	pgbouncerGID = "996"
	// PgbouncerSecrets is PgBouncer's directory on the secrets tmpfs.
	PgbouncerSecrets = node.SecretsDir + "/import-pgbouncer"
	// LBGate is an empty directory the load balancer binds with
	// create_host_path: false. A reboot empties the tmpfs, so dockerd cannot
	// start the load balancer at boot, and with it publish the port, until
	// this command has loaded the firewall table and created the directory
	// again.
	LBGate = node.SecretsDir + "/import-lb"
	// The image's user, which compose.yml runs it as. Its files on the tmpfs
	// are owned by it, since it cannot read root's.
	serviceUID = "10001"
	// ServiceSecrets is the service's directory on the secrets tmpfs.
	ServiceSecrets = node.SecretsDir + "/import-service"
	// baoPath is the OpenBao path, under the node's mount, that holds every
	// secret below.
	baoPath  = "import-service"
	hashName = "apps-" + service
)

var (
	pinnedImage = regexp.MustCompile(`^[^@[:space:]]+:[^@[:space:]]+@sha256:[0-9a-f]{64}$`)
	portNumber  = regexp.MustCompile(`^[1-9][0-9]{0,4}$`)
)

type deploy struct {
	n *node.Node
	h *sys.Host
	// replicas is the replica count, or "" for one process.
	replicas string
	// retry is the marker reconcile reads as a reason to run this command on
	// its next pass.
	retry string
	// dockerConfig is the registry login's directory while a pull runs.
	dockerConfig string
}

// Main runs the command.
func Main(h *sys.Host, args []string) {
	n := node.New(h)
	n.Init()
	n.TakeDeployLock()
	d := &deploy{n: n, h: h, retry: n.StateDir + "/import-retry"}

	// Read without interpolation, as piri_services does, so a node without
	// the service never asks OpenBao for its secrets.
	r := h.Exec(sys.Cmd{Argv: []string{"docker", "compose", "--project-directory", n.NodeDir + "/apps", "-p", "filone-apps",
		"config", "--no-interpolate", "--services"}, Stderr: h.Stderr})
	if !r.OK() {
		h.Die("could not read the services in nodes/%s/apps/compose.yml", n.Name)
	}
	if !hasLine(r.Out(), service) {
		d.rm(d.retry)
		h.Exit(0)
	}

	h.Say("=== deploy the import service (%s) ===", n.Name)

	if unset := n.ImportServicePlaceholders(); len(unset) > 0 {
		h.Say("  not configured, so not started. Still a placeholder:")
		for _, name := range unset {
			h.Say("    %s", name)
		}
		h.Say("  docs/runbook/set-up-import-service.md says where each comes from.")
		n.ImportServiceRemove(lbContainer)
		n.ImportServiceRemove(pgbouncerContainer)
		n.ImportServiceRemove(container)
		n.ImportServiceRemoveReplicas()
		d.rmRF(PgbouncerSecrets, LBGate)
		d.rm(d.retry)
		h.Exit(0)
	}

	replicas, ok := n.ImportServiceReplicas(n.Getenv("IMPORT_SERVICE_REPLICAS"))
	if !ok {
		h.Die("IMPORT_SERVICE_REPLICAS in nodes/%s/node.env is '%s'; leave\n       it empty for one process, or set a number from 2 to 16.", n.Name, n.Getenv("IMPORT_SERVICE_REPLICAS"))
	}
	d.replicas = replicas

	// Written first and removed only once the service passes its health
	// wait, so any failure on the way, a die included, leaves it for the
	// next pass.
	if err := h.Files.Touch(d.retry); err != nil {
		h.Warn("touch: cannot touch '%s': %v", d.retry, err)
		h.Exit(1)
	}
	code := sys.Catch(d.run)
	if d.dockerConfig != "" {
		_ = os.RemoveAll(d.dockerConfig)
	}
	if code != 0 {
		h.Warn("WARNING: the import service is not deployed and healthy.")
		h.Warn("         Piri and Ingot are not affected; the next reconcile pass retries it.")
		h.Exit(code)
	}
}

// composeImport is compose_import: the service with the file that turns it
// into replicas, when there are any. Every compose call goes through this, so
// the hash, the image check and the health wait see the definition that runs.
func (d *deploy) composeImport(args ...string) []string {
	if d.replicas != "" {
		return d.n.ComposeApps(append([]string{"-f", d.n.NodeDir + "/apps/compose.yml",
			"-f", d.n.NodeDir + "/apps/import-replicas.yml"}, args...)...)
	}
	return d.n.ComposeApps(args...)
}

func (d *deploy) run() {
	n, h := d.n, d.h

	if !n.BaoIsUnsealed() {
		h.Die("OpenBao is sealed; run deploy-platform.sh first")
	}

	// ComposeApps reads apps.env, which deploy-apps renders into the tmpfs. A
	// reboot empties it, and the first reconcile pass after boot runs the
	// apps deploy that renders it again.
	if !h.Files.IsFile(node.SecretsDir + "/apps.env") {
		h.Die("%s/apps.env is missing; run deploy-apps.sh", node.SecretsDir)
	}

	image := n.ImportServiceImage()
	if !pinnedImage.MatchString(image) {
		h.Die("IMPORT_SERVICE_IMAGE in nodes/%s/apps/versions.env is not pinned as\n       <image>:<tag>@sha256:<digest>.", n.Name)
	}
	if d.replicas != "" {
		for _, pin := range []string{"IMPORT_LB_IMAGE", "IMPORT_PGBOUNCER_IMAGE"} {
			if v, _ := n.AppsPin(pin); !pinnedImage.MatchString(v) {
				h.Die("%s in nodes/%s/apps/versions.env is not pinned as\n       <image>:<tag>@sha256:<digest>.", pin, n.Name)
			}
		}
	}
	port := n.Getenv("IMPORT_SERVICE_PORT")
	if p, _ := strconv.Atoi(port); !portNumber.MatchString(port) || p > 65535 {
		h.Die("IMPORT_SERVICE_PORT in nodes/%s/node.env is '%s', not a port.", n.Name, port)
	}
	if !n.ImportRecoveryKeyIsHex(n.Getenv("IMPORT_SERVICE_RECOVERY_PUBLIC_KEY")) {
		h.Die("IMPORT_SERVICE_RECOVERY_PUBLIC_KEY in nodes/%s/node.env is not hex, two\n       digits a byte.", n.Name)
	}

	// --- 1. Firewall ------------------------------------------------------

	h.Say("[1/5] Firewall")
	h.StreamOK(h.Self, importfirewall.Name)
	if d.replicas != "" {
		if !d.tool("install", "-d", "-m", "0555", h.Files.Path(LBGate)) {
			h.Die("could not create %s", LBGate)
		}
	}

	// --- 2. Address -------------------------------------------------------

	// The service refuses the wildcard address, and its healthcheck dials
	// the same address, so the container gets a fixed one,
	// ImportServiceAddress's. Derived here rather than committed. A container
	// that already holds it stops the deploy rather than sharing it.
	h.Say("[2/5] Address on the filone network")
	if d.replicas != "" {
		// Each replica listens on the address its own host name resolves to.
		h.Say("  none fixed: %s replicas", d.replicas)
	} else {
		subnet, ok := h.OutOK("docker", "network", "inspect", "-f", "{{(index .IPAM.Config 0).Subnet}}", "filone")
		if !ok {
			h.Die("could not read the subnet of the filone network")
		}
		address, ok := n.ImportServiceAddress(subnet)
		if !ok {
			h.Die("could not derive the service's address from the filone network's %s", subnet)
		}
		holders, ok := h.OutOK("docker", "network", "inspect",
			"-f", `{{range .Containers}}{{.Name}} {{.IPv4Address}}{{"\n"}}{{end}}`, "filone")
		if !ok {
			h.Die("could not list the containers on the filone network")
		}
		var holder []string
		for _, line := range sys.Lines(holders + "\n") {
			f := strings.Fields(line)
			name, addr := "", ""
			if len(f) > 0 {
				name = f[0]
			}
			if len(f) > 1 {
				addr = f[1]
			}
			if sys.TrimSuffixLongest(addr, "/") == address && name != container {
				holder = append(holder, name)
			}
		}
		if len(holder) > 0 {
			who := strings.Join(holder, "\n")
			h.Die("%s holds %s on the filone network, the address the\n       import service listens on. Recreate %s so Docker gives it another.", who, address, who)
		}
		h.Env.Set("IMPORT_SERVICE_CONTAINER_ADDRESS", address)
		h.Say("  %s", address)
	}

	// --- 3. Render --------------------------------------------------------

	h.Say("[3/5] Rendering the service's secrets")

	if code := d.run1("install", "-d", "-m", "0500", "-o", serviceUID, "-g", serviceUID, h.Files.Path(ServiceSecrets)); code != 0 {
		h.Exit(code)
	}

	// Each read in its own assignment before it is used, as in deploy-apps,
	// so a missing secret ends the run instead of rendering an empty one.
	// The PEMs get back the trailing newline OpenBao drops. Each changed file
	// forgets the recorded hash at once, so a run that dies part way through
	// still leaves the service marked changed for the next pass.
	rendered := false
	render := func(changed bool) { n.Mark(&rendered, n.ForgetHashOnChange(hashName, changed)) }
	render(n.WriteSecretFile(ServiceSecrets+"/server.pem", n.BaoGet(baoPath, "tls_cert")+"\n"))
	render(n.WriteSecretFile(ServiceSecrets+"/server-key.pem", n.BaoGet(baoPath, "tls_key")+"\n"))
	render(n.WriteSecretFile(ServiceSecrets+"/client-ca.pem", n.BaoGet(baoPath, "client_ca")+"\n"))

	// libpq's password file, matching any host, port, database and user,
	// since the DSN names them.
	ledgerPassword := n.BaoGet(baoPath, "ledger_password")
	d.plainValue("ledger_password", ledgerPassword)
	render(n.WriteSecretFile(ServiceSecrets+"/pgpass", n.ImportPgpassLine(ledgerPassword)+"\n"))

	render(n.WriteSecretFile(ServiceSecrets+"/s3-secret-key", n.BaoGet(baoPath, "s3_secret_key")))

	// The site secret every pack's keys derive from. OpenBao holds it as
	// base64 of exactly 32 bytes and the file holds the same text, which the
	// service decodes itself. ImportSiteSecretFile refuses a value the
	// service would refuse.
	siteSecret := n.BaoGet(baoPath, "site_secret")
	render(n.ImportSiteSecretFile(node.BaoMount+"/"+baoPath+"#site_secret", ServiceSecrets+"/site-secret", siteSecret))

	// The buckets the service assigns accounts to, in fill order, which
	// create-estate-buckets writes. Without a list the service assigns none
	// and every account's packs go to IMPORT_SERVICE_S3_BUCKET, and a list
	// rendered before is removed. A list the service would refuse stops the
	// deploy here.
	bucketsFile := ""
	if n.BaoHas(baoPath, node.EstateBucketsBaoField) {
		buckets := n.BaoGet(baoPath, node.EstateBucketsBaoField)
		if why, ok := node.BucketListValid(buckets); !ok {
			h.Die("OpenBao's %s/%s#%s is not a list the service\n       would read: %s", node.BaoMount, baoPath, node.EstateBucketsBaoField, why)
		}
		render(n.WriteSecretFile(ServiceSecrets+"/buckets", buckets+"\n"))
		bucketsFile = "/run/import/buckets"
		h.Say("  %d buckets to assign accounts from", nonEmptyLines(buckets))
	} else {
		render(d.removeIfPresent(ServiceSecrets + "/buckets"))
	}
	h.Env.Set("IMPORT_SERVICE_S3_BUCKETS_FILE", bucketsFile)

	// The service reads its files as its own user; compose reads the env
	// file as root.
	if !d.tool(append([]string{"chown", serviceUID + ":" + serviceUID}, d.glob(ServiceSecrets)...)...) {
		h.Die("could not give %s to the service's user", ServiceSecrets)
	}

	dsn := n.BaoGet(baoPath, "ledger_dsn")
	accessKeyID := n.BaoGet(baoPath, "s3_access_key_id")
	d.plainValue("ledger_dsn", dsn)
	d.plainValue("s3_access_key_id", accessKeyID)
	// The password lives in the password file; libpq would use one in the
	// DSN first, and the DSN is the less guarded of the two.
	if n.LedgerDSNHasPassword(dsn) {
		h.Die("OpenBao's %s/%s#ledger_dsn carries a password. Store the DSN\n       without it; the password goes in #ledger_password.", node.BaoMount, baoPath)
	}

	// With replicas, PgBouncer holds the connection to the ledger: its
	// database line, timeouts and keepalives come from the DSN, its pool from
	// the replica count, and its auth file from the same password the
	// replicas' password file carries, which they send it over SCRAM. The
	// replicas get a DSN that names PgBouncer instead. Each changed file
	// forgets PgBouncer's recorded hash, as the service's do.
	pgbouncerRendered := false
	if d.replicas != "" {
		n.ImportLedgerFieldsExport(node.BaoMount+"/"+baoPath+"#ledger_dsn", dsn)
		count, _ := strconv.Atoi(d.replicas)
		n.ImportPgbouncerPoolExport(count)
		if code := d.run1("install", "-d", "-m", "0500", "-o", pgbouncerUID, "-g", pgbouncerGID, h.Files.Path(PgbouncerSecrets)); code != 0 {
			h.Exit(code)
		}
		renderPgbouncer := func(changed bool) {
			n.Mark(&pgbouncerRendered, n.ForgetHashOnChange("apps-"+pgbouncer, changed))
		}
		renderPgbouncer(n.RenderTemplate(n.NodeDir+"/apps/templates/import-pgbouncer.ini.tpl", PgbouncerSecrets+"/pgbouncer.ini"))
		password := n.BaoGet(baoPath, "ledger_password")
		authLine := n.ImportPgbouncerAuthLine(n.Getenv("LEDGER_USER"), password)
		renderPgbouncer(n.WriteSecretFile(PgbouncerSecrets+"/userlist.txt", authLine+"\n"))
		if !d.tool(append([]string{"chown", pgbouncerUID + ":" + pgbouncerGID}, d.glob(PgbouncerSecrets)...)...) {
			h.Die("could not give %s to PgBouncer's user", PgbouncerSecrets)
		}
		dsn = "host=" + pgbouncer + " port=6432 dbname=" + n.Getenv("LEDGER_DBNAME") + " user=" + n.Getenv("LEDGER_USER")
		dsn += " sslmode=disable connect_timeout=" + n.Getenv("LEDGER_CONNECT_TIMEOUT")
		if app := n.Getenv("LEDGER_APPLICATION_NAME"); app != "" {
			dsn += " application_name=" + app
		}
		for _, k := range []string{"IMPORT_PGBOUNCER_POOL", "IMPORT_PGBOUNCER_CLIENTS", "LEDGER_HOST", "LEDGER_PORT",
			"LEDGER_DBNAME", "LEDGER_USER", "LEDGER_CONNECT_TIMEOUT", "LEDGER_APPLICATION_NAME",
			"LEDGER_CONNECT_QUERY", "LEDGER_TCP_KEEPALIVE", "LEDGER_TCP_KEEPIDLE", "LEDGER_TCP_KEEPINTVL",
			"LEDGER_TCP_KEEPCNT"} {
			h.Env.Unset(k)
		}
	}
	h.Env.Set("IMPORT_SERVICE_LEDGER_DSN", dsn)
	h.Env.Set("IMPORT_SERVICE_S3_ACCESS_KEY_ID", accessKeyID)
	render(n.RenderTemplate(n.NodeDir+"/apps/templates/import-service.env.tpl", node.SecretsDir+"/import-service.env"))
	h.Env.Unset("IMPORT_SERVICE_LEDGER_DSN")
	h.Env.Unset("IMPORT_SERVICE_S3_ACCESS_KEY_ID")
	h.Env.Unset("IMPORT_SERVICE_S3_BUCKETS_FILE")

	// --- 4. Pull ----------------------------------------------------------

	// Only when the host lacks the pinned image, as deploy-apps pulls. The
	// image is private: the login goes into a Docker config directory on the
	// secrets tmpfs, used for this one pull and removed with it, so no
	// registry credential is left on the disk.
	h.Say("[4/5] Image")
	if h.Quiet("docker", "image", "inspect", image) {
		h.Say("  present")
	} else {
		registry := sys.TrimSuffixLongest(image, "/")
		username := n.BaoGet(baoPath, "registry_username")
		token := n.BaoGet(baoPath, "registry_token")
		dir, err := os.MkdirTemp(h.Files.Path(node.SecretsDir), ".docker.")
		if err != nil {
			h.Warn("mktemp: failed to create directory via template '%s/.docker.XXXXXX': %v", node.SecretsDir, err)
			h.Die("mktemp failed in %s", node.SecretsDir)
		}
		d.dockerConfig = dir
		env := h.Env.With("DOCKER_CONFIG=" + dir)
		if !h.Exec(sys.Cmd{Argv: []string{"docker", "login", registry, "--username", username, "--password-stdin"},
			Env: env, Stdin: []byte(token + "\n"), Stderr: h.Stderr}).OK() {
			h.Die("could not log in to %s with %s/%s#registry_username", registry, node.BaoMount, baoPath)
		}
		if !h.Exec(sys.Cmd{Argv: []string{"docker", "pull", "--quiet", image}, Env: env, Stderr: h.Stderr}).OK() {
			h.Die("could not pull %s", image)
		}
		_ = os.RemoveAll(dir)
		d.dockerConfig = ""
		h.Say("  pulled")
	}

	if d.replicas != "" {
		// An image from before the ledger held the imports keeps them in
		// process memory, so replicas of it would answer for each other
		// wrongly. Read from the image's label, with nothing run.
		if !n.ImportImageIsStateless(image) {
			h.Die("IMPORT_SERVICE_REPLICAS is set in nodes/%s/node.env, but %s\n       keeps its imports in process memory: it has no io.fil-one.import-service.stateless=5\n       label. Pin an image that has, or leave IMPORT_SERVICE_REPLICAS empty.", n.Name, image)
		}
		// Both are public images.
		h.StreamOK(d.composeImport("pull", "--quiet", "--policy", "missing", pgbouncer, lb)...)
		h.Say("  the load balancer's and PgBouncer's images are present")
	}

	// --- 5. Deploy --------------------------------------------------------

	// Same change detection as deploy-rag's: --no-recreate alone would never
	// apply a new digest or a re-rendered file to a running container.
	h.Say("[5/5] The service")

	if d.replicas != "" {
		// One at a time, each healthy before the next: replicas that start
		// before PgBouncer listens fail their start check, and the load
		// balancer can only take the port once the single process, recreated
		// as replicas, gives it up.
		h.Say("  %s replicas behind %s, with %s in front of the ledger", d.replicas, lb, pgbouncer)
		d.deployOne(pgbouncer, "apps-"+pgbouncer, pgbouncerRendered)
		d.deployOne(service, hashName, rendered)
		d.deployOne(lb, "apps-"+lb, false)
	} else {
		// The load balancer, when replicas ran before, holds the port.
		n.ImportServiceRemove(lbContainer)
		n.ImportServiceRemove(pgbouncerContainer)
		d.rmRF(PgbouncerSecrets, LBGate)
		d.rm(n.StateDir+"/apps-"+lb+".sha256", n.StateDir+"/apps-"+pgbouncer+".sha256")
		d.deployOne(service, hashName, rendered)
	}

	d.rm(d.retry)
	h.Say("=== import service deploy complete ===")
}

// startUnchanged is start_unchanged, as deploy-rag's: start a service whose
// image and definition match what was recorded, and bring back a container
// that went unhealthy after it was. One process is recreated, as always. A
// replica is restarted on its own, by RestartUnhealthy, which reconcile also
// runs on every pass; the up after it restores the replica count.
func (d *deploy) startUnchanged(svc string) {
	n, h := d.n, d.h
	r := h.Exec(sys.Cmd{Argv: d.composeImport("ps", "-aq", svc), Stderr: h.Stderr})
	if !r.OK() {
		h.Die("could not list %s's containers", svc)
	}
	unhealthy, ok := n.UnhealthyContainers(sys.Fields(r.Out())...)
	if !ok {
		h.Die("could not inspect %s's containers", svc)
	}
	switch {
	case len(unhealthy) == 0:
		h.Say("  %s: nothing changed", svc)
	case d.replicas == "":
		h.Say("  %s: nothing changed, but it is unhealthy; recreating it", svc)
		h.StreamOK(d.composeImport("up", "-d", "--force-recreate", "--no-deps", svc)...)
		return
	default:
		if !n.RestartUnhealthy(svc, unhealthy...) {
			h.Die("could not restart %s's unhealthy container", svc)
		}
	}
	h.StreamOK(d.composeImport("up", "-d", "--no-recreate", "--no-deps", svc)...)
}

// deployOne is deploy_one: deploy one service, recreated when changed or
// when its image or definition differs from what was recorded under name, and
// wait for it.
func (d *deploy) deployOne(svc, name string, changed bool) {
	n, h := d.n, d.h
	n.Mark(&changed, n.ImageDiffers(d.composeImport, svc))
	hash := n.ComposeConfigHash(d.composeImport, svc, "")
	n.Mark(&changed, n.ConfigChanged(name, hash))
	if changed {
		h.StreamOK(d.composeImport("up", "-d", "--force-recreate", "--no-deps", svc)...)
	} else {
		d.startUnchanged(svc)
	}
	n.WaitHealthy(d.composeImport, 180, svc)
	n.ConfigHashRecord(name, hash)
}

// plainValue is plain_value: a value written into the single-quoted env file
// or the password file is one line with no quote. Named in the message,
// never printed.
func (d *deploy) plainValue(field, value string) {
	if strings.ContainsAny(value, "'\n\r") {
		d.h.Die("OpenBao's %s/%s#%s holds a quote or a line break, which the\n       service's env file cannot carry. Store it again without one.", node.BaoMount, baoPath, field)
	}
}

// removeIfPresent is remove_if_present: remove a rendered file that is no
// longer wanted, answering "changed" as WriteSecretFile does: true when there
// was one to remove.
func (d *deploy) removeIfPresent(p string) bool {
	if !d.h.Files.Exists(p) {
		return false
	}
	if err := d.h.Files.Remove(p); err != nil {
		d.h.Die("could not remove %s", p)
	}
	return true
}

// tool runs a system tool, install or chown, that sets an owner the Files
// layer does not: its output passed through, and whether it succeeded.
func (d *deploy) tool(argv ...string) bool { return d.run1(argv...) == 0 }

func (d *deploy) run1(argv ...string) int {
	return d.h.Exec(sys.Cmd{Argv: argv, Stdout: d.h.Stdout, Stderr: d.h.Stderr}).Code
}

// glob is "$dir"/*: the directory's entries, as this machine names them, or
// the pattern itself when there are none.
func (d *deploy) glob(dir string) []string {
	matches := d.h.Files.Glob(dir + "/*")
	if len(matches) == 0 {
		return []string{d.h.Files.Path(dir) + "/*"}
	}
	out := make([]string, len(matches))
	for i, m := range matches {
		out[i] = d.h.Files.Path(m)
	}
	return out
}

// rm is rm -f under errexit.
func (d *deploy) rm(paths ...string) {
	for _, p := range paths {
		if err := d.h.Files.Remove(p); err != nil {
			d.h.Warn("rm: cannot remove '%s': %v", p, err)
			d.h.Exit(1)
		}
	}
}

// rmRF is rm -rf under errexit.
func (d *deploy) rmRF(paths ...string) {
	for _, p := range paths {
		if err := d.h.Files.RemoveAll(p); err != nil {
			d.h.Warn("rm: cannot remove '%s': %v", p, err)
			d.h.Exit(1)
		}
	}
}

// hasLine is grep -qx.
func hasLine(text, line string) bool {
	for _, l := range sys.Lines(text) {
		if l == line {
			return true
		}
	}
	return false
}

// nonEmptyLines is $(grep -c . <<<"$text").
func nonEmptyLines(text string) int {
	k := 0
	for _, l := range sys.Lines(text + "\n") {
		if l != "" {
			k++
		}
	}
	return k
}
