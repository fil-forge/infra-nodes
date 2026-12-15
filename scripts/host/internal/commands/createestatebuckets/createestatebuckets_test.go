package createestatebuckets

// The create-estate-buckets.sh cases of scripts/host/tests/estate.test.sh:
// what the command refuses before it touches the node. The lib/estate.sh cases
// are the node package's.

import (
	"regexp"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

const goodKey = `{"accessKeyId": "did:key:z6MkAdmin", "secretAccessKey": "uSecret", "type": "service",
  "expiresAt": "2026-12-14T12:00:00Z",
  "permissions": ["s3:CreateBucket", "s3:ListAllMyBuckets",
                  "s3:PutEncryptionConfiguration", "s3:GetEncryptionConfiguration"]}
`

const foreverKey = `{"accessKeyId": "did:key:z6MkAdmin", "secretAccessKey": "uSecret", "type": "service",
  "expiresAt": null,
  "permissions": ["s3:CreateBucket", "s3:ListAllMyBuckets",
                  "s3:PutEncryptionConfiguration", "s3:GetEncryptionConfiguration"]}
`

// runScript runs the command on a root that holds the two keys and nothing
// else: no node.conf, so anything past the checks it makes before filone_init
// fails differently.
func runScript(t *testing.T, args ...string) (*systest.Env, int) {
	t.Helper()
	e := systest.New(t)
	e.Write("/work/good.json", goodKey)
	e.Write("/work/forever.json", foreverKey)
	status := sys.Main(func() { Main(e.Host, args) })
	return e, status
}

func TestCreateEstateBuckets(t *testing.T) {
	t.Parallel()
	t.Run("create-estate-buckets.sh", func(t *testing.T) {
		t.Parallel()

		e, status := runScript(t, "--count", "3")
		e.Check(status != 0, "refuses to run without an admin key")
		e.Check(e.Said("no admin key"), "says so")

		e, status = runScript(t, "--count", "3", "--admin-key-file", "/work/forever.json")
		e.Check(status != 0 && len(e.Run.Calls()) == 0, "refuses to run with a key that never expires, before touching the node")
		e.Check(regexp.MustCompile(`refusing to run with the admin key in .*: the key never expires`).MatchString(e.Output.String()),
			"names the reason")

		e, status = runScript(t, "--count", "1000", "--admin-key-file", "/work/good.json")
		e.Check(status != 0, "refuses a count past estate-p999")
	})
}
