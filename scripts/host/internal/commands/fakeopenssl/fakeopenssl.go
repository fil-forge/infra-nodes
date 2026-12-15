// Package fakeopenssl answers, for tests, the openssl command lines that
// import-ca and report-import-certs run, from Go's crypto/x509, so their tests
// need no openssl and no real process. It prints what OpenSSL 3.2 and later
// print: a subject as "subject=CN=stub-ca", without the spaces 3.0 put round
// the equals sign.
//
// It knows the forms those commands use and no others:
//
//	openssl x509 [-in <file>] -noout <-subject|-issuer|-startdate|-enddate|
//	             -nameopt <RFC2253|multiline>|-checkend <seconds>|-ext <name>|
//	             -checkip <address>|-fingerprint|-sha256>...
//	openssl verify [-x509_strict] [-purpose <sslserver|sslclient>] -CAfile <file> <file>
//	openssl req -noout -verify
package fakeopenssl

import (
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// OpenSSL is the fake. Now is the time -checkend and verify use; the zero
// time means the wall clock.
type OpenSSL struct {
	Now time.Time
}

func (o *OpenSSL) now() time.Time {
	if o.Now.IsZero() {
		return time.Now()
	}
	return o.Now
}

// Run answers one openssl command line, for a systest Runner's OnFunc.
func (o *OpenSSL) Run(c sys.Cmd) sys.Result {
	if len(c.Argv) < 2 {
		return fail(1, "openssl: no command\n")
	}
	switch c.Argv[1] {
	case "x509":
		return o.x509(c)
	case "verify":
		return o.verify(c)
	case "req":
		return o.req(c)
	}
	return fail(1, "fakeopenssl: unknown command "+c.Argv[1]+"\n")
}

func fail(code int, stderr string) sys.Result {
	return sys.Result{Code: code, Stderr: []byte(stderr)}
}

// firstCert is the first certificate in PEM data, as openssl x509 reads one.
func firstCert(data []byte) (*x509.Certificate, bool) {
	for {
		var b *pem.Block
		b, data = pem.Decode(data)
		if b == nil {
			return nil, false
		}
		if b.Type == "CERTIFICATE" {
			c, err := x509.ParseCertificate(b.Bytes)
			return c, err == nil
		}
	}
}

func allCerts(data []byte) []*x509.Certificate {
	var out []*x509.Certificate
	for {
		var b *pem.Block
		b, data = pem.Decode(data)
		if b == nil {
			return out
		}
		if b.Type == "CERTIFICATE" {
			if c, err := x509.ParseCertificate(b.Bytes); err == nil {
				out = append(out, c)
			}
		}
	}
}

// Date is a time as openssl prints it: "Jun  3 00:00:00 2027 GMT".
func Date(t time.Time) string { return t.UTC().Format("Jan _2 15:04:05 2006 GMT") }

var attrNames = map[string]string{
	"2.5.4.3": "CN", "2.5.4.6": "C", "2.5.4.7": "L", "2.5.4.8": "ST", "2.5.4.10": "O", "2.5.4.11": "OU",
}

var longNames = map[string]string{
	"CN": "commonName", "C": "countryName", "L": "localityName", "ST": "stateOrProvinceName",
	"O": "organizationName", "OU": "organizationalUnitName",
}

func rdns(name pkix.Name) [][2]string {
	var out [][2]string
	for _, rdn := range name.ToRDNSequence() {
		for _, atv := range rdn {
			short := attrNames[atv.Type.String()]
			if short == "" {
				short = atv.Type.String()
			}
			out = append(out, [2]string{short, fmt.Sprint(atv.Value)})
		}
	}
	return out
}

// formatName prints a name as -nameopt asks: OpenSSL 3.2's default
// ("C=US, CN=x"), RFC2253 (reversed, "CN=x,C=US") or multiline.
func formatName(label string, name pkix.Name, nameopt string) string {
	parts := rdns(name)
	switch strings.ToLower(nameopt) {
	case "rfc2253":
		var s []string
		for i := len(parts) - 1; i >= 0; i-- {
			s = append(s, parts[i][0]+"="+parts[i][1])
		}
		return label + "=" + strings.Join(s, ",") + "\n"
	case "multiline":
		var b strings.Builder
		b.WriteString(label + "=\n")
		for _, p := range parts {
			long := longNames[p[0]]
			if long == "" {
				long = p[0]
			}
			fmt.Fprintf(&b, "    %-26s= %s\n", long, p[1])
		}
		return b.String()
	}
	var s []string
	for _, p := range parts {
		s = append(s, p[0]+"="+p[1])
	}
	return label + "=" + strings.Join(s, ", ") + "\n"
}

func (o *OpenSSL) x509(c sys.Cmd) sys.Result {
	args := c.Argv[2:]
	data := c.Stdin
	source := "<stdin>"
	nameopt := ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-in":
			source = args[i+1]
			b, err := os.ReadFile(source)
			if err != nil {
				return fail(1, "Could not open file or uri for loading certificate from "+source+"\n")
			}
			data = b
			i++
		case "-nameopt":
			nameopt = args[i+1]
			i++
		}
	}
	cert, ok := firstCert(data)
	if !ok {
		return fail(1, "Could not read certificate from "+source+"\nUnable to load certificate\n")
	}
	var out strings.Builder
	code := 0
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-in", "-nameopt":
			i++
		case "-noout", "-sha256":
		case "-subject":
			out.WriteString(formatName("subject", cert.Subject, nameopt))
		case "-issuer":
			out.WriteString(formatName("issuer", cert.Issuer, nameopt))
		case "-startdate":
			out.WriteString("notBefore=" + Date(cert.NotBefore) + "\n")
		case "-enddate":
			out.WriteString("notAfter=" + Date(cert.NotAfter) + "\n")
		case "-fingerprint":
			sum := sha256.Sum256(cert.Raw)
			hexes := make([]string, len(sum))
			for k, b := range sum {
				hexes[k] = fmt.Sprintf("%02X", b)
			}
			out.WriteString("sha256 Fingerprint=" + strings.Join(hexes, ":") + "\n")
		case "-checkend":
			seconds, _ := strconv.ParseInt(args[i+1], 10, 64)
			i++
			if cert.NotAfter.Before(o.now().Add(time.Duration(seconds) * time.Second)) {
				out.WriteString("Certificate will expire\n")
				code = 1
			} else {
				out.WriteString("Certificate will not expire\n")
			}
		case "-ext":
			out.WriteString(ext(cert, args[i+1]))
			i++
		case "-checkip":
			ip := args[i+1]
			i++
			match := false
			for _, a := range cert.IPAddresses {
				if a.Equal(net.ParseIP(ip)) {
					match = true
				}
			}
			if match {
				out.WriteString("IP " + ip + " does match certificate\n")
			} else {
				out.WriteString("IP " + ip + " does NOT match certificate\n")
			}
		default:
			return fail(1, "fakeopenssl: x509 option "+args[i]+" not known\n")
		}
	}
	return sys.Result{Stdout: []byte(out.String()), Code: code}
}

var (
	oidBasicConstraints = asn1.ObjectIdentifier{2, 5, 29, 19}
	oidExtKeyUsage      = asn1.ObjectIdentifier{2, 5, 29, 37}
)

func ext(cert *x509.Certificate, name string) string {
	critical := func(oid asn1.ObjectIdentifier) (bool, bool) {
		for _, e := range cert.Extensions {
			if e.Id.Equal(oid) {
				return e.Critical, true
			}
		}
		return false, false
	}
	switch name {
	case "basicConstraints":
		crit, ok := critical(oidBasicConstraints)
		if !ok {
			return "No extensions in certificate\n"
		}
		head := "X509v3 Basic Constraints: "
		if crit {
			head += "critical"
		}
		value := "CA:FALSE"
		if cert.IsCA {
			value = "CA:TRUE"
		}
		return head + "\n    " + value + "\n"
	case "extendedKeyUsage":
		crit, ok := critical(oidExtKeyUsage)
		if !ok {
			return "No extensions in certificate\n"
		}
		head := "X509v3 Extended Key Usage: "
		if crit {
			head += "critical"
		}
		var usages []string
		for _, u := range cert.ExtKeyUsage {
			switch u {
			case x509.ExtKeyUsageServerAuth:
				usages = append(usages, "TLS Web Server Authentication")
			case x509.ExtKeyUsageClientAuth:
				usages = append(usages, "TLS Web Client Authentication")
			}
		}
		return head + "\n    " + strings.Join(usages, ", ") + "\n"
	}
	return "No extensions in certificate\n"
}

func (o *OpenSSL) verify(c sys.Cmd) sys.Result {
	args := c.Argv[2:]
	caFile, purpose, target := "", "", ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-x509_strict":
		case "-purpose":
			purpose = args[i+1]
			i++
		case "-CAfile":
			caFile = args[i+1]
			i++
		default:
			target = args[i]
		}
	}
	caData, err := os.ReadFile(caFile)
	if err != nil {
		return fail(2, "Error loading file "+caFile+"\n")
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return fail(2, "Could not open file or uri for loading certificate from "+target+"\n")
	}
	cert, ok := firstCert(data)
	if !ok {
		return fail(2, "Could not read certificate from "+target+"\n")
	}
	roots := x509.NewCertPool()
	for _, ca := range allCerts(caData) {
		roots.AddCert(ca)
	}
	usage := x509.ExtKeyUsageAny
	switch purpose {
	case "sslserver":
		usage = x509.ExtKeyUsageServerAuth
	case "sslclient":
		usage = x509.ExtKeyUsageClientAuth
	}
	if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: o.now(), KeyUsages: []x509.ExtKeyUsage{usage}}); err != nil {
		return sys.Result{Code: 2, Stdout: []byte("error " + target + ": verification failed\n"),
			Stderr: []byte(err.Error() + "\n")}
	}
	return sys.Result{Stdout: []byte(target + ": OK\n")}
}

func (o *OpenSSL) req(c sys.Cmd) sys.Result {
	b, _ := pem.Decode(c.Stdin)
	if b == nil || b.Type != "CERTIFICATE REQUEST" {
		return fail(1, "Unable to load X509 request\n")
	}
	csr, err := x509.ParseCertificateRequest(b.Bytes)
	if err != nil || csr.CheckSignature() != nil {
		return fail(1, "Certificate request self-signature verify failure\n")
	}
	return sys.Result{Stderr: []byte("Certificate request self-signature verify OK\n")}
}
