package node

// The port of lib/estate.sh, the estate's buckets: their names, the list the
// import service assigns accounts from, the short-lived admin key that
// creates them, and the S3 calls that create them and set their encryption.
//
// The list is one "<bucket> <space DID>" line a bucket, in fill order, the
// format of the import service's IST1_PACK_S3_BUCKETS_FILE. It lives in the
// node's OpenBao at import-service#buckets: create-estate-buckets writes it
// and deploy-import renders it into the service's secrets directory.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

const (
	EstateBucketsBaoPath  = "import-service"
	EstateBucketsBaoField = "buckets"

	// EstateAdminPermissions is what the admin key must hold to create a
	// bucket, list the tenant's buckets, and set and read back a bucket's
	// encryption.
	EstateAdminPermissions = "s3:CreateBucket s3:ListAllMyBuckets s3:PutEncryptionConfiguration s3:GetEncryptionConfiguration"
)

var threeDigits = regexp.MustCompile(`^[0-9]{1,3}$`)

// EstateBucketNames is estate_bucket_names: estate-p<first> to
// estate-p<first+count-1>, three digits each, one a line, as $(...) holds
// them. ok is false, and the names empty, unless both are whole numbers,
// first is at least 1, count at least 1, and the last name fits in three
// digits.
func EstateBucketNames(first, count string) (string, bool) {
	if !threeDigits.MatchString(first) || !threeDigits.MatchString(count) {
		return "", false
	}
	f, _ := strconv.Atoi(first)
	c, _ := strconv.Atoi(count)
	if f < 1 || c < 1 || f+c-1 > 999 {
		return "", false
	}
	names := make([]string, 0, c)
	for i := f; i < f+c; i++ {
		names = append(names, fmt.Sprintf("estate-p%03d", i))
	}
	return strings.Join(names, "\n"), true
}

var (
	s3BucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	spaceDID     = regexp.MustCompile(`^did:[a-z0-9]+:[^[:space:]]+$`)
)

// BucketListValid is bucket_list_valid: succeed on a bucket list the import
// service would read: at least one line, each "<bucket> <space DID>", the
// bucket an S3 bucket name and listed once. The rules are
// storage/pack_placement.py's read_bucket_file, so a list that passes here
// does not stop the service at start. This list carries no comments. On a
// list that fails, the result says what is wrong with it.
func BucketListValid(list string) (problem string, ok bool) {
	if list == "" {
		return "it lists no bucket", false
	}
	seen := " "
	for i, line := range strings.Split(list, "\n") {
		n := i + 1
		f := readFields(line, 3)
		bucket, space, extra := f[0], f[1], f[2]
		if space == "" || extra != "" {
			return fmt.Sprintf("line %d is not '<bucket> <space DID>'", n), false
		}
		if !s3BucketName.MatchString(bucket) {
			return fmt.Sprintf("line %d: '%s' is not an S3 bucket name", n, bucket), false
		}
		if !spaceDID.MatchString(space) {
			return fmt.Sprintf("line %d: '%s' is not a space DID", n, space), false
		}
		if strings.Contains(seen, " "+bucket+" ") {
			return fmt.Sprintf("line %d lists %s again", n, bucket), false
		}
		seen += bucket + " "
	}
	return "", true
}

// BucketListExtends is bucket_list_extends: whether newList keeps every line
// of old, in order, at its start: the buckets already listed keep their place
// and their space, and new ones come after them. The import service fills
// buckets in list order and records each account's bucket in the ledger, so a
// list that reorders or drops a bucket, or names a bucket with another space,
// no longer describes what it assigned.
func BucketListExtends(old, newList string) bool {
	return old == "" || newList == old || strings.HasPrefix(newList, old+"\n")
}

// EstateAdminKey is what estate_admin_key_read reads: ESTATE_ADMIN_KEY_ID,
// ESTATE_ADMIN_SECRET, ESTATE_ADMIN_EXPIRES and, on a key refused,
// ESTATE_ADMIN_KEY_PROBLEM.
type EstateAdminKey struct {
	ID, Secret, Expires, Problem string
}

// EstateAdminKeyRead is estate_admin_key_read: read the admin key Hilt
// printed when it created it, the JSON of `hilt client access-key create`.
// Fails on a file that does not read, a key pair missing, a key bound to a
// principal, a key that never expires, or a key missing any of
// EstateAdminPermissions, with the reason in Problem. The secret is never
// printed.
func (n *Node) EstateAdminKeyRead(file string) (EstateAdminKey, bool) {
	var k EstateAdminKey
	if !n.Files.Exists(file) {
		k.Problem = file + " does not read"
		return k, false
	}
	var created struct {
		AccessKeyID     string   `json:"accessKeyId"`
		SecretAccessKey string   `json:"secretAccessKey"`
		ExpiresAt       string   `json:"expiresAt"`
		PrincipalID     string   `json:"principalId"`
		Permissions     []string `json:"permissions"`
	}
	data, err := n.Files.Read(file)
	if err == nil && len(bytes.TrimSpace(data)) > 0 {
		err = json.Unmarshal(data, &created)
	}
	if err != nil {
		k.Problem = file + " is not the JSON Hilt prints for a new key"
		return k, false
	}
	k.ID, k.Secret, k.Expires = created.AccessKeyID, created.SecretAccessKey, created.ExpiresAt
	principal, permissions := created.PrincipalID, strings.Join(created.Permissions, " ")
	if k.ID == "" || k.Secret == "" {
		k.Problem = file + " holds no key pair; Hilt prints the secret only when it creates the key"
		return k, false
	}
	if principal != "" {
		k.Problem = "the key is bound to a principal, and no policy grants a principal's key bucket creation"
		return k, false
	}
	if k.Expires == "" {
		k.Problem = "the key never expires; the admin key must be short-lived (create it with --expires-at)"
		return k, false
	}
	missing := ""
	for _, p := range strings.Fields(EstateAdminPermissions) {
		if !strings.Contains(" "+permissions+" ", " "+p+" ") {
			missing += " " + p
		}
	}
	if missing != "" {
		k.Problem = "the key lacks" + missing
		return k, false
	}
	return k, true
}

// EstateS3 is estate_s3: run EstateS3Program in a throwaway container of the
// import service's image, on the filone network, so it reaches Ingot at
// http://ingot:9000 as the service does. The key pair goes in by name from
// the environment, never in docker's argv. Bucket names on stdin, one a line;
// its lines on stdout, captured with its stderr in the result.
func (n *Node) EstateS3(accessKeyID, secret, dryRun string, names []byte) sys.Result {
	image := n.ImportServiceImage()
	return n.Exec(sys.Cmd{
		Argv: []string{"docker", "run", "--rm", "-i", "--network", "filone", "--read-only", "--cap-drop", "ALL",
			"--security-opt", "no-new-privileges:true", "--entrypoint", "python3",
			"-e", "AWS_ACCESS_KEY_ID", "-e", "AWS_SECRET_ACCESS_KEY", "-e", "ESTATE_DRY_RUN",
			"-e", "ESTATE_REGION", "-e", "ESTATE_ENDPOINT",
			image, "-c", EstateS3Program},
		Env: n.Env.With("AWS_ACCESS_KEY_ID="+accessKeyID, "AWS_SECRET_ACCESS_KEY="+secret, "ESTATE_DRY_RUN="+dryRun,
			"ESTATE_REGION="+n.Getenv("REGION_LABEL"), "ESTATE_ENDPOINT=http://ingot:9000"),
		Stdin: names,
	})
}

var estateBucketName = regexp.MustCompile(`^estate-p[0-9]{3}$`)

// EstateBucketSpaces is estate_bucket_spaces: "<bucket> <space DID> <tenant
// DID>" for each named bucket Ingot's own database holds, ordered by name, as
// $(...) holds the lines. Hilt mints a bucket's space when it creates the
// bucket and Ingot records it; no S3 call returns it. Over the Postgres
// container's socket, as admin, as stamp_postgres_wal queries it. The names
// go into the SQL, so only names EstateBucketNames makes are taken.
func (n *Node) EstateBucketSpaces(buckets ...string) string {
	names := ""
	for _, bucket := range buckets {
		if !estateBucketName.MatchString(bucket) {
			n.Die("'%s' is not an estate bucket name", bucket)
		}
		if names != "" {
			names += ","
		}
		names += "'" + bucket + "'"
	}
	container, _ := n.OutOK("docker", "ps", "-q", "--filter", "label=com.docker.compose.project=filone-platform",
		"--filter", "label=com.docker.compose.service=postgres")
	if container == "" {
		n.Die("Postgres is not running; deploy the platform first")
	}
	out, ok := n.OutOK("docker", "exec", container, "psql", "-X", "-U", "admin", "-d", "ingot", "-v", "ON_ERROR_STOP=1",
		"-At", "-F", " ", "-c", "SELECT name, space, tenant FROM ingot.buckets WHERE name IN ("+names+") ORDER BY name")
	if !ok {
		n.Die("could not read the buckets' spaces from Ingot's database")
	}
	return out
}

// EstateS3Program is the Python program that makes the S3 calls, run by
// EstateS3 with the boto3 the import service's own image carries. Bucket names
// come in on stdin, one a line. For each, in order, it prints "<bucket>
// <bucket state> <encryption state>":
//
//	bucket state      exists, created, or would-create
//	encryption state  none, set-none, or would-set-none
//
// A bucket the tenant does not hold is created. A bucket whose default
// encryption is not "none" has it set to "none" and read back, and a read-back
// that says anything else stops the run. With ESTATE_DRY_RUN=1 it creates and
// sets nothing, and says what it would do. A bucket another tenant holds, or
// any S3 error, stops the run with the bucket named on stderr and exit status
// 1, after the lines of the buckets before it.
//
// The text is lib/estate.sh's, without the final newline, as $(...) passed it.
const EstateS3Program = `import os
import sys

import boto3
from botocore.config import Config
from botocore.exceptions import ClientError

NONE = {"Rules": [{"ApplyServerSideEncryptionByDefault": {"SSEAlgorithm": "none"}}]}


class Refused(Exception):
    pass


def code(err):
    return err.response.get("Error", {}).get("Code", "")


def algorithm(s3, bucket):
    try:
        answer = s3.get_bucket_encryption(Bucket=bucket)
    except ClientError as err:
        if code(err) == "ServerSideEncryptionConfigurationNotFoundError":
            return ""
        raise
    rules = answer.get("ServerSideEncryptionConfiguration", {}).get("Rules", [])
    if not rules:
        return ""
    return rules[0].get("ApplyServerSideEncryptionByDefault", {}).get("SSEAlgorithm", "")


def prepare(s3, bucket, held, region, dry_run):
    if bucket not in held:
        if dry_run:
            return "would-create would-set-none"
        try:
            # As ` + "`" + `aws s3 mb` + "`" + ` sends it, outside us-east-1.
            s3.create_bucket(Bucket=bucket,
                             CreateBucketConfiguration={"LocationConstraint": region})
        except ClientError as err:
            if code(err) != "BucketAlreadyOwnedByYou":
                if code(err) == "BucketAlreadyExists":
                    raise Refused("another tenant holds it")
                raise
        state = "created"
    else:
        state = "exists"
    found = algorithm(s3, bucket)
    if found == "none":
        return state + " none"
    if dry_run:
        return state + " would-set-none"
    s3.put_bucket_encryption(Bucket=bucket, ServerSideEncryptionConfiguration=NONE)
    found = algorithm(s3, bucket)
    if found != "none":
        raise Refused("its encryption reads back as %r after it was set to none" % (found,))
    return state + " set-none"


def main():
    region = os.environ["ESTATE_REGION"]
    dry_run = os.environ.get("ESTATE_DRY_RUN") == "1"
    s3 = boto3.client(
        "s3", endpoint_url=os.environ["ESTATE_ENDPOINT"], region_name=region,
        config=Config(s3={"addressing_style": "path"},
                      retries={"max_attempts": 5, "mode": "standard"}))
    names = sys.stdin.read().split()
    held = set(b["Name"] for b in s3.list_buckets().get("Buckets", []))
    for bucket in names:
        try:
            print("%s %s" % (bucket, prepare(s3, bucket, held, region, dry_run)))
        except (Refused, ClientError) as err:
            sys.stdout.flush()
            sys.stderr.write("%s: %s\n" % (bucket, err))
            return 1
        sys.stdout.flush()
    return 0


sys.exit(main())`
