// Package appstest is the node the tests of the app lifecycle commands
// (keygen, onboarding-request, store-hilt-proof, provision-apps, reset-apps,
// pdp-gate) run against: a node.conf and node.env under a test root, an
// OpenBao that keeps its KV store in memory, the apps compose project's
// services and data directories, and Docker's containers. A test adds a
// handler for any other command, or to make one of these fail.
package appstest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

// The node's paths.
const (
	NodeName = "test/node"
	Checkout = "/opt/checkout"
	NodeDir  = Checkout + "/nodes/" + NodeName
	StateDir = node.DefaultControlDir + "/state"
)

// Secret is one OpenBao path: its fields in the order they were written.
type Secret struct {
	Keys   []string
	Fields map[string]string
}

// Node is a test's node and the fakes behind it.
type Node struct {
	*systest.Env

	// Bao is the KV store of the node's OpenBao, by path.
	Bao map[string]*Secret
	// Sealed makes `bao status` answer sealed.
	Sealed bool
	// Services are the apps project's services, in compose.yml's order.
	Services []string
	// DataDirs are the directories services mount at /data/piri.
	DataDirs map[string]string
	// Containers are Docker's containers, by name, true when running.
	Containers map[string]bool

	// mu serialises the fake's answers, for a command that runs another in
	// the background.
	mu sync.Mutex
}

// DefaultEnv is a staging node.env with what every command reads.
const DefaultEnv = `FILONE_NODE=test/node
STAGE=staging
REGION_LABEL=eu-central-3
FILONE_TAKES_BACKUPS=false
INGOT_DID=did:web:ingot.example.test
INGOT_HOSTNAME=ingot.example.test
INGOT_LOCAL_BLOB_MAX_BYTES=1000000
SPRUE_DID=did:web:sprue.example.test
PIRI_HOSTNAME_SUFFIX=piri.example.test
`

// New is a node with nodeEnv as its node.env, two Piris and Ingot in the
// apps project, and an OpenBao with a host token and nothing stored.
func New(t testing.TB, nodeEnv string) *Node {
	t.Helper()
	e := systest.New(t)
	n := &Node{
		Env:        e,
		Bao:        map[string]*Secret{},
		Services:   []string{"piri-0", "piri-1", "ingot"},
		DataDirs:   map[string]string{"piri-0": "/mnt/fil-one/piri-0/piri", "piri-1": "/mnt/fil-one/piri-1/piri"},
		Containers: map[string]bool{},
	}
	e.Write(node.NodeConf, "FILONE_NODE="+NodeName+"\nFILONE_CHECKOUT="+Checkout+"\n")
	e.Write(NodeDir+"/node.env", nodeEnv)
	e.Mkdir(StateDir)
	e.Write(node.BaoTokenFile, "host-token\n")
	e.Run.Default = n.answer
	return n
}

// Put stores fields at path, as field, value pairs.
func (n *Node) Put(path string, fieldValues ...string) {
	s := n.Bao[path]
	if s == nil {
		s = &Secret{Fields: map[string]string{}}
		n.Bao[path] = s
	}
	for i := 0; i+1 < len(fieldValues); i += 2 {
		if _, ok := s.Fields[fieldValues[i]]; !ok {
			s.Keys = append(s.Keys, fieldValues[i])
		}
		s.Fields[fieldValues[i]] = fieldValues[i+1]
	}
}

// Get is a stored field, and whether it is there.
func (n *Node) Get(path, field string) (string, bool) {
	s := n.Bao[path]
	if s == nil {
		return "", false
	}
	v, ok := s.Fields[field]
	return v, ok
}

// Onboarded stores what keygen and store-hilt-proof leave for every Piri and
// Ingot.
func (n *Node) Onboarded() {
	for _, s := range n.Services {
		if s == "ingot" {
			continue
		}
		n.Put(s, "identity_pem", "PEM-"+s, "did", "did:key:z"+strings.ReplaceAll(s, "-", ""),
			"sprue_proof", "proof-"+s, "owner_wallet_key", "key-"+s, "owner_wallet_address", "0xaddr-"+s)
	}
	n.Put("ingot", "identity_pem", "PEM-ingot", "did", "did:key:zingot", "hilt_proof", "hilt")
}

// Status runs a command's entry point and returns its exit status.
func (n *Node) Status(fn func()) int {
	n.Output.Reset()
	n.Out.Reset()
	n.Err.Reset()
	return sys.Main(fn)
}

// BaoLines are the bao commands run, as "bao <args>" lines.
func (n *Node) BaoLines() []string {
	var out []string
	for _, c := range n.Run.Calls() {
		if args, ok := baoArgs(c.Argv); ok {
			out = append(out, "bao "+strings.Join(args, " "))
		}
	}
	return out
}

// baoArgs are the bao arguments of a `docker exec ... filone-openbao bao`
// command.
func baoArgs(argv []string) ([]string, bool) {
	if !systest.HasPrefix(argv, "docker", "exec", "-i") {
		return nil, false
	}
	for i, a := range argv {
		if a == node.BaoContainer && i+1 < len(argv) && argv[i+1] == "bao" {
			return argv[i+2:], true
		}
	}
	return nil, false
}

func (n *Node) answer(c sys.Cmd) sys.Result {
	n.mu.Lock()
	defer n.mu.Unlock()
	if args, ok := baoArgs(c.Argv); ok {
		return n.bao(args, c)
	}
	argv := c.Argv
	if argv[0] != "docker" || len(argv) < 2 {
		return sys.Result{}
	}
	switch {
	case systest.HasPrefix(argv, "docker", "compose", "--project-directory", n.Files.Path(NodeDir+"/apps")) ||
		systest.HasPrefix(argv, "docker", "compose", "--project-directory", NodeDir+"/apps"):
		if systest.Contains(argv, "--services") {
			return systest.OK(strings.Join(n.Services, "\n") + "\n")
		}
		return systest.OK(n.composeJSON())
	case systest.HasPrefix(argv, "docker", "inspect", "-f", "{{.State.Running}}"):
		running, ok := n.Containers[argv[4]]
		if !ok {
			return systest.Fail(1, "Error: No such object: "+argv[4]+"\n")
		}
		return systest.OK(fmt.Sprintf("%v\n", running))
	case systest.HasPrefix(argv, "docker", "inspect", "--type", "container"):
		if _, ok := n.Containers[argv[4]]; !ok {
			return systest.Fail(1, "Error: No such container: "+argv[4]+"\n")
		}
		return systest.OK("[]\n")
	case systest.HasPrefix(argv, "docker", "ps", "-a", "--format", "{{.Names}}"):
		var names []string
		for name := range n.Containers {
			names = append(names, name)
		}
		sort.Strings(names)
		if len(names) == 0 {
			return sys.Result{}
		}
		return systest.OK(strings.Join(names, "\n") + "\n")
	case systest.HasPrefix(argv, "docker", "stop"):
		n.Containers[argv[2]] = false
		return systest.OK(argv[2] + "\n")
	}
	return sys.Result{}
}

// composeJSON is the apps project as `config --format json` prints it.
func (n *Node) composeJSON() string {
	services := map[string]any{}
	for _, s := range n.Services {
		def := map[string]any{"image": "example/" + s}
		if dir, ok := n.DataDirs[s]; ok {
			def["volumes"] = []any{map[string]any{"type": "bind", "source": dir, "target": "/data/piri"}}
		}
		services[s] = def
	}
	b, _ := json.Marshal(map[string]any{"name": "filone-apps", "services": services})
	return string(b) + "\n"
}

func (n *Node) bao(args []string, c sys.Cmd) sys.Result {
	if len(args) == 1 && args[0] == "status" {
		if n.Sealed {
			return sys.Result{Code: 2, Stdout: []byte("Sealed true\n")}
		}
		return systest.OK("Sealed false\n")
	}
	if len(args) < 4 || args[0] != "kv" {
		return systest.Fail(1, "unexpected bao command\n")
	}
	verb, mount, rest := args[1], args[2], args[3:]
	if mount != "-mount="+node.BaoMount {
		return systest.Fail(1, "unexpected mount\n")
	}
	switch verb {
	case "get":
		field, format := "", ""
		for len(rest) > 1 {
			switch {
			case strings.HasPrefix(rest[0], "-field="):
				field = strings.TrimPrefix(rest[0], "-field=")
			case strings.HasPrefix(rest[0], "-format="):
				format = strings.TrimPrefix(rest[0], "-format=")
			}
			rest = rest[1:]
		}
		path := rest[0]
		s := n.Bao[path]
		if s == nil {
			return systest.Fail(2, "No value found at filone/data/"+path+"\n")
		}
		if field != "" {
			v, ok := s.Fields[field]
			if !ok {
				return systest.Fail(1, "Field \""+field+"\" not present in secret\n")
			}
			return systest.OK(v)
		}
		if format == "json" {
			var b bytes.Buffer
			b.WriteString(`{"request_id":"r","data":{"data":{`)
			for i, k := range s.Keys {
				if i > 0 {
					b.WriteString(",")
				}
				kj, _ := json.Marshal(k)
				vj, _ := json.Marshal(s.Fields[k])
				b.Write(kj)
				b.WriteString(":")
				b.Write(vj)
			}
			b.WriteString(`},"metadata":{"version":1}}}` + "\n")
			return systest.OK(b.String())
		}
		return systest.OK("====== Data ======\n")
	case "put", "patch":
		path := rest[0]
		if verb == "patch" && n.Bao[path] == nil {
			return systest.Fail(2, "No value found at filone/data/"+path+"\n")
		}
		var pairs []string
		if len(rest) == 2 && rest[1] == "-" {
			var obj map[string]string
			if err := json.Unmarshal(c.Stdin, &obj); err != nil {
				return systest.Fail(1, "Failed to parse JSON input: "+err.Error()+"\n")
			}
			// The fields in the order the JSON gives them.
			dec := json.NewDecoder(bytes.NewReader(c.Stdin))
			dec.Token()
			for dec.More() {
				k, _ := dec.Token()
				v, _ := dec.Token()
				pairs = append(pairs, k.(string), v.(string))
			}
		} else {
			for _, kv := range rest[1:] {
				k, v, _ := strings.Cut(kv, "=")
				if v == "-" {
					v = strings.TrimSuffix(string(c.Stdin), "\n")
				}
				pairs = append(pairs, k, v)
			}
		}
		if verb == "put" {
			delete(n.Bao, path)
		}
		n.Put(path, pairs...)
		return systest.OK("Success!\n")
	}
	return systest.Fail(1, "unexpected kv command\n")
}
