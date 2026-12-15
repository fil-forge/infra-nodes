package node

// The port of estate.test.sh's cases on lib/estate.sh: the bucket names, the
// bucket list check deploy-import shares, the rule that the list only grows,
// the admin key create-estate-buckets refuses, and the Python program that
// makes the S3 calls, run by a real python3 against a fake boto3: a bucket
// created and its encryption set and read back, a bucket already held left
// alone, one the listing missed that CreateBucket says the tenant already
// holds, a dry run that changes nothing, another tenant's bucket, and a
// read-back that does not say "none". The cases on create-estate-buckets.sh's
// own checks are its command's.

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys/systest"
)

func TestEstateBucketNames(t *testing.T) {
	t.Parallel()
	e := systest.New(t)
	names := func(first, count string) string { s, _ := EstateBucketNames(first, count); return s }
	fails := func(first, count string) bool { s, ok := EstateBucketNames(first, count); return !ok && s == "" }
	e.Check(names("1", "3") == "estate-p001\nestate-p002\nestate-p003", "names the first three")
	all := strings.Split(names("1", "250"), "\n")
	e.Check(len(all) == 250, "names 250 from estate-p001")
	e.Check(all[len(all)-1] == "estate-p250", "ends at estate-p250")
	e.Check(names("008", "1") == "estate-p008", "reads a leading zero as decimal")
	e.Check(fails("1", "0"), "refuses a count of 0")
	e.Check(fails("0", "3"), "refuses to start at 0")
	e.Check(fails("998", "3"), "refuses a name past three digits")
	e.Check(fails("1", "lots"), "refuses a count that is not a number")
}

func TestBucketListValid(t *testing.T) {
	t.Parallel()
	e := systest.New(t)
	good := "estate-p001 did:key:z6MkOne\nestate-p002 did:key:z6MkTwo"
	why := func(list string) string { p, _ := BucketListValid(list); return p }
	_, ok := BucketListValid(good)
	e.Check(ok, "takes a list of buckets and spaces")
	e.Check(why("") == "it lists no bucket", "refuses an empty list")
	e.Check(why("estate-p001 did:key:z6MkOne\nestate-p002") == "line 2 is not '<bucket> <space DID>'", "refuses a line without a space")
	e.Check(why("estate-p001 did:key:z6MkOne extra") == "line 1 is not '<bucket> <space DID>'", "refuses a line with a third field")
	e.Check(why("Estate_P001 did:key:z6MkOne") == "line 1: 'Estate_P001' is not an S3 bucket name", "refuses a bucket name S3 would refuse")
	e.Check(why("estate-p001 z6MkOne") == "line 1: 'z6MkOne' is not a space DID", "refuses a space that is not a DID")
	e.Check(why("estate-p001 did:key:z6MkOne\nestate-p001 did:key:z6MkTwo") == "line 2 lists estate-p001 again", "refuses a bucket listed twice")
}

func TestBucketListExtends(t *testing.T) {
	t.Parallel()
	e := systest.New(t)
	good := "estate-p001 did:key:z6MkOne\nestate-p002 did:key:z6MkTwo"
	e.Check(BucketListExtends("", good), "takes any list when none is stored")
	e.Check(BucketListExtends(good, good), "takes the same list")
	e.Check(BucketListExtends("estate-p001 did:key:z6MkOne", good), "takes buckets added after the stored ones")
	e.Check(!BucketListExtends(good, "estate-p001 did:key:z6MkOne"), "refuses a list that drops a bucket")
	e.Check(!BucketListExtends("estate-p002 did:key:z6MkTwo", good), "refuses a list that reorders the buckets")
	e.Check(!BucketListExtends("estate-p001 did:key:z6MkOther", good), "refuses a stored bucket with another space")
	e.Check(!BucketListExtends("estate-p001 did:key:z6MkOn", good), "refuses a stored space that is only the start of the new one")
}

func TestEstateAdminKeyRead(t *testing.T) {
	t.Parallel()
	e := systest.New(t)
	n := New(e.Host)
	// key writes a good key with edit applied to it.
	key := func(name string, edit func(m map[string]any)) string {
		m := map[string]any{
			"accessKeyId": "did:key:z6MkAdmin", "secretAccessKey": "uSecret", "type": "service",
			"expiresAt": "2026-12-14T12:00:00Z",
			"permissions": []any{"s3:CreateBucket", "s3:ListAllMyBuckets",
				"s3:PutEncryptionConfiguration", "s3:GetEncryptionConfiguration"},
		}
		edit(m)
		data, _ := json.MarshalIndent(m, "", "  ")
		p := "/work/" + name
		e.Write(p, string(data)+"\n")
		return p
	}
	problem := func(file string) string { k, _ := n.EstateAdminKeyRead(file); return k.Problem }

	good := key("good.json", func(map[string]any) {})
	k, ok := n.EstateAdminKeyRead(good)
	e.Check(k.ID == "did:key:z6MkAdmin", "reads the key id")
	e.Check(k.Secret == "uSecret", "reads the secret")
	e.Check(k.Expires == "2026-12-14T12:00:00Z", "reads the expiry")
	e.Check(ok, "takes a key with an expiry and every permission")

	e.Check(problem("/work/missing.json") == "/work/missing.json does not read", "refuses a file that is not there")
	e.Write("/work/text.json", "not json\n")
	e.Check(problem("/work/text.json") == "/work/text.json is not the JSON Hilt prints for a new key", "refuses a file that is not JSON")
	listed := key("listed.json", func(m map[string]any) { delete(m, "secretAccessKey") })
	e.Check(problem(listed) == listed+" holds no key pair; Hilt prints the secret only when it creates the key", "refuses a key listed without its secret")
	forever := key("forever.json", func(m map[string]any) { m["expiresAt"] = nil })
	e.Check(problem(forever) == "the key never expires; the admin key must be short-lived (create it with --expires-at)", "refuses a key that never expires")
	principal := key("principal.json", func(m map[string]any) { m["principalId"] = "user-1"; delete(m, "permissions") })
	e.Check(problem(principal) == "the key is bound to a principal, and no policy grants a principal's key bucket creation", "refuses a key bound to a principal")
	estate := key("estate.json", func(m map[string]any) {
		m["permissions"] = []any{"s3:ListAllMyBuckets", "s3:GetEncryptionConfiguration"}
	})
	e.Check(problem(estate) == "the key lacks s3:CreateBucket s3:PutEncryptionConfiguration", "refuses a key that cannot create buckets or set their encryption")
}

// lbS3 is one run of EstateS3Program against the fake boto3.
type lbS3 struct {
	out, err, calls string
	status          int
}

func lbRunS3(t *testing.T, py, dryRun, state string, buckets ...string) lbS3 {
	t.Helper()
	dir := t.TempDir()
	statePath, callsPath := filepath.Join(dir, "s3.json"), filepath.Join(dir, "calls")
	os.WriteFile(statePath, []byte(state+"\n"), 0o644)
	os.WriteFile(callsPath, nil, 0o644)
	cmd := exec.Command("python3", "-c", EstateS3Program)
	cmd.Env = append(os.Environ(), "PYTHONPATH="+py, "FAKE_S3="+statePath, "FAKE_S3_CALLS="+callsPath,
		"ESTATE_REGION=us-east-2", "ESTATE_ENDPOINT=http://ingot:9000", "ESTATE_DRY_RUN="+dryRun)
	cmd.Stdin = strings.NewReader(strings.Join(buckets, "\n") + "\n")
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	r := lbS3{}
	if err := cmd.Run(); err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatal(err)
		}
		r.status = ee.ExitCode()
	}
	calls, _ := os.ReadFile(callsPath)
	r.out, r.err, r.calls = strings.TrimRight(out.String(), "\n"), errb.String(), string(calls)
	return r
}

func (r lbS3) made(line string) bool {
	for _, l := range strings.Split(r.calls, "\n") {
		if l == line {
			return true
		}
	}
	return false
}

func (r lbS3) notMade(prefix string) bool {
	for _, l := range strings.Split(r.calls, "\n") {
		if strings.HasPrefix(l, prefix) {
			return false
		}
	}
	return true
}

func TestEstateS3Calls(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("no python3 here")
	}
	py := lbFakeBotoDir(t)
	check := func(t *testing.T, ok bool, description string) {
		t.Helper()
		if !ok {
			t.Errorf("%s", description)
		}
	}

	t.Run("two new buckets", func(t *testing.T) {
		t.Parallel()
		r := lbRunS3(t, py, "0", "{}", "estate-p001", "estate-p002")
		check(t, r.status == 0, "succeeds")
		check(t, r.made("client http://ingot:9000 us-east-2"), "reaches Ingot over the filone network")
		check(t, r.made("create_bucket estate-p002 us-east-2"), "creates each in the node's region")
		check(t, r.made("put_bucket_encryption estate-p001 none"), "sets each one's encryption to none")
		check(t, r.out == "estate-p001 created set-none\nestate-p002 created set-none", "reports each created and set")
	})

	t.Run("buckets already held", func(t *testing.T) {
		t.Parallel()
		r := lbRunS3(t, py, "0", `{"held": {"estate-p001": "none", "estate-p002": "AES256"}}`, "estate-p001", "estate-p002")
		check(t, r.status == 0, "succeeds")
		check(t, r.notMade("create_bucket"), "creates none")
		check(t, r.notMade("put_bucket_encryption estate-p001"), "leaves a bucket already at none")
		check(t, r.made("put_bucket_encryption estate-p002 none"), "sets one that is not")
		check(t, r.out == "estate-p001 exists none\nestate-p002 exists set-none", "reports each")
	})

	t.Run("a dry run", func(t *testing.T) {
		t.Parallel()
		r := lbRunS3(t, py, "1", `{"held": {"estate-p001": "AES256"}}`, "estate-p001", "estate-p002")
		check(t, r.status == 0, "succeeds")
		check(t, r.notMade("create_bucket"), "creates nothing")
		check(t, r.notMade("put_bucket_encryption"), "sets nothing")
		check(t, r.out == "estate-p001 exists would-set-none\nestate-p002 would-create would-set-none", "says what it would do")
	})

	t.Run("a bucket the tenant holds that the listing missed", func(t *testing.T) {
		t.Parallel()
		r := lbRunS3(t, py, "0", `{"unlisted": {"estate-p001": ""}}`, "estate-p001", "estate-p002")
		check(t, r.status == 0, "succeeds")
		check(t, r.made("put_bucket_encryption estate-p001 none"), "sets its encryption to none")
		check(t, r.made("create_bucket estate-p002 us-east-2"), "goes on to the next")
		check(t, r.out == "estate-p001 created set-none\nestate-p002 created set-none", "reports each")
	})

	t.Run("another tenant's bucket", func(t *testing.T) {
		t.Parallel()
		r := lbRunS3(t, py, "0", `{"others": ["estate-p002"]}`, "estate-p001", "estate-p002", "estate-p003")
		check(t, r.status == 1, "fails")
		check(t, strings.Contains("\n"+r.err, "\nestate-p002: another tenant holds it\n"), "names the bucket and why")
		check(t, r.out == "estate-p001 created set-none", "reports the buckets before it")
		check(t, !strings.Contains(r.calls, "estate-p003"), "goes no further")
	})

	t.Run("a read-back that is not none", func(t *testing.T) {
		t.Parallel()
		r := lbRunS3(t, py, "0", `{"held": {"estate-p001": "AES256"}, "sticky": {"estate-p001": "AES256"}}`, "estate-p001")
		check(t, r.status == 1, "fails")
		check(t, strings.Contains("\n"+r.err, "\nestate-p001: its encryption reads back as 'AES256' after it was set to none\n"), "says what it read")
	})
}

// TestEstateS3Program checks the program is lib/estate.sh's, text for text,
// as $(estate_s3_program) handed it to python3 -c.
func TestEstateS3Program(t *testing.T) {
	t.Parallel()
	e := systest.New(t)
	data, err := os.ReadFile(filepath.Join(lbRepo(t), "scripts/host/lib/estate.sh"))
	if err != nil {
		t.Skip("lib/estate.sh is gone")
	}
	text := string(data)
	start := strings.Index(text, "cat <<'PY'\n")
	end := strings.Index(text, "\nPY\n")
	e.Check(start >= 0 && end > start && text[start+len("cat <<'PY'\n"):end] == EstateS3Program, "is lib/estate.sh's program")
}
