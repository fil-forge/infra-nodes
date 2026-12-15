package deployimport

// The fake behind deploy-import's tests, the port of deploy-import.test.sh's
// stubs. Where the bash test stubbed lib.sh, the Go test runs the node
// package's real functions against a fake docker: compose answers the
// service list, the definition, ps, up and pull; `docker exec ... bao` answers
// OpenBao's import-service secrets; inspect, restart and rm act on the
// containers the fake keeps; the import-firewall child, install and chown are
// recorded. events is the order of what the bash stubs appended to their calls
// file: "firewall", "install ...", "chown ...", "compose <args>", "healthy
// <service>", "restart <id>", "remove <container>", "image-check <image>",
// "network-inspect".

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

const (
	nodeDir = "/opt/fil-one/nodes/test"
	state   = "/mnt/fil-one/control/state"
	digest  = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	image   = "registry.example/import:v1@" + digest
)

// The templates stand in for the node's: each line names what the bash
// stub's render_template logged.
const (
	serviceTemplate   = "dsn=${IMPORT_SERVICE_LEDGER_DSN}\nbuckets_file=${IMPORT_SERVICE_S3_BUCKETS_FILE}\nkey=${IMPORT_SERVICE_S3_ACCESS_KEY_ID}\n"
	pgbouncerTemplate = "pool=${IMPORT_PGBOUNCER_POOL} clients=${IMPORT_PGBOUNCER_CLIENTS} db=${LEDGER_DBNAME}\n"
)

// A valid site secret: base64 of 32 bytes.
const siteSecret = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="

type fake struct {
	*systest.Env
	t *testing.T

	mu sync.Mutex
	// replicas is IMPORT_SERVICE_REPLICAS; placeholder leaves
	// IMPORT_SERVICE_LEASE_HOLDER a placeholder.
	replicas    string
	placeholder bool
	// buckets is OpenBao's import-service#buckets, absent when empty.
	buckets string
	// inMemory is an image without the stateless label.
	inMemory bool
	// broken lists services that never turn healthy, unhealthy containers
	// Docker reports unhealthy.
	broken, unhealthy map[string]bool
	// containers are the containers that exist, by name.
	containers map[string]bool
	events     []string
	// onEvent runs at each event, as it is logged.
	onEvent func(event string)
	// imageAbsent makes the host lack the image, and loginFails the
	// registry refuse the login, so a run stops after it has rendered.
	imageAbsent, loginFails bool
	status                  int
}

func newFake(t *testing.T) *fake {
	t.Helper()
	f := &fake{Env: systest.New(t), t: t, broken: map[string]bool{}, unhealthy: map[string]bool{}, containers: map[string]bool{}}
	f.Write(node.NodeConf, "FILONE_NODE=test\nFILONE_CHECKOUT=/opt/fil-one\n")
	f.Write(nodeDir+"/apps/versions.env", "IMPORT_SERVICE_IMAGE="+image+"\nIMPORT_LB_IMAGE=haproxy:3.2-alpine@"+digest+"\nIMPORT_PGBOUNCER_IMAGE=registry.example/pgbouncer:1@"+digest+"\n")
	f.Write(nodeDir+"/apps/compose.yml", "services: {}\n")
	f.Write(nodeDir+"/apps/import-replicas.yml", "services: {}\n")
	f.Write(nodeDir+"/apps/templates/import-service.env.tpl", serviceTemplate)
	f.Write(nodeDir+"/apps/templates/import-pgbouncer.ini.tpl", pgbouncerTemplate)
	f.Mkdir(state)
	f.Write(node.SecretsDir+"/apps.env", "")
	f.Write(node.BaoTokenFile, "host-token\n")
	f.Run.Default = f.answer
	return f
}

func (f *fake) nodeEnv() string {
	lease := "lease-holder"
	if f.placeholder {
		lease = "PLACEHOLDER"
	}
	return fmt.Sprintf("FILONE_NODE=test\nIMPORT_SERVICE_PORT=8443\nIMPORT_SERVICE_ALLOWED_CLIENTS=capture-1\n"+
		"IMPORT_SERVICE_LEASE_HOLDER=%s\nIMPORT_SERVICE_S3_BUCKET=bucket\nIMPORT_SERVICE_RECOVERY_PUBLIC_KEY=ab\n"+
		"IMPORT_SERVICE_REPLICAS=%s\n", lease, f.replicas)
}

// deploy runs the command as a reconcile pass would, with a fresh
// environment and lock.
func (f *fake) deploy() {
	f.Write(nodeDir+"/node.env", f.nodeEnv())
	f.Host.Env = sys.NewEnv("PATH=/usr/sbin:/usr/bin:/sbin:/bin")
	f.Host.Locks = &systest.Locks{}
	f.Output.Reset()
	f.status = sys.Main(func() { Main(f.Host, nil) })
}

// prior is the deploy a case starts after, as the bash test's recorded
// hashes stood for: it must succeed. The calls and events it made are
// forgotten.
func (f *fake) prior() {
	f.t.Helper()
	f.deploy()
	if f.status != 0 {
		f.t.Fatalf("the earlier deploy failed:\n%s", f.Output.String())
	}
	f.Run.Reset()
	f.mu.Lock()
	f.events = nil
	f.mu.Unlock()
}

func (f *fake) log(event string) {
	f.mu.Lock()
	f.events = append(f.events, event)
	hook := f.onEvent
	f.mu.Unlock()
	if hook != nil {
		hook(event)
	}
}

var composePrefix = regexp.MustCompile(`^docker compose --project-directory \S+ -p filone-apps --env-file \S+ --env-file \S+ --env-file \S+ `)

// answer is the fake docker, and the tools around it.
func (f *fake) answer(c sys.Cmd) sys.Result {
	argv := c.Argv
	line := strings.Join(argv, " ")
	switch {
	case argv[0] == f.Self:
		f.log("firewall")
		return sys.Result{}
	case argv[0] == "install":
		f.log(line)
		_ = os.MkdirAll(argv[len(argv)-1], 0o755)
		return sys.Result{}
	case argv[0] == "chown":
		f.log(line)
		return sys.Result{}
	case argv[0] != "docker":
		return systest.Fail(127, argv[0]+": not stubbed\n")
	}
	if m := composePrefix.FindString(line); m != "" {
		return f.compose(strings.TrimPrefix(line, m), argv)
	}
	switch argv[1] {
	case "compose":
		// config --no-interpolate --services
		return systest.OK("ingot\nimport-service\nimport-lb\nimport-pgbouncer\n")
	case "exec":
		return f.bao(argv)
	case "network":
		f.log("network-inspect")
		if strings.Contains(line, "Subnet") {
			return systest.OK("172.30.0.0/16\n")
		}
		return systest.OK("filone-ingot 172.30.0.2/16\n")
	case "image":
		switch {
		case strings.Contains(line, "io.fil-one.import-service.stateless"):
			f.log("image-check " + argv[len(argv)-1])
			if f.inMemory {
				return systest.OK("\n")
			}
			return systest.OK("5\n")
		case strings.Contains(line, "{{.Id}}"):
			return systest.OK("sha256:image\n")
		}
		if f.imageAbsent {
			return systest.Fail(1, "Error: No such image\n")
		}
		return sys.Result{}
	case "inspect":
		return f.inspect(argv)
	case "login":
		if f.loginFails {
			return systest.Fail(1, "Error response from daemon: unauthorized\n")
		}
		return sys.Result{}
	case "restart":
		f.log("restart " + argv[2])
		return sys.Result{}
	case "rm":
		f.mu.Lock()
		delete(f.containers, argv[3])
		f.mu.Unlock()
		f.log("remove " + argv[3])
		return sys.Result{}
	case "ps":
		// The import service's containers, by compose label.
		f.mu.Lock()
		defer f.mu.Unlock()
		var ids []string
		for _, id := range []string{"id-import-service-1", "id-import-service-2", "id-import-service"} {
			if f.containers[id] {
				ids = append(ids, id)
			}
		}
		return systest.OK(strings.Join(ids, "\n") + "\n")
	}
	return systest.Fail(2, "unexpected docker "+line+"\n")
}

// ids is what `compose ps -aq <service>` lists.
func (f *fake) ids(service string, withReplicas bool) []string {
	if service == "import-service" && withReplicas {
		return []string{"id-import-service-1", "id-import-service-2"}
	}
	return []string{"id-" + service}
}

func (f *fake) compose(args string, argv []string) sys.Result {
	withReplicas := strings.Contains(args, "import-replicas.yml")
	rest := args
	for strings.HasPrefix(rest, "-f ") {
		rest = strings.SplitN(rest, " ", 3)[2]
	}
	words := strings.Fields(rest)
	service := words[len(words)-1]
	switch words[0] {
	case "config":
		return systest.OK(`{"name": "filone-apps", "services": {` +
			`"import-service": {"image": "` + image + `"}, "import-lb": {"image": "haproxy"}, "import-pgbouncer": {"image": "pgbouncer"}}}`)
	case "ps":
		f.mu.Lock()
		defer f.mu.Unlock()
		var out []string
		for _, id := range f.ids(service, withReplicas) {
			if f.containers[id] {
				out = append(out, id)
			}
		}
		if len(out) == 0 {
			return sys.Result{}
		}
		return systest.OK(strings.Join(out, "\n") + "\n")
	case "up":
		f.log("compose " + args)
		f.mu.Lock()
		for _, id := range f.ids(service, withReplicas) {
			f.containers[id] = true
		}
		f.containers["filone-"+service] = true
		f.mu.Unlock()
		return sys.Result{}
	case "pull":
		f.log("compose " + args)
		return sys.Result{}
	}
	return systest.Fail(2, "unexpected compose "+args+"\n")
}

// inspect answers unhealthy_containers' `inspect --type container -f ...`,
// container_exists' `inspect --type container <name>`, wait_healthy's
// health read and image_differs' image read.
func (f *fake) inspect(argv []string) sys.Result {
	event := ""
	defer func() {
		if event != "" {
			f.log(event)
		}
	}()
	f.mu.Lock()
	defer f.mu.Unlock()
	line := strings.Join(argv, " ")
	switch {
	case len(argv) == 5 && argv[2] == "--type":
		if f.containers[argv[4]] {
			return systest.OK("[]\n")
		}
		return systest.Fail(1, "Error: No such container: "+argv[4]+"\n")
	case argv[2] == "--type":
		if f.unhealthy[argv[len(argv)-1]] {
			return systest.OK("running unhealthy\n")
		}
		return systest.OK("running healthy\n")
	case strings.Contains(line, "{{.Image}}"):
		return systest.OK("sha256:image\n")
	case strings.Contains(line, "{{.RestartCount}}"):
		var out []string
		healthy := true
		for _, id := range argv[4:] {
			service := strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(id, "id-"), "-1"), "-2")
			health := "healthy"
			if f.broken[service] {
				health, healthy = "unhealthy", false
			}
			out = append(out, "/"+id+"|running|"+health+"|0|0|2020-01-01T00:00:00Z")
		}
		if healthy && len(argv) > 4 {
			service := strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(argv[4], "id-"), "-1"), "-2")
			event = "healthy " + service
		}
		return systest.OK(strings.Join(out, "\n") + "\n")
	}
	return systest.Fail(2, "unexpected docker "+line+"\n")
}

// bao answers `docker exec ... bao`, status and kv get of import-service.
func (f *fake) bao(argv []string) sys.Result {
	i := 0
	for i < len(argv) && argv[i] != "bao" {
		i++
	}
	args := argv[i+1:]
	if len(args) == 1 && args[0] == "status" {
		return sys.Result{}
	}
	field := ""
	for _, a := range args {
		if strings.HasPrefix(a, "-field=") {
			field = strings.TrimPrefix(a, "-field=")
		}
	}
	switch field {
	case "ledger_dsn":
		return systest.OK("host=db.example dbname=ledger user=import sslmode=verify-full\n")
	case "buckets":
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.buckets == "" {
			return systest.Fail(2, "No value found\n")
		}
		return systest.OK(f.buckets + "\n")
	case "site_secret":
		return systest.OK(siteSecret + "\n")
	case "":
		return systest.Fail(2, "unexpected bao "+strings.Join(args, " ")+"\n")
	}
	return systest.OK("value\n")
}

// --- Checks ------------------------------------------------------------------

// lineOf is the index of the first event matching pattern, or -1.
func (f *fake) lineOf(pattern string) int {
	re := regexp.MustCompile(pattern)
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, e := range f.events {
		if re.MatchString(e) {
			return i
		}
	}
	return -1
}

func (f *fake) called(pattern string) bool    { return f.lineOf(pattern) >= 0 }
func (f *fake) notCalled(pattern string) bool { return !f.called(pattern) }

// before reports both called, the first earlier.
func (f *fake) before(a, b string) bool {
	i, j := f.lineOf(a), f.lineOf(b)
	return i >= 0 && j >= 0 && i < j
}

func (f *fake) said(s string) bool { return strings.Contains(f.Output.String(), s) }

// inode is a file's inode number, or 0, to tell a file rewritten from one
// left alone.
func (f *fake) inode(p string) uint64 {
	fi, err := os.Stat(f.Files.Path(p))
	if err != nil {
		return 0
	}
	return fi.Sys().(*syscall.Stat_t).Ino
}

// replicaFile is the compose arguments of a replica deploy's file.
const replicaFile = `-f [^ ]*/import-replicas.yml`
