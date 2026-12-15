// Package baofake is a node with an OpenBao for the tests of the commands
// that provision, snapshot and restore OpenBao: a checkout's node directory
// and node.conf under a test root, and a fake of the docker, systemctl and
// curl calls those commands make. docker answers `bao` in the node's OpenBao
// and in the throwaway verify container from a model of each, systemctl keeps
// the timers' state, curl answers central and S3, and the commands' children
// (Host.Self) answer from a table.
//
// It is the test fixture of restoreopenbao, snapshotopenbao,
// verifyopenbaosnapshot and the other OpenBao commands, kept in one place
// rather than copied into each.
package baofake

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

// Paths of the fixture.
const (
	Checkout  = "/opt/checkout"
	NodeName  = "test/node"
	NodeDir   = Checkout + "/nodes/" + NodeName
	Control   = node.DefaultControlDir
	State     = Control + "/state"
	RaftDir   = Control + "/openbao"
	Central   = "https://central.example"
	Image     = "openbao/openbao:2.6.0"
	SealToken = "seal-token-value"
	HostToken = "host-token-value"
	RootToken = "root-token-value"
	// Throwaway is the root token of a store `bao operator init` creates.
	Throwaway = "throwaway-root-token"
)

// Response is what curl answers: the body, the HTTP status -w appends, and
// curl's own exit status.
type Response struct {
	Body   string
	Status string
	Code   int
}

// Container is the model of one OpenBao container.
type Container struct {
	Exists, Running bool
	Initialised     bool
	// Sealed keeps an initialised store sealed, as a seal token central
	// refuses does.
	Sealed bool
	// Down is a server that does not answer at all: `bao status` exits 1.
	Down bool
	// Tokens are the tokens the store accepts; any other is denied with a 403.
	Tokens map[string]bool
}

// Node is the fixture: a systest Env with the model behind the fake.
type Node struct {
	*systest.Env
	T *testing.T

	Containers map[string]*Container
	// SnapshotTokens are the tokens of the store a snapshot holds, which a
	// restore puts in place.
	SnapshotTokens map[string]bool
	// SnapshotKV is the KV store a snapshot holds, which the verify
	// container answers from once restored.
	SnapshotKV map[string]map[string]string
	// KV is the node's filone mount: path, field, value.
	KV       map[string]map[string]string
	Policies map[string]bool
	Transit  map[string]bool
	Mounts   map[string]bool
	minted   int

	// Timers holds each unit's enabled state.
	Timers map[string]bool
	// Piris are the apps project's Piri services.
	Piris []string

	// Root generation.
	GenStarted  bool
	RecoveryKey string

	// SnapshotData is what `raft snapshot save` writes; empty writes an
	// empty file.
	SnapshotData string

	Unwrap, Renew, S3 Response
	// Uploads are the S3 puts: object URL and the file's content.
	Uploads []string

	// Children answers a child command (Host.Self <name>) with a status;
	// ChildRun, when set for a name, runs first.
	Children map[string]int
	ChildRun map[string]func()

	// Status is the last Run's exit status.
	Status int
}

// New is a staging node that takes backups, holds a seal token and a host
// token, and runs an unsealed OpenBao whose raft directory holds a store.
func New(t *testing.T) *Node {
	t.Helper()
	e := systest.New(t)
	f := &Node{
		Env: e, T: t,
		Containers: map[string]*Container{
			node.BaoContainer: {Exists: true, Running: true, Initialised: true,
				Tokens: map[string]bool{HostToken: true, RootToken: true}},
		},
		SnapshotTokens: map[string]bool{HostToken: true, RootToken: true},
		KV:             map[string]map[string]string{},
		Policies:       map[string]bool{},
		Transit:        map[string]bool{},
		Mounts:         map[string]bool{},
		Timers:         map[string]bool{},
		Piris:          []string{"piri-0", "piri-1"},
		RecoveryKey:    "recovery-key-value",
		SnapshotData:   "raft snapshot bytes\n",
		Unwrap:         Response{Status: "200", Body: `{"auth":{"client_token":"claimed-seal-token"}}`},
		Renew:          Response{Status: "200", Body: `{"auth":{"lease_duration":259200}}`},
		S3:             Response{Status: "200"},
		Children:       map[string]int{},
		ChildRun:       map[string]func(){},
	}
	e.Write(node.NodeConf, "FILONE_NODE="+NodeName+"\nFILONE_CHECKOUT="+Checkout+"\n")
	f.NodeEnv("")
	e.Write(NodeDir+"/platform/config/openbao/bao.hcl", `listener "tcp" {
  address = "127.0.0.1:8200"
}

seal "transit" {
  address    = "`+Central+`"
  mount_path = "transit"
  key_name   = "appliance-unseal-us-east-2"
}
`)
	e.Write(NodeDir+"/platform/versions.env", "OPENBAO_IMAGE="+Image+"\n")
	e.WriteMode(node.SealTokenFile, SealToken+"\n", 0o400)
	e.WriteMode(node.BaoTokenFile, HostToken+"\n", 0o400)
	e.Write(RaftDir+"/vault.db", "store\n")
	e.Write(RaftDir+"/raft/raft.db", "log\n")
	os.Chmod(e.Files.Path(RaftDir), 0o700)
	e.Mkdir(State)
	e.Mkdir("/tmp")
	e.Mkdir(node.SystemdDir)
	e.Run.Default = f.answer
	return f
}

// NodeEnv writes the node's node.env, a staging node in us-east-2 that takes
// backups, with extra lines appended.
func (f *Node) NodeEnv(extra string) {
	f.Write(NodeDir+"/node.env", "FILONE_NODE="+NodeName+"\nSTAGE=staging\nREGION_LABEL=us-east-2\nFILONE_TAKES_BACKUPS=true\n"+extra)
}

// BackupTarget stores a backup key and its target in the node's OpenBao.
func (f *Node) BackupTarget() {
	f.KV[node.BackupPath] = map[string]string{
		"access_key_id": "AKIDEXAMPLE", "secret_access_key": "EXAMPLESECRET/NOTAKEY+0=",
		"bucket": "backups-bucket", "key_prefix": "us-east-2/", "aws_region": "us-east-2",
	}
}

// Bao is the node's own OpenBao container.
func (f *Node) Bao() *Container { return f.Containers[node.BaoContainer] }

// Run runs a command's Main in-process with stdin, keeping its status and
// output.
func (f *Node) Run(main func(*sys.Host, []string), stdin string, args ...string) {
	f.T.Helper()
	f.Output.Reset()
	f.Out.Reset()
	f.Err.Reset()
	f.Stdin = strings.NewReader(stdin)
	f.Status = sys.Main(func() { main(f.Host, args) })
}

// Check is a check under the case's name, with the output when it fails.
func (f *Node) Check(ok bool, description string, args ...any) {
	f.T.Helper()
	f.Env.Check(ok, description, args...)
}

// Said reports whether the output contains s.
func (f *Node) Said(s string) bool { return strings.Contains(f.Output.String(), s) }

// Died reports whether the command died with message.
func (f *Node) Died(message string) bool {
	return f.Status == 1 && strings.Contains(f.Err.String(), "ERROR: "+message)
}

// Ran reports whether a command line starting with prefix ran.
func (f *Node) Ran(prefix string) bool { return f.Env.Run.RanPrefix(prefix) }

// RanBao reports whether `bao <args>` ran in container.
func (f *Node) RanBao(container, args string) bool {
	for _, l := range f.Env.Run.Lines() {
		if i := strings.Index(l, " "+container+" bao "); i >= 0 && strings.HasPrefix(l[i+len(container)+6:], args) {
			return true
		}
	}
	return false
}

// Index is the position of the first command line starting with prefix, or
// -1.
func (f *Node) Index(prefix string) int {
	for i, l := range f.Env.Run.Lines() {
		if strings.HasPrefix(l, prefix) {
			return i
		}
	}
	return -1
}

// ArgvHolds reports whether any command's argv held s.
func (f *Node) ArgvHolds(s string) bool {
	for _, c := range f.Env.Run.Calls() {
		for _, a := range c.Argv {
			if strings.Contains(a, s) {
				return true
			}
		}
	}
	return false
}

func (f *Node) container(name string) *Container {
	c := f.Containers[name]
	if c == nil {
		c = &Container{Tokens: map[string]bool{}}
		f.Containers[name] = c
	}
	return c
}

func (f *Node) answer(c sys.Cmd) sys.Result {
	argv := c.Argv
	switch argv[0] {
	case f.Self:
		name := argv[1]
		if fn := f.ChildRun[name]; fn != nil {
			fn()
		}
		return sys.Result{Code: f.Children[name]}
	case "docker":
		return f.docker(c, argv[1:])
	case "systemctl":
		return f.systemctl(argv[1:])
	case "curl":
		return f.curl(c)
	case "ls":
		return systest.OK("total 0\n")
	}
	return sys.Result{}
}

func (f *Node) systemctl(args []string) sys.Result {
	unit := args[len(args)-1]
	switch args[0] {
	case "is-enabled":
		if !f.Timers[unit] {
			return sys.Result{Code: 1}
		}
	case "enable":
		f.Timers[unit] = true
	case "disable":
		f.Timers[unit] = false
	}
	return sys.Result{}
}

func (f *Node) curl(c sys.Cmd) sys.Result {
	url := c.Argv[len(c.Argv)-1]
	var r Response
	switch {
	case systest.Contains(c.Argv, "--aws-sigv4"):
		r = f.S3
		file := ""
		for i, a := range c.Argv {
			if a == "--upload-file" {
				file = c.Argv[i+1]
			}
		}
		data, _ := f.Files.Read(file)
		f.Uploads = append(f.Uploads, url+" "+string(data))
		if data == nil {
			f.T.Errorf("curl uploads %s, which is not there", file)
		}
	case strings.HasSuffix(url, "/v1/sys/wrapping/unwrap"):
		r = f.Unwrap
	case strings.HasSuffix(url, "/v1/auth/token/renew-self"):
		r = f.Renew
	}
	if r.Code != 0 {
		return systest.Fail(r.Code, fmt.Sprintf("curl: (%d) failed\n", r.Code))
	}
	return systest.OK(r.Body + "\n" + r.Status)
}

func (f *Node) docker(c sys.Cmd, args []string) sys.Result {
	switch args[0] {
	case "exec":
		for i, a := range args {
			if a == "bao" && i > 0 {
				return f.bao(c, args[i-1], args[i+1:])
			}
		}
		return sys.Result{}
	case "inspect":
		name := args[len(args)-1]
		ct := f.Containers[name]
		if args[1] == "-f" {
			if ct == nil || !ct.Exists {
				return systest.Fail(1, "Error: No such object: "+name+"\n")
			}
			return systest.OK(fmt.Sprintf("%v\n", ct.Running))
		}
		if ct == nil || !ct.Exists {
			return systest.Fail(1, "Error: No such container: "+name+"\n")
		}
		return systest.OK("[]\n")
	case "ps":
		var names []string
		for name, ct := range f.Containers {
			if ct.Exists {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		return systest.OK(strings.Join(names, "\n") + "\n")
	case "stop":
		f.container(args[1]).Running = false
	case "restart":
	case "rm":
		delete(f.Containers, args[len(args)-1])
	case "run":
		name := ""
		for i, a := range args {
			if a == "--name" {
				name = args[i+1]
			}
		}
		f.Containers[name] = &Container{Exists: true, Running: true, Tokens: map[string]bool{}}
	case "compose":
		if systest.Contains(args, "--services") {
			return systest.OK(strings.Join(append(append([]string(nil), f.Piris...), "ingot"), "\n") + "\n")
		}
		if systest.Contains(args, "up") {
			ct := f.Bao()
			ct.Exists, ct.Running = true, true
		}
	}
	return sys.Result{}
}

func (f *Node) bao(c sys.Cmd, container string, args []string) sys.Result {
	ct := f.container(container)
	token := (systest.Call{Env: c.Env}).Getenv("BAO_TOKEN")
	if !systest.Contains(c.Argv, "BAO_TOKEN") {
		token = ""
	}
	line := strings.Join(args, " ")
	denied := systest.Fail(2, "Error: Code: 403. Errors:\n\n* permission denied\n")
	status := func() int {
		switch {
		case ct.Down || !ct.Running:
			return 1
		case !ct.Initialised || ct.Sealed:
			return 2
		}
		return 0
	}
	switch {
	case line == "status":
		return sys.Result{Code: status()}
	case line == "status -format=json":
		if ct.Down || !ct.Running {
			return systest.Fail(1, "Error checking seal status\n")
		}
		return sys.Result{Code: status(), Stdout: []byte(fmt.Sprintf("{\n  \"initialized\": %v,\n  \"sealed\": %v\n}\n", ct.Initialised, status() != 0))}
	case strings.HasPrefix(line, "operator init"):
		ct.Initialised = true
		ct.Tokens = map[string]bool{Throwaway: true}
		if strings.HasSuffix(line, "-format=json") {
			return systest.OK(`{"recovery_keys_b64":["cmVjb3Zlcnk="],"root_token":"` + Throwaway + `"}` + "\n")
		}
		return systest.OK("Recovery Key 1: cmVjb3Zlcnk=\n\nInitial Root Token: new-root-token\n")
	}
	if status() != 0 {
		return systest.Fail(2, "Error: Vault is sealed\n")
	}
	if !ct.Tokens[token] && !strings.HasPrefix(line, "operator generate-root") {
		return denied
	}
	switch {
	case strings.HasPrefix(line, "token lookup"):
		return systest.OK("Key Value\n")
	case strings.HasPrefix(line, "operator raft snapshot save "):
		name := strings.TrimPrefix(args[len(args)-1], "/openbao/logs/")
		f.WriteMode(node.BaoSocketDir+"/"+name, f.SnapshotData, 0o600)
		return sys.Result{}
	case strings.HasPrefix(line, "operator raft snapshot restore"):
		ct.Tokens = map[string]bool{}
		for k := range f.SnapshotTokens {
			ct.Tokens[k] = true
		}
		return sys.Result{}
	case strings.HasPrefix(line, "operator generate-root"):
		return f.generateRoot(c, args[2:])
	case strings.HasPrefix(line, "kv get"):
		return f.kvGet(container, args[2:])
	case strings.HasPrefix(line, "kv put"), strings.HasPrefix(line, "kv patch"):
		return f.kvWrite(args[1], args[2:], c.Stdin)
	case strings.HasPrefix(line, "secrets enable"):
		if f.Mounts[args[len(args)-1]] {
			return systest.Fail(2, "Error enabling: path is already in use\n")
		}
		f.Mounts[args[len(args)-1]] = true
	case strings.HasPrefix(line, "policy write"):
		f.Policies[args[2]] = true
	case strings.HasPrefix(line, "policy read"):
		if !f.Policies[args[2]] {
			return systest.Fail(2, "No policy named: "+args[2]+"\n")
		}
	case strings.HasPrefix(line, "policy delete"):
		delete(f.Policies, args[2])
	case strings.HasPrefix(line, "token create"):
		f.minted++
		tok := fmt.Sprintf("minted-token-%d", f.minted)
		ct.Tokens[tok] = true
		return systest.OK(tok)
	case strings.HasPrefix(line, "token revoke -self"):
		delete(ct.Tokens, token)
	case strings.HasPrefix(line, "read transit/keys/"):
		if !f.Transit[args[1]] {
			return systest.Fail(2, "No value found\n")
		}
	case strings.HasPrefix(line, "write transit/keys/"):
		f.Transit[args[1]] = true
	}
	return sys.Result{}
}

func (f *Node) kvGet(container string, args []string) sys.Result {
	kv := f.KV
	if container != node.BaoContainer {
		kv = f.SnapshotKV
	}
	path := args[len(args)-1]
	field := ""
	for _, a := range args {
		if v, ok := strings.CutPrefix(a, "-field="); ok {
			field = v
		}
	}
	fields, ok := kv[path]
	if !ok {
		return systest.Fail(2, "No value found at filone/data/"+path+"\n")
	}
	if field == "" {
		return systest.OK("== Data ==\n")
	}
	v, ok := fields[field]
	if !ok {
		return systest.Fail(1, "Field \""+field+"\" not present in secret\n")
	}
	return systest.OK(v)
}

func (f *Node) kvWrite(verb string, args []string, stdin []byte) sys.Result {
	path := args[1]
	fields := map[string]string{}
	if args[len(args)-1] == "-" {
		var m map[string]string
		if err := json.Unmarshal(stdin, &m); err != nil {
			return systest.Fail(1, "bad json\n")
		}
		fields = m
	} else {
		name, _, _ := strings.Cut(args[len(args)-1], "=")
		fields[name] = strings.TrimSuffix(string(stdin), "\n")
	}
	if verb == "patch" {
		if f.KV[path] == nil {
			return systest.Fail(2, "No value found at filone/data/"+path+"\n")
		}
	} else {
		f.KV[path] = map[string]string{}
	}
	for k, v := range fields {
		f.KV[path][k] = v
	}
	return sys.Result{}
}

func (f *Node) generateRoot(c sys.Cmd, args []string) sys.Result {
	switch {
	case args[0] == "-status":
		return systest.OK(fmt.Sprintf("{\n  \"started\": %v,\n  \"progress\": 0\n}\n", f.GenStarted))
	case args[0] == "-generate-otp":
		return systest.OK("otp-value\n")
	case args[0] == "-init":
		f.GenStarted = true
		return systest.OK("{\n  \"nonce\": \"nonce-value\",\n  \"started\": true\n}\n")
	case args[0] == "-cancel":
		f.GenStarted = false
		return sys.Result{}
	case strings.HasPrefix(args[0], "-nonce="):
		if string(c.Stdin) != f.RecoveryKey {
			return systest.Fail(2, "Error posting unseal key: invalid key\n")
		}
		f.GenStarted = false
		return systest.OK("{\n  \"complete\": true,\n  \"encoded_token\": \"encoded-root-token\"\n}\n")
	case args[0] == "-decode=-":
		if string(c.Stdin) != "encoded-root-token" {
			return systest.Fail(2, "Error decoding\n")
		}
		return systest.OK("new-root-token")
	}
	return sys.Result{}
}
