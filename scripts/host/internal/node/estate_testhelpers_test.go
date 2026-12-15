package node

// The fake boto3 and botocore estate.test.sh built: the S3 client keeps the
// tenant's buckets and their default encryption from $FAKE_S3, a JSON file,
// and appends every call to $FAKE_S3_CALLS. "others" are buckets another
// tenant holds; "sticky" are buckets whose encryption reads back as the value
// given whatever is set; "unlisted" are the tenant's buckets that ListBuckets
// misses, so CreateBucket answers BucketAlreadyOwnedByYou.

import (
	"os"
	"path/filepath"
	"testing"
)

var lbFakeBoto = map[string]string{
	"botocore/__init__.py": "",
	"botocore/config.py": `class Config(object):
    def __init__(self, **kwargs):
        self.kwargs = kwargs
`,
	"botocore/exceptions.py": `class ClientError(Exception):
    def __init__(self, response, operation):
        Exception.__init__(self, "%s: %s" % (operation, response["Error"]["Code"]))
        self.response = response
`,
	"boto3/__init__.py": `import json
import os

from botocore.exceptions import ClientError


class _S3(object):
    def __init__(self, endpoint_url, region_name):
        with open(os.environ["FAKE_S3"]) as handle:
            state = json.load(handle)
        self.held = state.get("held", {})
        self.others = set(state.get("others", []))
        self.sticky = state.get("sticky", {})
        self.unlisted = state.get("unlisted", {})
        self._call("client", endpoint_url, region_name)

    def _call(self, *words):
        with open(os.environ["FAKE_S3_CALLS"], "a") as handle:
            handle.write(" ".join(words) + "\n")

    def list_buckets(self):
        self._call("list_buckets")
        return {"Buckets": [{"Name": name} for name in sorted(self.held)]}

    def create_bucket(self, Bucket, CreateBucketConfiguration):
        self._call("create_bucket", Bucket, CreateBucketConfiguration["LocationConstraint"])
        if Bucket in self.others:
            raise ClientError({"Error": {"Code": "BucketAlreadyExists"}}, "CreateBucket")
        if Bucket in self.unlisted:
            self.held[Bucket] = self.unlisted[Bucket]
            raise ClientError({"Error": {"Code": "BucketAlreadyOwnedByYou"}}, "CreateBucket")
        self.held[Bucket] = ""

    def get_bucket_encryption(self, Bucket):
        self._call("get_bucket_encryption", Bucket)
        algorithm = self.sticky.get(Bucket, self.held.get(Bucket, ""))
        if not algorithm:
            raise ClientError({"Error": {"Code": "ServerSideEncryptionConfigurationNotFoundError"}},
                              "GetBucketEncryption")
        return {"ServerSideEncryptionConfiguration": {"Rules": [
            {"ApplyServerSideEncryptionByDefault": {"SSEAlgorithm": algorithm}}]}}

    def put_bucket_encryption(self, Bucket, ServerSideEncryptionConfiguration):
        algorithm = ServerSideEncryptionConfiguration["Rules"][0][
            "ApplyServerSideEncryptionByDefault"]["SSEAlgorithm"]
        self._call("put_bucket_encryption", Bucket, algorithm)
        self.held[Bucket] = algorithm


def client(service, endpoint_url=None, region_name=None, config=None):
    assert service == "s3"
    return _S3(endpoint_url, region_name)
`,
}

// lbFakeBotoDir writes the fake packages into a directory for PYTHONPATH.
func lbFakeBotoDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range lbFakeBoto {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}
