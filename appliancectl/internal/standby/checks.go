package standby

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/blobsync"
	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

const (
	hostTokenLeft   = 24 * time.Hour
	sealTokenAge    = 48 * time.Hour // it lives 72 hours
	caddyReportAge  = time.Hour
	blobCopyAge     = 15 * time.Minute
	streamingStatus = "SELECT pg_is_in_recovery(), (SELECT status FROM pg_stat_wal_receiver)"

	sealSucceeded  = "openbao_seal_token_renew_success"
	sealRenewed    = "openbao_seal_token_renew_last_success_timestamp_seconds"
	caddyAnswered  = "caddy_site_tls_probe_success"
	caddyExpiresAt = "caddy_site_tls_not_after_timestamp_seconds"
)

// isFresh reports whether a recorded time is less than limit ago. One ahead of
// the clock is not, but for a minute that covers a small step of the clock.
func isFresh(now, at time.Time, limit time.Duration) bool {
	return !isAhead(now, at) && now.Sub(at) < limit
}

func isAhead(now, at time.Time) bool { return now.Sub(at) < -time.Minute }

// failWith is the error of a check with several parts, or nil when none failed.
func failWith(problems []string) error {
	if len(problems) == 0 {
		return nil
	}
	return errors.New(strings.Join(problems, "; "))
}

func formatTime(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05 UTC") }

// readSeries reads a report for the textfile collector: each series, with its
// labels as written, and its value.
func readSeries(path string) (map[string]float64, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	series := map[string]float64{}
	for _, line := range strings.Split(string(content), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, text, _ := strings.Cut(line, " ")
		value, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return nil, err
		}
		series[name] = value
	}
	return series, nil
}

func checkPostgresStreaming(h *node.Host) (string, error) {
	row, err := h.Postgres.Query(streamingStatus, node.StatementLimit)
	switch {
	case err != nil:
		return "", fmt.Errorf("Postgres does not answer: %w", err)
	case len(row) != 2:
		return "", errors.New("Postgres does not answer: it returned no row")
	case row[0] != "t":
		return "", errors.New("Postgres is a primary, not a standby")
	case row[1] == "":
		return "", errors.New("Postgres's WAL receiver is not running")
	case row[1] != "streaming":
		return "", fmt.Errorf("Postgres's WAL receiver is %s, not streaming", row[1])
	}
	return "streaming from the primary", nil
}

func checkOpenBaoUnsealed(h *node.Host) (string, error) {
	if !h.BaoIsUnsealed() {
		return "", errors.New("OpenBao is sealed or does not answer")
	}
	return "unsealed", nil
}

// checkOpenBaoAddresses fails on what a promotion or a switchover would refuse.
func checkOpenBaoAddresses(h *node.Host) (string, error) {
	configuration, err := h.RaftConfiguration()
	if err != nil {
		return "", err
	}
	if _, listed := configuration.Server(h.OpenBaoNodeID()); !listed {
		return "", fmt.Errorf("the Raft configuration does not list %s, so this machine cannot be promoted", h.OpenBaoNodeID())
	}
	wrong, err := h.FindMisrecorded(configuration)
	if err != nil {
		return "", err
	}
	var problems []string
	for _, member := range wrong {
		problems = append(problems, member.String())
	}
	return fmt.Sprintf("all %d Raft members are recorded at their machine's address", len(configuration.Data.Config.Servers)), failWith(problems)
}

func checkTokens(h *node.Host) (string, error) {
	var found, problems []string
	left, expires, err := readHostTokenTTL(h)
	switch {
	case err != nil:
		problems = append(problems, fmt.Sprintf("could not look up the host token: %v", err))
	case !expires:
		found = append(found, "the host token does not expire")
	case left <= hostTokenLeft:
		problems = append(problems, fmt.Sprintf("the host token has %s left", left))
	default:
		found = append(found, fmt.Sprintf("the host token has %s left", left))
	}
	if err == nil {
		if err := checkMayPromote(h); err != nil {
			problems = append(problems, err.Error())
		}
	}

	series, err := readSeries(metricsFile(h, "seal_token_renew.prom"))
	renewed, reported := series[sealRenewed]
	succeeded, says := series[sealSucceeded]
	at := time.Unix(int64(renewed), 0)
	switch {
	case err != nil:
		problems = append(problems, "no readable report of the seal token's renewal; enable filone-seal-token-renew.timer")
	case !reported:
		problems = append(problems, "no run has renewed the seal token; the journal of filone-seal-token-renew.service says why")
	// A failed run keeps the time of the last good one.
	case says && succeeded != 1:
		problems = append(problems, "the last run could not renew the seal token; the journal of filone-seal-token-renew.service says why")
	case isAhead(h.Now(), at):
		problems = append(problems, fmt.Sprintf("the seal token's last renewal is recorded at %s, which is in the future", formatTime(at)))
	case !isFresh(h.Now(), at, sealTokenAge):
		problems = append(problems, fmt.Sprintf("the seal token was last renewed at %s; the journal of filone-seal-token-renew.service says why", formatTime(at)))
	default:
		found = append(found, "the seal token was renewed at "+formatTime(at))
	}
	return strings.Join(found, ", and "), failWith(problems)
}

// checkMayPromote asks whether the host token may make the call a promotion ends
// with. A standby answers from its own copy of the policy, with or without a
// leader. Not through client.Sys().CapabilitiesSelf, which also puts the token
// in the request's body.
func checkMayPromote(h *node.Host) error {
	client, err := h.Bao()
	if err != nil {
		return err
	}
	answer, err := client.Logical().Write("sys/capabilities-self", map[string]any{"paths": []string{node.RaftPromotePath}})
	if err != nil {
		return fmt.Errorf("could not ask what the host token may do: %w", err)
	}
	if answer != nil {
		capabilities, _ := answer.Data[node.RaftPromotePath].([]any)
		if slices.Contains(capabilities, any("update")) || slices.Contains(capabilities, any("root")) {
			return nil
		}
	}
	return errors.New("the host token may not make this machine a voter in autopilot's record, which a promotion ends with; run provision-host-token.sh while a leader is up")
}

// readHostTokenTTL asks how long the host token has left, and whether it expires
// at all.
func readHostTokenTTL(h *node.Host) (left time.Duration, expires bool, err error) {
	client, err := h.Bao()
	if err != nil {
		return 0, true, err
	}
	secret, err := client.Auth().Token().LookupSelf()
	if err != nil {
		return 0, true, err
	}
	if secret == nil || secret.Data["ttl"] == nil {
		return 0, true, errors.New("OpenBao gave no TTL")
	}
	// The TTL is 0 in a token's last second too, and expire_time is null for one
	// whose lease is gone. Only a token made without a TTL has both for good.
	expiry, given := secret.Data["expire_time"]
	never := given && expiry == nil && fmt.Sprint(secret.Data["creation_ttl"]) == "0"
	left, err = secret.TokenTTL()
	return left, !never, err
}

func checkImages(h *node.Host) (string, error) {
	images, err := h.ListAppsImages()
	if err != nil {
		return "", err
	}
	var missing []string
	for _, image := range images {
		has, err := h.Docker.HasImage(image)
		if err != nil {
			return "", fmt.Errorf("could not ask Docker for %s: %w", image, err)
		}
		if !has {
			missing = append(missing, image)
		}
	}
	if len(missing) > 0 {
		return "", fmt.Errorf("%d of %d pinned images are missing: %s", len(missing), len(images), strings.Join(missing, ", "))
	}
	return fmt.Sprintf("all %d pinned images are here", len(images)), nil
}

func checkCertificates(h *node.Host) (string, error) {
	hosts, first, problems := checkCaddyCertificates(h)
	expires, err := readPeerCertificateExpiry(h)
	switch {
	case err != nil:
		problems = append(problems, err.Error())
	case !expires.After(h.Now()):
		problems = append(problems, "OpenBao's peer certificate expired at "+formatTime(expires))
	}
	return fmt.Sprintf("%d hostnames, the first certificate expires at %s", hosts, formatTime(first)), failWith(problems)
}

// checkCaddyCertificates reads the report of the certificates Caddy serves: how
// many hosts it names, when the first certificate expires, and what is wrong.
func checkCaddyCertificates(h *node.Host) (hosts int, first time.Time, problems []string) {
	path := metricsFile(h, "caddy_certs.prom")
	series, err := readSeries(path)
	var info os.FileInfo
	if err == nil {
		info, err = os.Stat(path)
	}
	if err != nil {
		return 0, first, []string{"no readable report of Caddy's certificates; enable filone-caddy-certs.timer"}
	}
	now, written := h.Now(), info.ModTime()
	if isAhead(now, written) {
		problems = append(problems, fmt.Sprintf("the report of Caddy's certificates was written at %s, which is in the future", formatTime(written)))
	} else if !isFresh(now, written, caddyReportAge) {
		problems = append(problems, fmt.Sprintf("the report of Caddy's certificates is %s old; check filone-caddy-certs.timer", now.Sub(written).Round(time.Second)))
	}
	for _, name := range slices.Sorted(maps.Keys(series)) {
		labels, probed := strings.CutPrefix(name, caddyAnswered)
		if !probed {
			continue
		}
		hosts++
		host := strings.TrimSuffix(strings.TrimPrefix(labels, `{host="`), `"}`)
		value, dated := series[caddyExpiresAt+labels]
		expires := time.Unix(int64(value), 0)
		switch {
		case series[name] != 1:
			problems = append(problems, "Caddy serves no certificate for "+host)
		case !dated:
			problems = append(problems, "the report gives no expiry for "+host)
		case !expires.After(h.Now()):
			problems = append(problems, fmt.Sprintf("the certificate for %s expired at %s", host, formatTime(expires)))
		case first.IsZero() || expires.Before(first):
			first = expires
		}
	}
	if hosts == 0 {
		problems = append(problems, "the report of Caddy's certificates names no host")
	}
	return hosts, first, problems
}

func readPeerCertificateExpiry(h *node.Host) (time.Time, error) {
	path := filepath.Join(h.ControlDir, "openbao-tls", "openbao.crt")
	content, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}, err
	}
	block, _ := pem.Decode(content)
	if block == nil {
		return time.Time{}, fmt.Errorf("%s holds no certificate", path)
	}
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return time.Time{}, fmt.Errorf("%s: %w", path, err)
	}
	return certificate.NotAfter, nil
}

func checkStorage(h *node.Host) (string, error) {
	data := h.DataDir()
	if !h.IsMounted(data) {
		return "", fmt.Errorf("the data directory %s is not mounted", data)
	}
	free, err := h.FreeBytes(data)
	if err != nil {
		return "", err
	}
	found := fmt.Sprintf("%d GiB free", free>>30)
	var problems []string
	if free < blobsync.ReserveBytes {
		problems = append(problems, fmt.Sprintf("the data directory %s has %s, under the reserve of %d GiB", data, found, blobsync.ReserveBytes>>30))
	}
	// What no deploy creates has to be here before the first one, or its service
	// cannot start when this machine takes the role.
	missing, err := h.FindMissingAppsBinds()
	if err != nil {
		problems = append(problems, err.Error())
	}
	for _, path := range slices.Sorted(maps.Keys(missing)) {
		problems = append(problems, fmt.Sprintf("%s, which %s binds, does not exist, and only this machine's bootstrap creates it", path, missing[path]))
	}
	kind, source, err := h.FindFilesystem(data)
	if err != nil {
		return "", failWith(append(problems, err.Error()))
	}
	if kind != "zfs" {
		return fmt.Sprintf("%s, on %s, so there is no ZFS pool to check", found, kind), failWith(problems)
	}
	pool, _, _ := strings.Cut(source, "/")
	r := h.Exec(node.Command{Name: "zpool", Args: []string{"list", "-H", "-o", "health", pool}})
	health := strings.TrimSpace(r.Stdout)
	switch {
	case !r.OK():
		problems = append(problems, fmt.Sprintf("could not ask for the health of the ZFS pool %s: %s", pool, r.Stderr))
	case health != "ONLINE":
		problems = append(problems, fmt.Sprintf("the ZFS pool %s is %s", pool, health))
	}
	return fmt.Sprintf("%s, and the ZFS pool %s is ONLINE", found, pool), failWith(problems)
}

// checkBlobCopy also passes on a machine that ran the apps since it last pulled,
// whose blobs are the node's own, until the other machine is promoted. That
// machine may be gone when this is asked, so the permit tells it too: only a
// machine that has joined the other as a non-voter holds one.
func (p peerAnswers) checkBlobCopy(h *node.Host) (string, error) {
	if h.IsSet("PIRI_S3_ENDPOINT") {
		return "", errDoesNotApply // the Piris keep their blobs in object storage
	}
	ran, err := blobsync.RanAppsLast(h)
	if err != nil {
		return "", err
	}
	until, seeding := blobsync.ReadCopy(h)
	stale := !isFresh(h.Now(), until, blobCopyAge)
	held := blobsync.DescribeHold(h)
	if held != "" {
		held = "; " + held
	}
	switch {
	case ran && !h.HasPermit() && h.PeerState(p.peer) != node.PeerPromoted:
		return "this machine ran the apps since it last pulled, so it holds its own blobs and no copy", nil
	case ran && h.HasPermit() && (seeding || stale):
		return "", fmt.Errorf("this machine's OpenBao is a non-voter, so it is a standby again, and it has not pulled from machine %s since it last ran the apps%s", p.peer.Letter, held)
	case ran && (seeding || stale):
		return "", fmt.Errorf("machine %s holds the role, and this machine has not pulled from it since it last ran the apps%s", p.peer.Letter, held)
	case seeding:
		return "", errors.New("the copy has never been complete, or is being built again" + held)
	case until.IsZero():
		return "", errors.New("blob-sync-pulled does not say up to when the copy is complete")
	case isAhead(h.Now(), until):
		return "", fmt.Errorf("the copy is recorded as complete up to %s, which is in the future", formatTime(until))
	case stale:
		return "", fmt.Errorf("the copy is complete only up to %s%s", formatTime(until), held)
	}
	return "complete up to " + formatTime(until), nil
}
