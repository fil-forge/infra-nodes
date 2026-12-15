package node

import (
	"encoding/base64"
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

// --- The import service --------------------------------------------------------

// AppsPin is apps_pin: the image the node's apps versions.env pins under
// name, or nothing. Read from the file, which Init does not load. False, with
// sed's complaint on stderr, when the file cannot be read.
func (n *Node) AppsPin(name string) (string, bool) {
	p := n.NodeDir + "/apps/versions.env"
	data, err := n.Files.Read(p)
	if err != nil {
		n.Warn("sed: can't read %s: No such file or directory", p)
		return "", false
	}
	pin := ""
	for _, line := range sys.Lines(string(data)) {
		if strings.HasPrefix(line, name+"=") {
			pin = strings.TrimPrefix(line, name+"=")
		}
	}
	return pin, true
}

// ImportServiceImage is import_service_image: the image the node's apps
// versions.env pins for the import service, or nothing. An unreadable
// versions.env stops the run with sed's status, as `x="$(import_service_image)"`
// does under set -e and pipefail.
func (n *Node) ImportServiceImage() string {
	pin, ok := n.AppsPin("IMPORT_SERVICE_IMAGE")
	if !ok {
		n.Exit(2)
	}
	return pin
}

// ImportServicePlaceholders is import_service_placeholders: the import
// service's settings still empty or PLACEHOLDER, or none once every one is
// set: its image pin and the node.env values apps/compose.yml interpolates
// into it. deploy-import.sh leaves the service stopped while this names
// anything. IMPORT_SERVICE_S3_PREFIX may be empty.
func (n *Node) ImportServicePlaceholders() []string {
	var out []string
	if pin, _ := n.AppsPin("IMPORT_SERVICE_IMAGE"); pin == "" || pin == "PLACEHOLDER" {
		out = append(out, "IMPORT_SERVICE_IMAGE")
	}
	for _, name := range []string{"IMPORT_SERVICE_PORT", "IMPORT_SERVICE_ALLOWED_CLIENTS", "IMPORT_SERVICE_LEASE_HOLDER",
		"IMPORT_SERVICE_S3_BUCKET", "IMPORT_SERVICE_RECOVERY_PUBLIC_KEY"} {
		if v := n.Getenv(name); v == "" || v == "PLACEHOLDER" {
			out = append(out, name)
		}
	}
	return out
}

// ImportServiceRemove is import_service_remove: remove the import service's
// container, if there is one. deploy-import.sh calls it when a setting is a
// placeholder again, so a service deployed with earlier settings does not
// keep running and publishing its port. By container name, as
// ContainerExists is, since ComposeApps needs an apps.env that may not be
// rendered.
func (n *Node) ImportServiceRemove(container string) {
	switch n.ContainerExists(container) {
	case 0:
	case 1:
		return
	default:
		n.Die("could not ask Docker whether %s exists", container)
	}
	n.Say("  removing %s, left from the earlier settings", container)
	if !n.Exec(sys.Cmd{Argv: []string{"docker", "rm", "-f", container}, Stderr: n.Stderr}).OK() {
		n.Die("could not remove %s", container)
	}
}

// ImportServiceContainers is import_service_containers: the ids of every
// container of the import service's compose service: the replicas
// apps/import-replicas.yml runs, filone-apps-import-service-<n>, and the
// single process. By compose label, as StoppedServices finds containers,
// since ComposeApps needs an apps.env that may not be rendered. False when
// Docker does not answer.
func (n *Node) ImportServiceContainers() ([]string, bool) {
	r := n.Exec(sys.Cmd{Argv: []string{"docker", "ps", "-aq", "--filter", "label=com.docker.compose.project=filone-apps",
		"--filter", "label=com.docker.compose.service=import-service"}, Stderr: n.Stderr})
	return sys.Fields(string(r.Stdout)), r.OK()
}

// ImportServiceRemoveReplicas is import_service_remove_replicas: remove every
// container ImportServiceContainers lists.
func (n *Node) ImportServiceRemoveReplicas() {
	ids, ok := n.ImportServiceContainers()
	if !ok {
		n.Die("could not list the import service's containers")
	}
	for _, id := range ids {
		n.Say("  removing the import service's container %s, left from the earlier settings", id)
		if !n.Exec(sys.Cmd{Argv: []string{"docker", "rm", "-f", id}, Stderr: n.Stderr}).OK() {
			n.Die("could not remove %s", id)
		}
	}
}

// UnhealthyContainers is unhealthy_containers: those of the containers ids
// whose healthcheck reports unhealthy. False, saying which, when Docker
// cannot inspect one.
func (n *Node) UnhealthyContainers(ids ...string) ([]string, bool) {
	var out []string
	for _, id := range ids {
		r := n.Exec(sys.Cmd{Argv: []string{"docker", "inspect", "--type", "container",
			"-f", "{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{end}}", id}, Stderr: n.Stderr})
		if !r.OK() {
			n.Warn("could not inspect container %s", id)
			return out, false
		}
		if strings.HasSuffix(r.Out(), " unhealthy") {
			out = append(out, id)
		}
	}
	return out, true
}

// RestartUnhealthy is restart_unhealthy: restart each of service's unhealthy
// containers ids on its own, so one bad replica never takes the others down;
// the restarted process starts with a new lease holder. Docker's restart
// policy acts only on a process that exits, and an unhealthy one keeps
// running. False, saying which, at the first container Docker cannot
// restart.
func (n *Node) RestartUnhealthy(service string, ids ...string) bool {
	for _, id := range ids {
		n.Say("  %s: container %s is unhealthy; restarting it alone", service, id)
		if !n.Exec(sys.Cmd{Argv: []string{"docker", "restart", id}, Stderr: n.Stderr}).OK() {
			n.Warn("could not restart %s's container %s", service, id)
			return false
		}
	}
	return true
}

// ImportServiceAddress is import_service_address: the address
// deploy-import.sh gives the service on the filone network: the last usable
// one of the network's subnet, which Docker's allocator, counting up from the
// bottom, reaches last. False, with the reason on stderr, on anything but an
// IPv4 network with room for it. The network's host bits must be zero, and
// its prefix may be a length or a netmask or hostmask in dotted form.
func (n *Node) ImportServiceAddress(subnet string) (string, bool) {
	addr, msg := libImportServiceAddress(subnet)
	if msg != "" {
		n.Warn("%s", msg)
		return "", false
	}
	return addr, true
}

func libImportServiceAddress(subnet string) (string, string) {
	notNetwork := "not a network: " + subnet
	if strings.Count(subnet, "/") > 1 {
		return "", notNetwork
	}
	addrText, maskText, hasMask := strings.Cut(subnet, "/")
	if a, ok := sys.ParseIPv4(addrText); ok {
		bits := 32
		if hasMask {
			var ok bool
			if bits, ok = ipv4PrefixLength(maskText); !ok {
				return "", notNetwork
			}
		}
		ip := uint32(a[0])<<24 | uint32(a[1])<<16 | uint32(a[2])<<8 | uint32(a[3])
		mask := uint32(0)
		if bits > 0 {
			mask = ^uint32(0) << (32 - bits)
		}
		if ip&^mask != 0 {
			return "", notNetwork // host bits set
		}
		if bits > 30 {
			return "", fmt.Sprintf("not an IPv4 network with room for a container: %s/%d", addrText, bits)
		}
		last := (ip | ^mask) - 1
		return fmt.Sprintf("%d.%d.%d.%d", last>>24, last>>16&0xff, last>>8&0xff, last&0xff), ""
	}
	if !strings.Contains(addrText, ":") {
		return "", notNetwork
	}
	text := subnet
	if !hasMask {
		text += "/128"
	}
	p, err := netip.ParsePrefix(text)
	if err != nil || !p.Addr().Is6() || p.Masked() != p {
		return "", notNetwork
	}
	return "", "not an IPv4 network with room for a container: " + p.String()
}

// ipv4PrefixLength is the prefix length after a network's slash: decimal
// digits from 0 to 32, or a netmask or hostmask in dotted form.
func ipv4PrefixLength(s string) (int, bool) {
	if s != "" && strings.Trim(s, "0123456789") == "" {
		bits, err := strconv.Atoi(s)
		if err != nil || bits > 32 {
			return 0, false
		}
		return bits, true
	}
	a, ok := sys.ParseIPv4(s)
	if !ok {
		return 0, false
	}
	v := uint32(a[0])<<24 | uint32(a[1])<<16 | uint32(a[2])<<8 | uint32(a[3])
	leading := func(m uint32) (int, bool) {
		bits := 0
		for bits < 32 && m&(1<<(31-bits)) != 0 {
			bits++
		}
		rest := uint32(0)
		if bits < 32 {
			rest = m << bits
		}
		return bits, rest == 0
	}
	if bits, ok := leading(v); ok {
		return bits, true
	}
	if bits, ok := leading(^v); ok {
		return bits, true
	}
	return 0, false
}

// ImportPgpassLine is import_pgpass_line: the line of libpq's password file
// that gives the ledger password for any host, port, database and user, with
// backslash and colon escaped as the format asks. Without its newline, as
// $(import_pgpass_line ...) gives it.
func (n *Node) ImportPgpassLine(password string) string {
	password = strings.ReplaceAll(password, `\`, `\\`)
	return "*:*:*:*:" + strings.ReplaceAll(password, ":", `\:`)
}

// ImportSiteSecretFile is import_site_secret_file: write the import service's
// site secret file into the tmpfs, with the same 0400 and the same
// changed/unchanged answer as WriteSecretFile. The file holds what OpenBao
// holds, the secret as base64 of exactly 32 bytes, followed by a newline. The
// service strips the surrounding whitespace, decodes the rest as strict
// base64 and refuses any other length, so a value it would refuse stops the
// run here, with a message naming label and never the value. A hex secret is
// refused too, since its 64 characters are base64 of 48 bytes.
func (n *Node) ImportSiteSecretFile(label, destination, value string) bool {
	n.libRequireSecretsDir(".write")
	text, status := libSiteSecretText(value)
	switch status {
	case 0:
	case 3:
		n.Die("OpenBao's %s is not base64. Store the site secret as base64 of exactly 32 bytes.", label)
	case 4:
		n.Die("OpenBao's %s does not decode to exactly 32 bytes, which the import service\n       refuses. Store the site secret as base64 of exactly 32 bytes; a hex secret decodes\n       to 48.", label)
	}
	return n.libReplaceSecret(destination, []byte(text))
}

// libSiteSecretText is the file's text and 0, or 3 for a value that is not
// strict base64, or 4 for one that does not decode to 32 bytes.
func libSiteSecretText(value string) (string, int) {
	text := strings.Trim(value, " \t\n\r\v\f")
	if strings.Trim(text, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/=") != "" {
		return "", 3
	}
	secret, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		return "", 3
	}
	if len(secret) != 32 {
		return "", 4
	}
	return text + "\n", 0
}

var libHexPairs = regexp.MustCompile(`^([0-9a-fA-F]{2})+$`)

// ImportRecoveryKeyIsHex is import_recovery_key_is_hex: whether a recovery
// public key is one the import service can decode: hex, two digits a byte,
// as the service decodes it. An odd number of digits stops the
// service at start. The key's length is the service's to check.
func (n *Node) ImportRecoveryKeyIsHex(key string) bool { return libHexPairs.MatchString(key) }

var libReplicaCount = regexp.MustCompile(`^[1-9][0-9]?$`)

// ImportServiceReplicas is import_service_replicas: the import service's
// replica count, from IMPORT_SERVICE_REPLICAS in node.env. Empty gives
// nothing: one process with today's fixed address and published port. A
// number from 2 to 16 gives itself: that many replicas behind import-lb,
// whose config has 16 server slots. Anything else is false.
func (n *Node) ImportServiceReplicas(value string) (string, bool) {
	if value == "" {
		return "", true
	}
	if !libReplicaCount.MatchString(value) {
		return "", false
	}
	if c, _ := strconv.Atoi(value); c < 2 || c > 16 {
		return "", false
	}
	return value, true
}

// LedgerDSNFields is ledger_dsn_fields: what PgBouncer needs from the
// ledger's DSN, which OpenBao holds in libpq's keyword form, one NAME=value
// line each: LEDGER_HOST, LEDGER_PORT (5432 when unnamed), LEDGER_DBNAME,
// LEDGER_USER, LEDGER_CONNECT_TIMEOUT (10 when unnamed, as the ledger
// client's own default), LEDGER_APPLICATION_NAME, and LEDGER_CONNECT_QUERY,
// the database line's connect_query for an `options` value, or nothing.
// LEDGER_TCP_KEEPALIVE, LEDGER_TCP_KEEPIDLE, LEDGER_TCP_KEEPINTVL and
// LEDGER_TCP_KEEPCNT carry the DSN's keepalives*, since PgBouncer now owns
// the hop across the VPN, with libpq's defaults when unnamed (on, and the
// system's timings).
//
// Every keyword maps somewhere or stops the deploy, so no setting is silently
// lost: sslmode must be verify-full, which PgBouncer's server_tls_sslmode is,
// and sslrootcert is dropped for the RDS roots PgBouncer reads. A URI,
// several hosts, a backslash (libpq's escape) or an options value that is not
// a single -cname=value or --name=value fail, with a message on stderr naming
// the keyword and never the DSN. Quotes never reach here: deploy-import.sh
// refuses a DSN holding one.
//
// It returns the lines as $(ledger_dsn_fields ...) gives them.
func (n *Node) LedgerDSNFields(dsn string) ([]string, bool) {
	lines, msg := libLedgerDSNFields(dsn)
	if msg != "" {
		n.Warn("the ledger DSN %s", msg)
		return nil, false
	}
	return lines, true
}

var (
	libDsnOptions = regexp.MustCompile(`^(?:-c|--)([A-Za-z_][A-Za-z0-9_.-]*)=(.+)$`)
	libDsnDigits  = regexp.MustCompile(`^[0-9]+$`)
)

// isSpace is what separates the DSN's keywords and the Piri wallet key's
// surroundings: Unicode white space and the ASCII separators \x1c to \x1f.
func isSpace(r rune) bool {
	return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
}

func libLedgerDSNFields(dsn string) ([]string, string) {
	if strings.Contains(dsn, "://") {
		return nil, "is a URI; store it in keyword form, host=... dbname=... user=... sslmode=verify-full"
	}
	if strings.Contains(dsn, `\`) {
		return nil, "holds a backslash, which libpq reads as an escape; store it without one"
	}

	fields := map[string]string{}
	var order []string
	rest := dsn
	for {
		rest = strings.TrimLeftFunc(rest, isSpace)
		if rest == "" {
			break
		}
		// ([A-Za-z_]+)\s*=\s*(\S*)
		i := 0
		for i < len(rest) && (rest[i] == '_' || (rest[i]|0x20 >= 'a' && rest[i]|0x20 <= 'z')) {
			i++
		}
		if i == 0 {
			return nil, "is not in keyword form"
		}
		name := rest[:i]
		after := strings.TrimLeftFunc(rest[i:], isSpace)
		if !strings.HasPrefix(after, "=") {
			return nil, "is not in keyword form"
		}
		after = strings.TrimLeftFunc(after[1:], isSpace)
		end := strings.IndexFunc(after, isSpace)
		if end < 0 {
			end = len(after)
		}
		if _, seen := fields[name]; !seen {
			order = append(order, name)
		}
		fields[name] = after[:end]
		rest = after[end:]
	}

	known := map[string]bool{"host": true, "port": true, "dbname": true, "user": true, "sslmode": true,
		"sslrootcert": true, "connect_timeout": true, "application_name": true, "options": true,
		"keepalives": true, "keepalives_idle": true, "keepalives_interval": true, "keepalives_count": true}
	for _, name := range order {
		if !known[name] {
			return nil, fmt.Sprintf("sets %s, which PgBouncer would not carry; take it out or map it in lib.sh", name)
		}
	}
	if fields["sslmode"] != "verify-full" {
		return nil, "must set sslmode=verify-full, the mode PgBouncer checks the ledger with"
	}
	for _, name := range []string{"host", "dbname", "user"} {
		if fields[name] == "" {
			return nil, "names no " + name
		}
	}
	if strings.Contains(fields["host"], ",") {
		return nil, "names several hosts in host; PgBouncer takes one"
	}

	var refusal string
	number := func(name, def string, low int) string {
		if refusal != "" {
			return ""
		}
		value, ok := fields[name]
		if !ok {
			value = def
		}
		if !libDsnDigits.MatchString(value) || !libAtLeast(value, low) {
			refusal = fmt.Sprintf("sets %s to %q, not a whole number from %d", name, value, low)
		}
		return value
	}
	port := number("port", "5432", 1)
	if refusal != "" {
		return nil, refusal
	}
	if !libAtMost(port, 65535) {
		return nil, fmt.Sprintf("sets port to %s, not a port", port)
	}

	query := ""
	if options, ok := fields["options"]; ok {
		m := libDsnOptions.FindStringSubmatch(options)
		if m == nil {
			return nil, "sets options to something other than one -cname=value"
		}
		name := strings.ReplaceAll(m[1], "-", "_")
		value := strings.ReplaceAll(m[2], "'", "''")
		query = fmt.Sprintf("SET %s = '%s'", name, value)
		query = fmt.Sprintf("connect_query='%s'", strings.ReplaceAll(query, "'", "''"))
	}

	lines := []string{
		"LEDGER_HOST=" + fields["host"],
		"LEDGER_PORT=" + port,
		"LEDGER_DBNAME=" + fields["dbname"],
		"LEDGER_USER=" + fields["user"],
		"LEDGER_CONNECT_TIMEOUT=" + number("connect_timeout", "10", 1),
		"LEDGER_APPLICATION_NAME=" + fields["application_name"],
		"LEDGER_CONNECT_QUERY=" + query,
		"LEDGER_TCP_KEEPALIVE=" + number("keepalives", "1", 0),
		"LEDGER_TCP_KEEPIDLE=" + number("keepalives_idle", "0", 0),
		"LEDGER_TCP_KEEPINTVL=" + number("keepalives_interval", "0", 0),
		"LEDGER_TCP_KEEPCNT=" + number("keepalives_count", "0", 0),
	}
	if refusal != "" {
		return nil, refusal
	}
	return lines, ""
}

// libAtLeast and libAtMost compare a string of decimal digits of any length
// with a small number.
func libAtLeast(digits string, low int) bool {
	d := strings.TrimLeft(digits, "0")
	if len(d) > 9 {
		return true
	}
	v, _ := strconv.Atoi("0" + d)
	return v >= low
}

func libAtMost(digits string, high int) bool {
	d := strings.TrimLeft(digits, "0")
	if len(d) > 9 {
		return false
	}
	v, _ := strconv.Atoi("0" + d)
	return v <= high
}

// ImportLedgerFieldsExport is import_ledger_fields_export: export
// LedgerDSNFields's LEDGER_* fields of dsn, which the PgBouncer template
// reads, or stop naming label, the DSN's OpenBao field, after the reason
// LedgerDSNFields gives.
func (n *Node) ImportLedgerFieldsExport(label, dsn string) {
	lines, ok := n.LedgerDSNFields(dsn)
	if !ok {
		n.Die("OpenBao's %s cannot be carried to PgBouncer, as the line above says.", label)
	}
	for _, line := range lines {
		name := sys.TrimSuffixLongest(line, "=")
		if !strings.HasPrefix(name, "LEDGER_") {
			n.Die("ledger_dsn_fields printed '%s', which is not a LEDGER_ field", name)
		}
		n.Env.Set(name, sys.TrimPrefixShortest(line, "="))
	}
}

// ImportPgbouncerPoolPerReplica is IMPORT_PGBOUNCER_POOL_PER_REPLICA: server
// connections each import service replica may hold, so none of its threads
// ever waits for one: 16 import threads (IST1_IMPORT_THREADS in the apps
// compose.yml), a serving lease keeper for each, the 10 threads of its
// request pool, its import lease heartbeat, and 2 spare. A heartbeat kept
// waiting would let running imports' leases lapse.
const ImportPgbouncerPoolPerReplica = 45

// ImportPgbouncerPoolExport is import_pgbouncer_pool_export: export
// PgBouncer's pool sizes for replicas replicas, which its template reads:
// IMPORT_PGBOUNCER_POOL server connections, and twice that in
// IMPORT_PGBOUNCER_CLIENTS.
func (n *Node) ImportPgbouncerPoolExport(replicas int) {
	pool := ImportPgbouncerPoolPerReplica * replicas
	n.Env.Set("IMPORT_PGBOUNCER_POOL", strconv.Itoa(pool))
	n.Env.Set("IMPORT_PGBOUNCER_CLIENTS", strconv.Itoa(2*pool))
}

// ImportPgbouncerAuthLine is import_pgbouncer_auth_line: the line of
// PgBouncer's auth file for user and password: both in double quotes, a
// double quote inside doubled, as the file's format asks. Without its
// newline, as $(import_pgbouncer_auth_line ...) gives it.
func (n *Node) ImportPgbouncerAuthLine(user, password string) string {
	return `"` + strings.ReplaceAll(user, `"`, `""`) + `" "` + strings.ReplaceAll(password, `"`, `""`) + `"`
}

// ImportImageIsStateless is import_image_is_stateless: whether the import
// service image at reference keeps its state in the ledger, so several
// replicas may run it: its label io.fil-one.import-service.stateless names
// schema version 5. An older image keeps imports in process memory and must
// never run as replicas. Read from the pulled image, with nothing run.
func (n *Node) ImportImageIsStateless(reference string) bool {
	r := n.Cmd("docker", "image", "inspect", "-f", `{{index .Config.Labels "io.fil-one.import-service.stateless"}}`, reference)
	return r.Out() == "5"
}

// LedgerDSNHasPassword is ledger_dsn_has_password: whether a ledger DSN
// carries a password, as a password keyword or parameter or as
// user:password@ in a URI. libpq would use it ahead of the password file.
func (n *Node) LedgerDSNHasPassword(dsn string) bool {
	s := libAsciiLower(dsn)
	if strings.Contains(s, "password") {
		return true
	}
	// *://*:*@*
	i := strings.Index(s, "://")
	if i < 0 {
		return false
	}
	rest := s[i+3:]
	j := strings.Index(rest, ":")
	return j >= 0 && strings.Contains(rest[j+1:], "@")
}
