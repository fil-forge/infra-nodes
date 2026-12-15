package importca

// The port of scripts/host/tests/import-ca.test.sh. The fake runner stands in
// for its stubs: docker exec answers the bao CLI as a fresh PKI mount would,
// with a CA made here by crypto/x509, signs a CSR for the common name in the
// request, and openssl is answered from crypto/x509 too. Every bao call's
// arguments are kept, as the stub appended them to its calls file.
// scripts/ci/check-import-ca.sh runs the command against a real OpenBao.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha1"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/fakeopenssl"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

const nodeDir = "/opt/fil-one/nodes/test"

// The stub CA, as `openssl req -x509 -newkey ec ... -subj /CN=stub-ca
// -addext keyUsage=critical,keyCertSign,cRLSign -days 30` made it, and a box's
// CSR, made once for every case.
var (
	fixtureOnce sync.Once
	stubCAKey   *ecdsa.PrivateKey
	stubCA      *x509.Certificate
	stubCAPEM   string
	boxCSR      string
)

func fixtures(t *testing.T) {
	t.Helper()
	fixtureOnce.Do(func() {
		var err error
		stubCAKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			panic(err)
		}
		now := time.Now()
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "stub-ca"},
			NotBefore: now.Add(-time.Minute), NotAfter: now.Add(30 * 24 * time.Hour),
			KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
			BasicConstraintsValid: true, IsCA: true,
			SubjectKeyId: keyID(&stubCAKey.PublicKey),
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &stubCAKey.PublicKey, stubCAKey)
		if err != nil {
			panic(err)
		}
		stubCA, _ = x509.ParseCertificate(der)
		stubCAPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))

		boxKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "ignored"}}, boxKey)
		if err != nil {
			panic(err)
		}
		boxCSR = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csr}))
	})
}

func keyID(pub *ecdsa.PublicKey) []byte {
	der, _ := x509.MarshalPKIXPublicKey(pub)
	sum := sha1.Sum(der)
	return sum[:]
}

// signBox is the stub's sign/client: the CSR on stdin signed for a day under
// the stub CA, for the common name given, with the client extensions.
func signBox(csrPEM []byte, cn string) (string, error) {
	b, _ := pem.Decode(csrPEM)
	if b == nil {
		return "", os.ErrInvalid
	}
	csr, err := x509.ParseCertificateRequest(b.Bytes)
	if err != nil {
		return "", err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: cn},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true, IsCA: false,
		SubjectKeyId: keyID(csr.PublicKey.(*ecdsa.PublicKey)), AuthorityKeyId: stubCA.SubjectKeyId,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, stubCA, csr.PublicKey, stubCAKey)
	if err != nil {
		return "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), nil
}

type tc struct {
	*systest.Env
	mu sync.Mutex
	// generated is the CA existing, once root/generate has run.
	generated bool
	calls     []string
	status    int
}

// run runs the command with input on stdin, on a node whose allow-list holds
// capture-1 and capture-2.
func run(t *testing.T, caExists bool, input string, args ...string) *tc {
	t.Helper()
	fixtures(t)
	c := &tc{Env: systest.New(t), generated: caExists}
	c.Write(node.NodeConf, "FILONE_NODE=test\nFILONE_CHECKOUT=/opt/fil-one\n")
	c.Write(nodeDir+"/node.env", "FILONE_NODE=test\nFILONE_TAKES_BACKUPS=false\nIMPORT_SERVICE_ALLOWED_CLIENTS=capture-1,capture-2\n")
	c.Mkdir("/mnt/fil-one/control")
	c.Mkdir("/tmp")
	c.Write(node.BaoTokenFile, "host-token\n")
	ssl := &fakeopenssl.OpenSSL{}
	c.Run.OnFunc(ssl.Run, "openssl")
	c.Run.OnFunc(c.docker, "docker", "exec")
	c.Host.Stdin = strings.NewReader(input)
	c.status = sys.Main(func() { Main(c.Host, args) })
	return c
}

// docker answers `docker exec ... bao <args>`, as the stub's bao did.
func (c *tc) docker(cmd sys.Cmd) sys.Result {
	i := 0
	for i < len(cmd.Argv) && cmd.Argv[i] != "bao" {
		i++
	}
	args := cmd.Argv[i+1:]
	line := strings.Join(args, " ")
	if line == "status" {
		return sys.Result{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, line)
	switch {
	case strings.HasPrefix(line, "write -format=json import-pki/sign/client"):
		cn := ""
		for _, a := range args {
			if strings.HasPrefix(a, "common_name=") {
				cn = strings.TrimPrefix(a, "common_name=")
			}
		}
		cert, err := signBox(cmd.Stdin, cn)
		if err != nil {
			return systest.Fail(2, err.Error()+"\n")
		}
		b, _ := json.Marshal(map[string]any{"data": map[string]any{"certificate": cert}})
		return systest.OK(string(b) + "\n")
	case line == "read sys/mounts/import-pki":
		return sys.Result{Code: 2}
	case line == "read -field=certificate import-pki/cert/ca":
		if !c.generated {
			return sys.Result{Code: 2, Stdout: []byte("* no default issuer currently configured\n")}
		}
		return systest.OK(stubCAPEM)
	case strings.HasPrefix(line, "write import-pki/root/generate/internal"):
		c.generated = true
	case strings.HasPrefix(line, "token create"):
		return systest.OK(`{"auth": {"client_token": "issuer-secret", "accessor": "acc-new"}}` + "\n")
	case line == "list -format=json auth/token/accessors":
		return systest.OK(`["acc-old-1", "acc-new", "acc-other", "acc-old-2"]` + "\n")
	case line == "token lookup -accessor -format=json acc-other":
		return systest.OK(`{"data": {"policies": ["default"]}}` + "\n")
	case strings.HasPrefix(line, "token lookup -accessor -format=json acc-"):
		return systest.OK(`{"data": {"policies": ["default", "import-ca-issuer"]}}` + "\n")
	}
	return sys.Result{}
}

func (c *tc) noBaoCalls() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.calls) == 0
}

func (c *tc) called(pattern string) bool {
	re := regexp.MustCompile(pattern)
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, l := range c.calls {
		if re.MatchString(l) {
			return true
		}
	}
	return false
}

func (c *tc) said(pattern string) bool {
	return regexp.MustCompile(pattern).MatchString(c.Err.String())
}

// inAnyArgv reports whether s is in any command's arguments.
func (c *tc) inAnyArgv(s string) bool {
	for _, l := range c.Run.Lines() {
		if strings.Contains(l, s) {
			return true
		}
	}
	return false
}

// inAnyFile reports whether a file under the root holds a match.
func (c *tc) inAnyFile(re *regexp.Regexp) bool {
	found := false
	filepath.Walk(c.Root, func(p string, fi os.FileInfo, err error) error {
		if err == nil && fi.Mode().IsRegular() {
			if b, _ := os.ReadFile(p); re.Match(b) {
				found = true
			}
		}
		return nil
	})
	return found
}

func TestImportCA(t *testing.T) {
	t.Parallel()

	t.Run("sign, a name outside the allow-list", func(t *testing.T) {
		t.Parallel()
		c := run(t, false, "issuer-secret\n", "sign", "capture-9")
		c.Check(c.status != 0, "fails")
		c.Check(c.said("IMPORT_SERVICE_ALLOWED_CLIENTS"), "names the allow-list")
		c.Check(c.noBaoCalls(), "asks OpenBao nothing")
	})

	t.Run("sign, a name that only contains an allowed one", func(t *testing.T) {
		t.Parallel()
		c := run(t, false, "issuer-secret\n", "sign", "capture-")
		c.Check(c.status != 0, "fails")
	})

	t.Run("server, not an address", func(t *testing.T) {
		t.Parallel()
		c := run(t, false, "root-secret\n", "server", "--ip", "10.0.0.300")
		c.Check(c.status != 0, "fails")
		c.Check(c.noBaoCalls(), "asks OpenBao nothing")
	})

	t.Run("an unknown subcommand", func(t *testing.T) {
		t.Parallel()
		c := run(t, false, "", "rotate")
		c.Check(c.status == 2, "exits 2")
	})

	t.Run("init on a fresh mount", func(t *testing.T) {
		t.Parallel()
		c := run(t, false, "root-secret\n", "init")
		c.Check(c.status == 0, "succeeds")
		c.Check(c.called(`^write import-pki/root/generate/internal .*key_type=ec key_bits=256 ttl=17520h`), "generates the CA")
		c.Check(c.called(`^patch import-pki/issuer/default leaf_not_after_behavior=err$`), "refuses leaves that outlive the CA")
		c.Check(c.called(`^token create -policy=import-ca-issuer -orphan`), "mints an orphan issuer token")
		c.Check(c.called(`^token revoke -accessor acc-old-2$`), "revokes every earlier issuer token")
		c.Check(!c.called(`^token revoke -accessor acc-new$`), "keeps the new issuer token")
		c.Check(!c.called(`^token revoke -accessor acc-other$`), "keeps tokens under other policies")
		c.Check(c.Out.String() == "issuer-secret\n", "prints the issuer token alone on stdout")
		c.Check(!c.inAnyArgv("root-secret"), "keeps the root token out of every bao argv")
		c.Check(!c.inAnyFile(regexp.MustCompile(`root-secret|issuer-secret`)), "writes neither token to a file")
		c.Check(c.said(`subject=CN=stub-ca`), "prints the CA's subject")
		c.Check(!c.said(`root-secret|issuer-secret`), "prints no token on stderr")
	})

	t.Run("sign, token and CSR piped", func(t *testing.T) {
		t.Parallel()
		fixtures(t)
		c := run(t, true, "issuer-secret\n"+strings.TrimSuffix(boxCSR, "\n")+"\n", "sign", "capture-1")
		c.Check(c.status == 0, "succeeds")
		c.Check(c.called(`^write -format=json import-pki/sign/client common_name=capture-1 ttl=4320h csr=-$`), "signs for the name given")
		names := false
		if b, _ := pem.Decode(c.Out.Bytes()); b != nil {
			if cert, err := x509.ParseCertificate(b.Bytes); err == nil {
				names = cert.Subject.CommonName == "capture-1"
			}
		}
		c.Check(names, "prints the certificate for that name")
	})

	t.Run("sign, a comma in the name", func(t *testing.T) {
		t.Parallel()
		c := run(t, false, "issuer-secret\n", "sign", "capture-1,capture-2")
		c.Check(c.status != 0, "fails")
		c.Check(c.said(`capture-\[A-Za-z0-9-\]`), "names the pattern")
		c.Check(c.noBaoCalls(), "asks OpenBao nothing")
	})
}
