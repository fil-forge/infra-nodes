package reportimportcerts

// The port of scripts/host/tests/report-import-certs.test.sh. The fake runner
// stands in for its stubs: docker answers `compose config` with the services
// the case lists, and `bao list` and `bao read` from the case's certificate
// records, as OpenBao 2.6 does with -format=json, and openssl is answered from
// Go's crypto/x509. The certificates are the real ones the bash test pasted,
// made with fixed dates, so each expected value is a known Unix time.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/fakeopenssl"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/node"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

// EC P-256, made with `openssl x509 -not_before ... -not_after ...`. The CN
// and validity of each, and notAfter as Unix time:
//
//	newca      import-ca-2026   2026-12-01 to 2028-12-01   1859241600
//	oldca      import-ca        2025-11-01 to 2027-06-01   1811808000
//	server     import-service   2026-12-01 to 2027-05-31   1811721600
//	c1old      capture-1        2026-06-01 to 2026-12-01   1796083200
//	c1new      capture-1        2026-12-05 to 2027-06-03   1811980800
//	c2         capture-2        2026-12-02 to 2027-05-31T12:00   1811764800
//	c2revoked  capture-2        2026-12-10 to 2027-06-08   (revoked in the store)
//	c9         capture-9        2026-12-02 to 2027-01-01   (not allow-listed)
var pems = map[string]string{
	"newca": `-----BEGIN CERTIFICATE-----
MIIBQzCB6aADAgECAgIBhDAKBggqhkjOPQQDAjAZMRcwFQYDVQQDDA5pbXBvcnQt
Y2EtMjAyNjAeFw0yNjEyMDEwMDAwMDBaFw0yODEyMDEwMDAwMDBaMBkxFzAVBgNV
BAMMDmltcG9ydC1jYS0yMDI2MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEBQek
EoUmqIL1fKm0LbgDV6SBrWApV6vWld+BaU4hPjO5ovn7qX71wHf8FYR/lPqkUq2U
Yq+lHoZKfFni1bNXaqMhMB8wHQYDVR0OBBYEFPepdNmGWapa5xB0XvlZyK7o0uNd
MAoGCCqGSM49BAMCA0kAMEYCIQDV7xfJjjlzeR+qfdEFyVUhf7qkyxvkcXXvsXNT
BMAG1QIhALvCf9kv3B/ToGEH+EKFcYXuK/nfEQ7LMtVpDm/VIFUR
-----END CERTIFICATE-----
`,
	"oldca": `-----BEGIN CERTIFICATE-----
MIIBOjCB4KADAgECAgMCEWEwCgYIKoZIzj0EAwIwFDESMBAGA1UEAwwJaW1wb3J0
LWNhMB4XDTI1MTEwMTAwMDAwMFoXDTI3MDYwMTAwMDAwMFowFDESMBAGA1UEAwwJ
aW1wb3J0LWNhMFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEjgmBu8016PoQ6NGV
oyfWymKHub09i8Nc/gBzEWF6ugBshyQIxnRfBtW3aAgnrAagL/YjbRcuaGITO+P5
YS10HKMhMB8wHQYDVR0OBBYEFDOArWImtxLCa6Fbs8yEU6Jq3q9nMAoGCCqGSM49
BAMCA0kAMEYCIQDRD+KYSX/thxTdH716Fryb4fN/zFvOqWEcz1zLea6+kAIhAPG7
ScQmT6EEBLiN1DY4Z9Y2DQXScp2m3S789fcCY0s7
-----END CERTIFICATE-----
`,
	"server": `-----BEGIN CERTIFICATE-----
MIIBYzCCAQqgAwIBAgICOZMwCgYIKoZIzj0EAwIwGTEXMBUGA1UEAwwOaW1wb3J0
LWNhLTIwMjYwHhcNMjYxMjAxMDAwMDAwWhcNMjcwNTMxMDAwMDAwWjAZMRcwFQYD
VQQDDA5pbXBvcnQtc2VydmljZTBZMBMGByqGSM49AgEGCCqGSM49AwEHA0IABC8a
GNfbXmNlx7DnW7Ib7AOuE+KjwURn9kJsDpfXbhRcbcyTkUzAPk4KCUgNnpBtTQ++
lYRfQ11GebqVZUdgkfejQjBAMB0GA1UdDgQWBBST26yR+8Sh3O4iNfikOEfIo6ZK
pzAfBgNVHSMEGDAWgBT3qXTZhlmqWucQdF75Wciu6NLjXTAKBggqhkjOPQQDAgNH
ADBEAiAOyakGfBZj1xGrTuWaVAhvnKiQbdCreduZV4CXE8vyIgIgYCESOVUU0Dlk
ztgSg1SfUO5QA+nHe6cxiKinVVHZflU=
-----END CERTIFICATE-----
`,
	"c1old": `-----BEGIN CERTIFICATE-----
MIIBYDCCAQagAwIBAgIDAWUmMAoGCCqGSM49BAMCMBkxFzAVBgNVBAMMDmltcG9y
dC1jYS0yMDI2MB4XDTI2MDYwMTAwMDAwMFoXDTI2MTIwMTAwMDAwMFowFDESMBAG
A1UEAwwJY2FwdHVyZS0xMFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEYBInb6oT
ZIs+36GyThdGfBeVniUXme0ajtuX6MwyfjVZlErXlDxiocURmPWsOaZAMyQLs+U/
8YGUaZkF1kM446NCMEAwHQYDVR0OBBYEFFclh5Br1IUGUuk2jpBpwwfrCuLIMB8G
A1UdIwQYMBaAFPepdNmGWapa5xB0XvlZyK7o0uNdMAoGCCqGSM49BAMCA0gAMEUC
IBuYFH7sAXAS5l2ROIZYnZMegUjzfwvo8IOdmfcG7D9oAiEA9EBddWfoxMWUpock
c45xzAksIJNcR/+o5OLDO72wa/A=
-----END CERTIFICATE-----
`,
	"c1new": `-----BEGIN CERTIFICATE-----
MIIBYTCCAQagAwIBAgIDAVeYMAoGCCqGSM49BAMCMBkxFzAVBgNVBAMMDmltcG9y
dC1jYS0yMDI2MB4XDTI2MTIwNTAwMDAwMFoXDTI3MDYwMzAwMDAwMFowFDESMBAG
A1UEAwwJY2FwdHVyZS0xMFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEigmAV0KX
CkbSin4tvMqwE4cc16/fNwSc+8lixMtmRJNXe+E7xH9aekeU5j77D+zPe3hKE83i
agW6VbBXiVBk9KNCMEAwHQYDVR0OBBYEFNRV+gpTxn6gMBTnTwppSorqUa23MB8G
A1UdIwQYMBaAFPepdNmGWapa5xB0XvlZyK7o0uNdMAoGCCqGSM49BAMCA0kAMEYC
IQDb6bHxjmh1atVbVDoCJe/Yt9XhJS/lGyFm7kZqhPtPswIhAOJdjGXOluAU8i8R
hqjZfghLfqgtifxTyslMNbUFFdfK
-----END CERTIFICATE-----
`,
	"c2": `-----BEGIN CERTIFICATE-----
MIIBXzCCAQWgAwIBAgICMAIwCgYIKoZIzj0EAwIwGTEXMBUGA1UEAwwOaW1wb3J0
LWNhLTIwMjYwHhcNMjYxMjAyMDAwMDAwWhcNMjcwNTMxMTIwMDAwWjAUMRIwEAYD
VQQDDAljYXB0dXJlLTIwWTATBgcqhkjOPQIBBggqhkjOPQMBBwNCAASl+0/NgiBy
KJf822juyUwbNXSNEx8oFvUiCcAZW1NDisFLt0Ee5ixxOkmHZl4wEXSIdV5iPg9l
kk3SkIel2atfo0IwQDAdBgNVHQ4EFgQUTJQvHOA+nOCIW5nxmpsn6DFo4Y0wHwYD
VR0jBBgwFoAU96l02YZZqlrnEHRe+VnIrujS410wCgYIKoZIzj0EAwIDSAAwRQIh
AIMtU1sUTjx3M+mduQFWXt1LYrY37MW8/FzHvkvglK8gAiBlFT/FmMJ7rKnz60cc
VzJibqyocnArjL25ZRXuoiglgQ==
-----END CERTIFICATE-----
`,
	"c2revoked": `-----BEGIN CERTIFICATE-----
MIIBXzCCAQWgAwIBAgICRJkwCgYIKoZIzj0EAwIwGTEXMBUGA1UEAwwOaW1wb3J0
LWNhLTIwMjYwHhcNMjYxMjEwMDAwMDAwWhcNMjcwNjA4MDAwMDAwWjAUMRIwEAYD
VQQDDAljYXB0dXJlLTIwWTATBgcqhkjOPQIBBggqhkjOPQMBBwNCAAQCn4kte3tE
UoW1lvAtCab0aOJiW+8R39NHTV1Kwa6U96S9MxCsxI3dRdUDRQJdTP+t88mIZrqV
a68zHuD/eT45o0IwQDAdBgNVHQ4EFgQUazNrzGRueAG97yuBtLSAwThUacYwHwYD
VR0jBBgwFoAU96l02YZZqlrnEHRe+VnIrujS410wCgYIKoZIzj0EAwIDSAAwRQIh
AMJ8FkEvEMTQDL4k0+B8xpEcUqCtNXxRY/SaJPsm4xKiAiBQUJr3p9ZtBTk8D0Ua
eU1er3jQJulr6Qa/8NAmtfz/OQ==
-----END CERTIFICATE-----
`,
	"c9": `-----BEGIN CERTIFICATE-----
MIIBYDCCAQagAwIBAgIDAjUTMAoGCCqGSM49BAMCMBkxFzAVBgNVBAMMDmltcG9y
dC1jYS0yMDI2MB4XDTI2MTIwMjAwMDAwMFoXDTI3MDEwMTAwMDAwMFowFDESMBAG
A1UEAwwJY2FwdHVyZS05MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEoVBgzt4r
QfhHebahWae1ddLs1nY34A+zq5hQpfLFBRvwdC7T0FtluJr2U7+olUViS/rtbXXc
rV7/52wg6s3zAKNCMEAwHQYDVR0OBBYEFOA2Npno4Ez45HJhohvjRyf9Eg2HMB8G
A1UdIwQYMBaAFPepdNmGWapa5xB0XvlZyK7o0uNdMAoGCCqGSM49BAMCA0gAMEUC
IFy5UYlV4i2OyUkOvt5/C4wh6RjGZLFGDQSvLpqlU52LAiEAyCT/DIloCKzfOX6Q
Uye7yGx8T4ZoKFrhHtINxzWK7T0=
-----END CERTIFICATE-----
`,
}

const (
	nodeName = "testnode"
	checkout = "/opt/fil-one"
	control  = "/mnt/data/fil-one/control"
	metrics  = control + "/state/metrics"
	prom     = metrics + "/import_certs.prom"
	secrets  = "/run/fil-one/secrets/import-service"
)

// rc is one case: a node with its control volume mounted, the import service
// in its apps, a host token, and an empty PKI store.
type rc struct {
	*systest.Env
	mu sync.Mutex
	// services is what `compose config --services` lists.
	services string
	// pki is the store: a serial's record, as `bao read -format=json
	// import-pki/cert/<serial>` prints it.
	pki map[string]string
	// baoDown fails every exec as Docker does when the container is gone,
	// noMount stands for a node with no import-pki engine, list403 for a host
	// token whose policy does not cover it, and unmounted puts the control
	// volume on the root's device.
	baoDown, noMount, list403, unmounted bool
	// baoCalls is each bao call's arguments, after "bao".
	baoCalls []string
	status   int
}

func newCase(t *testing.T) *rc {
	t.Helper()
	c := &rc{Env: systest.New(t), services: "ingot\nimport-service\n", pki: map[string]string{}}
	c.Write(checkout+"/nodes/"+nodeName+"/node.env", "FILONE_NODE="+nodeName+"\nSTAGE=test\nREGION_LABEL=test-1\nFILONE_CONTROL_DIR="+control+"\nIMPORT_SERVICE_ALLOWED_CLIENTS=capture-1,capture-2\n")
	c.Write(node.NodeConf, "FILONE_NODE="+nodeName+"\nFILONE_CHECKOUT="+checkout+"\nFILONE_GIT_REF=main\n")
	c.Write(node.BaoTokenFile, "host-token\n")
	c.Mkdir(control)
	c.Mkdir(secrets)
	device := c.Files.DeviceOf
	c.Files.DeviceOf = func(p string) (uint64, error) {
		c.mu.Lock()
		unmounted := c.unmounted
		c.mu.Unlock()
		if unmounted {
			return 1, nil
		}
		return device(p)
	}
	ssl := &fakeopenssl.OpenSSL{}
	c.Run.OnFunc(ssl.Run, "openssl")
	c.Run.OnFunc(c.docker, "docker")
	return c
}

func (c *rc) docker(cmd sys.Cmd) sys.Result {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch cmd.Argv[1] {
	case "compose":
		return systest.OK(c.services)
	case "exec":
	default:
		return systest.Fail(2, "unexpected docker "+strings.Join(cmd.Argv[1:], " ")+"\n")
	}
	if c.baoDown {
		return systest.Fail(1, "Error response from daemon: container is not running\n")
	}
	i := 0
	for i < len(cmd.Argv) && cmd.Argv[i] != "bao" {
		i++
	}
	args := cmd.Argv[i+1:]
	c.baoCalls = append(c.baoCalls, strings.Join(args, " "))
	path := args[len(args)-1]
	switch {
	case args[0] == "list" && path == "import-pki/certs":
		if c.list403 {
			return systest.Fail(2, "Error listing import-pki/certs: Error making API request.\n\nURL: GET http://127.0.0.1:8200/v1/import-pki/certs?list=true\nCode: 403. Errors:\n\n* permission denied\n")
		}
		if c.noMount || len(c.pki) == 0 {
			return sys.Result{Code: 2, Stdout: []byte("{}\n")}
		}
		var serials []string
		for s := range c.pki {
			serials = append(serials, s)
		}
		sort.Strings(serials)
		b, _ := json.MarshalIndent(serials, "", "  ")
		return systest.OK(string(b) + "\n")
	case args[0] == "read" && path == "import-pki/cert/ca":
		if c.noMount {
			if c.list403 {
				return systest.Fail(2, "Error reading import-pki/cert/ca: Error making API request.\n\nURL: GET http://127.0.0.1:8200/v1/import-pki/cert/ca\nCode: 403. Errors:\n\n* permission denied\n")
			}
			return systest.Fail(2, "No value found at import-pki/cert/ca\n")
		}
		return systest.OK(`{"data": {"certificate": "", "revocation_time": 0}}` + "\n")
	case args[0] == "read" && strings.HasPrefix(path, "import-pki/cert/"):
		record, ok := c.pki[strings.TrimPrefix(path, "import-pki/cert/")]
		if !ok {
			return systest.Fail(2, "No value found at "+path+"\n")
		}
		return systest.OK(record)
	}
	return systest.Fail(2, "unexpected bao "+strings.Join(args, " ")+"\n")
}

// storeCert puts a certificate in the PKI store under a serial, revoked at
// the given time when it is not 0.
func (c *rc) storeCert(serial, pem string, revoked int64) {
	b, _ := json.MarshalIndent(map[string]any{"data": map[string]any{
		"certificate": pems[pem], "revocation_time": revoked, "revocation_time_rfc3339": ""}}, "", "  ")
	c.mu.Lock()
	c.pki[serial] = string(b) + "\n"
	c.mu.Unlock()
}

func (c *rc) renderCA(names ...string) {
	var b strings.Builder
	for _, n := range names {
		b.WriteString(pems[n])
	}
	c.Write(secrets+"/client-ca.pem", b.String())
}

func (c *rc) renderServer(name string) { c.Write(secrets+"/server.pem", pems[name]) }

// fullStore is the store of a node whose engine has signed its CA, the
// server certificate and a few clients, one of them twice and one revoked.
func (c *rc) fullStore() {
	c.storeCert("01", "newca", 0)
	c.storeCert("02", "server", 0)
	c.storeCert("03", "c1old", 0)
	c.storeCert("04", "c1new", 0)
	c.storeCert("05", "c2", 0)
	c.storeCert("06", "c2revoked", 1765400000)
	c.storeCert("07", "c9", 0)
}

func (c *rc) run(args ...string) {
	c.Output.Reset()
	c.status = sys.Main(func() { Main(c.Host, args) })
}

func (c *rc) succeeded() bool { return c.status == 0 }
func (c *rc) failed() bool    { return c.status != 0 }
func (c *rc) said(s string) bool {
	return strings.Contains(c.Output.String(), s)
}
func (c *rc) promLines() []string { return sys.Lines(c.Read(prom)) }
func (c *rc) hasLine(line string) bool {
	if !c.Exists(prom) {
		return false
	}
	for _, l := range c.promLines() {
		if l == line {
			return true
		}
	}
	return false
}
func (c *rc) lacks(s string) bool { return c.Exists(prom) && !strings.Contains(c.Read(prom), s) }
func (c *rc) samples(k int) bool {
	n := 0
	for _, l := range c.promLines() {
		if !strings.HasPrefix(l, "#") {
			n++
		}
	}
	return n == k
}
func (c *rc) baoCalled(line string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, l := range c.baoCalls {
		if l == line {
			return true
		}
	}
	return false
}
func (c *rc) noBaoCalls() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.baoCalls) == 0
}
func (c *rc) noTempFiles() bool {
	matches, _ := filepath.Glob(c.Files.Path(metrics) + "/.*")
	for _, m := range matches {
		if fi, err := os.Stat(m); err == nil && fi.Mode().IsRegular() {
			return false
		}
	}
	return true
}

var sampleLine = regexp.MustCompile(`^import_tls_not_after_timestamp\{cert="(ca|server|client)",name="[^"]*"\} [0-9]+$`)

// wellFormed: the family has exactly one HELP and one TYPE line, which is
// what the textfile collector needs to parse the file, and every sample is a
// gauge with labels.
func (c *rc) wellFormed() bool {
	if !c.Exists(prom) {
		return false
	}
	help, typ := 0, 0
	for _, l := range c.promLines() {
		switch {
		case strings.HasPrefix(l, "# HELP import_tls_not_after_timestamp "):
			help++
		case l == "# TYPE import_tls_not_after_timestamp gauge":
			typ++
		case strings.HasPrefix(l, "#"):
		case !sampleLine.MatchString(l):
			return false
		}
	}
	return help == 1 && typ == 1
}

// check is Check with the report under the output, as the bash test showed
// them under a failing case.
func (c *rc) check(ok bool, description string) {
	c.T.Helper()
	if !ok {
		c.T.Errorf("%s\noutput:\n%s\nreport:\n%s", description, c.Output.String(), c.Read(prom))
	}
}

func TestReportImportCerts(t *testing.T) {
	t.Parallel()

	t.Run("both CAs trusted, every client signed", func(t *testing.T) {
		t.Parallel()
		c := newCase(t)
		c.renderCA("newca", "oldca")
		c.renderServer("server")
		c.fullStore()
		c.run()
		c.check(c.succeeded(), "succeeds")
		c.check(c.Mode(prom) == 0o644, "writes import_certs.prom readable by Alloy")
		c.check(c.wellFormed(), "the file parses as one family")
		c.check(c.hasLine(`import_tls_not_after_timestamp{cert="ca",name="import-ca-2026"} 1859241600`), "reports the new CA")
		c.check(c.hasLine(`import_tls_not_after_timestamp{cert="ca",name="import-ca"} 1811808000`), "reports the old CA alongside it")
		c.check(c.hasLine(`import_tls_not_after_timestamp{cert="server",name="import-service"} 1811721600`), "reports the server certificate")
		c.check(c.hasLine(`import_tls_not_after_timestamp{cert="client",name="capture-1"} 1811980800`), "reports a client's newest certificate")
		c.check(c.hasLine(`import_tls_not_after_timestamp{cert="client",name="capture-2"} 1811764800`), "skips a revoked certificate")
		c.check(c.lacks("capture-9"), "leaves out a name the service does not allow")
		c.check(c.lacks(`cert="client",name="import`), "leaves out the store's CA and server certificates as clients")
		c.check(c.samples(5), "reports nothing else")
		c.check(c.baoCalled("list -format=json import-pki/certs"), "lists the certificates in the store")
		c.check(c.baoCalled("read -format=json import-pki/cert/04"), "reads each certificate")
		c.check(c.noTempFiles(), "leaves no temporary file behind")
	})

	t.Run("two certificates with one name in the bundle", func(t *testing.T) {
		t.Parallel()
		c := newCase(t)
		c.renderCA("c1old", "c1new")
		c.renderServer("server")
		c.run()
		c.check(c.succeeded(), "succeeds")
		c.check(c.hasLine(`import_tls_not_after_timestamp{cert="ca",name="capture-1"} 1796083200`), "reports the earlier expiry")
		c.check(c.samples(2), "and only that")
	})

	// A hand run over SSH brings the caller's locale. The Go port reads the
	// dates without one; the case stays to show it.
	t.Run("a German locale", func(t *testing.T) {
		t.Parallel()
		c := newCase(t)
		c.renderCA("newca")
		c.renderServer("server")
		c.fullStore()
		c.Env.Env.Set("LC_ALL", "de_DE.UTF-8")
		c.run()
		c.check(c.succeeded(), "succeeds")
		c.check(c.hasLine(`import_tls_not_after_timestamp{cert="server",name="import-service"} 1811721600`), "reads the dates all the same")
	})

	t.Run("host policy covers the engine, which is not mounted yet", func(t *testing.T) {
		t.Parallel()
		c := newCase(t)
		c.renderCA("oldca")
		c.renderServer("server")
		c.noMount = true
		c.run()
		c.check(c.succeeded(), "succeeds")
		c.check(c.said("holds no certificates, or is not mounted yet; the client series are left out"), "says the client series are left out")
		c.check(c.hasLine(`import_tls_not_after_timestamp{cert="ca",name="import-ca"} 1811808000`), "still reports the CA")
		c.check(c.hasLine(`import_tls_not_after_timestamp{cert="server",name="import-service"} 1811721600`), "still reports the server")
		c.check(c.lacks(`cert="client"`), "reports no client")
		c.check(c.wellFormed(), "the file parses as one family")
	})

	t.Run("neither the engine nor the host policy for it yet", func(t *testing.T) {
		t.Parallel()
		c := newCase(t)
		c.renderCA("oldca")
		c.renderServer("server")
		c.noMount, c.list403 = true, true
		c.run()
		c.check(c.succeeded(), "succeeds")
		c.check(c.said("no import-pki engine yet; the client series are left out"), "says the client series are left out")
		c.check(c.baoCalled("read -format=json import-pki/cert/ca"), "asks for the engine's CA to tell")
		c.check(c.lacks(`cert="client"`), "reports no client")
		c.check(c.hasLine(`import_tls_not_after_timestamp{cert="server",name="import-service"} 1811721600`), "still reports the server")
	})

	t.Run("engine mounted, host token may not list it", func(t *testing.T) {
		t.Parallel()
		c := newCase(t)
		c.renderCA("newca")
		c.renderServer("server")
		c.fullStore()
		c.run()
		previous := c.Read(prom)
		c.list403 = true
		c.run()
		c.check(c.failed(), "exits non-zero")
		c.check(c.said("mounted but the host token may not list its certificates"), "says the host token could not list it")
		c.check(c.said("Code: 403"), "passes on OpenBao's answer")
		c.check(previous != "" && c.Read(prom) == previous, "leaves the last report in place")
		c.check(c.noTempFiles(), "leaves no temporary file behind")
	})

	t.Run("OpenBao unreachable", func(t *testing.T) {
		t.Parallel()
		c := newCase(t)
		c.renderCA("newca")
		c.renderServer("server")
		c.fullStore()
		c.run()
		previous := c.Read(prom)
		c.baoDown = true
		c.run()
		c.check(c.failed(), "exits non-zero")
		c.check(c.said("could not list the certificates in OpenBao's import-pki"), "says it could not list the store")
		c.check(c.said("container is not running"), "passes on Docker's answer")
		c.check(previous != "" && c.Read(prom) == previous, "leaves the last report in place")
		c.check(c.noTempFiles(), "leaves no temporary file behind")
	})

	t.Run("secrets not rendered yet", func(t *testing.T) {
		t.Parallel()
		c := newCase(t)
		c.fullStore()
		c.run()
		c.check(c.succeeded(), "succeeds")
		c.check(c.said("client-ca.pem; the CA series are left out"), "says the CA bundle is missing")
		c.check(c.said("server.pem; the server series is left out"), "says the server certificate is missing")
		c.check(c.hasLine(`import_tls_not_after_timestamp{cert="client",name="capture-1"} 1811980800`), "still reports the clients")
		c.check(c.samples(2), "reports no CA or server")
	})

	t.Run("node without the import service", func(t *testing.T) {
		t.Parallel()
		c := newCase(t)
		c.renderCA("newca")
		c.renderServer("server")
		c.fullStore()
		c.run()
		c.services = "ingot\npiri-0\n"
		c.baoCalls = nil
		c.run()
		c.check(c.succeeded(), "succeeds")
		c.check(!c.Exists(prom), "removes the report an earlier run wrote")
		c.check(c.noBaoCalls(), "never asks OpenBao")
	})

	t.Run("no host token", func(t *testing.T) {
		t.Parallel()
		c := newCase(t)
		c.renderCA("newca")
		c.renderServer("server")
		c.fullStore()
		os.Remove(c.Files.Path(node.BaoTokenFile))
		c.run()
		c.check(c.failed(), "exits non-zero")
		c.check(c.said("no OpenBao token"), "says there is no token")
		c.check(!c.Exists(prom), "writes nothing")
	})

	t.Run("control volume not mounted", func(t *testing.T) {
		t.Parallel()
		c := newCase(t)
		c.renderServer("server")
		c.unmounted = true
		c.run()
		c.check(c.failed(), "exits non-zero")
		c.check(c.said("control volume is not mounted"), "says the control volume is not mounted")
		c.check(!c.Exists(prom), "writes nothing")
	})

	t.Run("help and unknown options", func(t *testing.T) {
		t.Parallel()
		c := newCase(t)
		c.run("--help")
		c.check(c.succeeded(), "help succeeds")
		c.check(c.said("Usage:"), "help prints the header")
		c.run("--bogus")
		c.check(c.failed(), "an unknown option fails")
		c.check(c.said("unknown option: --bogus"), "and names it")
	})
}
