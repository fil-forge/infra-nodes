# Create the estate's buckets on the prod/us-east-2 appliance

This follows [Set up the import service](set-up-import-service.md): the service's secrets must be
in OpenBao and its image on the host.

The import service puts each account's packs in one bucket of a list, filling one bucket to its
target of 80 TB before it opens the next, and records each account's bucket in the ledger. The
list is the estate's buckets, `estate-p001` onward, every one created before the first wave of
imports, under the estate's Hilt tenant, with its default encryption set to `none`. The packs
arrive sealed, so Ingot stores them as received. The list lives in the node's OpenBao at
`filone/import-service`, field `buckets`, one `<bucket> <space DID>` line a bucket in fill order.
`scripts/host/create-estate-buckets.sh` creates the buckets and writes the list, and
`scripts/host/deploy-import.sh` renders it for the service on every deploy.

## How many

The count is the estate's size divided by 80 TB, rounded up. Nothing on the node knows the size,
so the script takes the count as `--count`. With the size in bytes:

```sh
echo $(( (estate_bytes + 80000000000000 - 1) / 80000000000000 ))
```

## The two keys

Both are service keys of the estate's tenant, the tenant that holds the test bucket
`estate-test-p000`, made from your machine with the `hilt` CLI and Hilt's partner key, which
central keeps in SSM in the production account:

```sh
export HILT_PARTNER_KEY="$(aws ssm get-parameter --region us-east-2 \
  --name /forge-central/prod/hilt/partner-key --with-decryption \
  --query Parameter.Value --output text)"
```

The partner key can manage every tenant on prod's Hilt, FilOne's customers included. Keep it out
of files and unset it when you are done.

**The estate key** is the one the import service and the capture boxes read and write packs with.
It reaches every bucket of the tenant, never expires, keeps object deletes, and cannot create,
delete or reconfigure a bucket:

```sh
hilt client --url https://auth.fil-forge.com access-key create <tenant-id> estate \
  --permissions s3:ListAllMyBuckets,s3:ListBucket,s3:GetBucketLocation,s3:GetObject,s3:PutObject,s3:DeleteObject,s3:AbortMultipartUpload,s3:ListMultipartUploadParts,s3:ListBucketMultipartUploads,s3:GetEncryptionConfiguration \
  >estate-key.json
```

Hilt prints the secret this once. Store the pair in `filone/import-service` as
`s3_access_key_id` and `s3_secret_key`, as [Set up the import service](set-up-import-service.md#settings-and-secrets)
says, give the capture boxes the same pair, and keep the file in the team's password store, not on
disk.

The service reads every bucket with this one key, including `IMPORT_SERVICE_S3_BUCKET`. Before
switching to it, check that bucket belongs to the estate's tenant too, or point the setting at one
that does; otherwise the service can no longer read the packs already stored there.

**The admin key** creates the buckets and nothing else, and expires a few hours after it is made:

```sh
hilt client --url https://auth.fil-forge.com access-key create <tenant-id> estate-admin \
  --permissions s3:CreateBucket,s3:ListAllMyBuckets,s3:PutEncryptionConfiguration,s3:GetEncryptionConfiguration \
  --expires-at "$(date -u -v+4H +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -d '+4 hours' +%Y-%m-%dT%H:%M:%SZ)" \
  >estate-admin-key.json
```

The script refuses a key that never expires, one bound to a principal, and one without all four
permissions.

## Create them

Copy the admin key's file to the host's `/run` tmpfs through the jump host, readable by root only.
Run the script with `--dry-run` first: it lists the tenant's buckets and reads their encryption and
spaces, and says what it would create, set and write, without changing anything. Then run it for
real, and deploy the service so it reads the list:

```sh
scripts/host/create-estate-buckets.sh --count <n> --admin-key-file /run/estate-admin-key.json --dry-run
scripts/host/create-estate-buckets.sh --count <n> --admin-key-file /run/estate-admin-key.json
rm /run/estate-admin-key.json
scripts/host/deploy-import.sh
```

Then delete the admin key in Hilt rather than wait for it to expire:

```sh
hilt client --url https://auth.fil-forge.com access-key delete <tenant-id> <admin access key id>
```

For each bucket, in order, the script:

1. creates it unless the tenant already holds it, and stops if another tenant does;
2. reads its default encryption, and unless that is `none`, sets it to `none` and reads it back,
   stopping on any other answer;
3. reads its space from Ingot's database, where Hilt's answer to the creation is recorded. No S3
   call returns it.

It prints one line a bucket, such as `estate-p001 created set-none`, then checks that every bucket
has a space and that they all belong to one Hilt tenant, and writes the list to OpenBao. It makes
its S3 calls from a throwaway container of the import service's image on the filone network, which
reaches Ingot at `http://ingot:9000` as the service does, with the key passed in by name rather
than as an argument.

A run that stops part way is finished by running it again: a bucket already held is left as it is,
an encryption already `none` is not set again, and an unchanged list is not written.

The list only grows. The service fills buckets in list order and the ledger records which bucket
each account went to, so the script refuses a run whose list would drop or reorder a bucket already
listed, or give one another space, and does so before it creates anything when the names alone show
it. To add buckets, run it again with the same `--first` and a larger `--count`, then
`deploy-import.sh`.

## Check

```sh
bao_exec kv get -mount=filone -field=buckets import-service | grep -c .   # the count
grep -c . /run/fil-one/secrets/import-service/buckets                     # the same
docker compose -p filone-apps logs import-service 2>&1 | tail             # started, no bucket list error
```

`deploy-import.sh` prints how many buckets it rendered. A stored list the service would refuse,
such as one naming a bucket twice, stops that deploy before it starts the service, with the line
that is wrong. With no list in OpenBao the service assigns no bucket and every account's packs go to
`IMPORT_SERVICE_S3_BUCKET`.

Recreating the service to read a new list drops its connections for a few seconds; the boxes retry.
Add buckets between waves.

## Not yet run on a host

The script is tested only against stubs and a fake S3 client
(`scripts/host/tests/estate.test.sh`, and the bucket list's cases in `deploy-import.test.sh`). Not
yet exercised: Ingot's answers to the creation and encryption calls from boto3 in the import
service's image run this way, the query of Ingot's database for the spaces, the multi-line write to
OpenBao, and the service reading the rendered list.
