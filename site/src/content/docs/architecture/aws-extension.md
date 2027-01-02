---
title: "AWS extension"
description: "How the AWS extension gives runs short-lived role credentials, and how it lets the daemon keep secrets, backups and artifacts in AWS."
---

The `aws` extension gives a run short-lived credentials for a named IAM role when the run asks for them.
A key in a binding's `secret_env` stays in the run for the life of the key, with no record of which run used it and no way to approve a write first.
Here credentials last 15 minutes by default, each role is for named bindings only, CloudTrail names the run behind every call, and a person can gate any role.

The same package lets the daemon use AWS for itself: [secrets](#secrets-manager-references), [RDS sign-in](#rds-iam-authentication-tokens), [backups](#backup-destination) and [artifacts](#s3-compatible-artifact-store).
It ships with the release and uses only public hooks.

## Configuration

The connection holds the base identity, which assumes the roles, and the region:

```json
{"id": "aws-main", "type": "aws", "config": {"region": "eu-west-2"},
 "secret_refs": {"access_key_id": "keyring:aws-base-key-id", "secret_access_key": "keyring:aws-base-secret"}}
```

| Field | Meaning |
| --- | --- |
| `region` | Required. Where STS is called, and the region of every profile the run gets. |
| `endpoint` | A URL the host calls in place of STS's regional endpoint, such as a VPC endpoint or an emulator. The run never uses it. |
| `run_endpoint` | A URL the run's profiles send every AWS call to, for an emulator that serves every service at one address. Leave it unset for real AWS. |
| `profile` | With no key pair, the AWS CLI profile that gives the base identity. Unset, it is the [daemon's own](#the-daemons-own-identity). |
| `access_key_id`, `secret_access_key` (secrets) | The base identity's key pair. Give both or neither. |

The base identity needs `sts:AssumeRole` on each role, and each role's trust policy must trust it.

The entry names the accounts and the roles:

```json
{"name": "main", "type": "aws", "connection": "aws-main", "config": {
  "accounts": ["111122223333"],
  "roles": [
    {"name": "read",  "arn": "arn:aws:iam::111122223333:role/agent-read",  "for_bindings": ["helper"]},
    {"name": "write", "arn": "arn:aws:iam::111122223333:role/agent-write", "for_bindings": ["helper"], "duration": "30m", "tag_session": true}
  ]}}
```

| Field | Meaning |
| --- | --- |
| `accounts` | Required. The account IDs a role may be in. Any other is refused when the config is checked, and again at each call. |
| `roles[].name` | What a run asks for, and its profile's name: a lower-case letter, then up to 31 lower-case letters, digits, `_` or `-`. Unique in the scope. |
| `roles[].arn` | The IAM role. |
| `roles[].for_bindings` | Required. The bindings that may ask for the role. `config check` refuses one the scope doesn't have (`missing_binding`). |
| `roles[].duration` | From `15m` (the default) to `12h`. STS refuses more than the role's own maximum session duration. |
| `roles[].tag_session` | Also sends the scope, binding, Work and execution as session tags (`open-conduit:scope`, `open-conduit:binding`, `open-conduit:work`, `open-conduit:execution`). The trust policy must allow `sts:TagSession`. |
| `roles[].external_id` | Sent as `ExternalId`, when the trust policy asks for one. |
| `roles[].models` | Claude models on Amazon Bedrock that the role must be able to call in the connection's region, each an ID or an inference profile's ID or ARN. [Doctor](#doctor) tries them; a run isn't limited to them. |

The scope's `authorization.connections` must grant the connection, and each binding that uses a role must be granted `aws.credentials`.
An entry takes no secrets of its own.

## The daemon's own identity

Everything the daemon signs for itself uses its own AWS identity, and so does a connection with no key pair and no `profile`.
It is found as the AWS SDKs find theirs, in their order, and only step 3 needs the AWS CLI:

1. **Environment.**
   `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, with `AWS_SESSION_TOKEN` if set.
2. **Web identity** (EKS IRSA).
   `AWS_WEB_IDENTITY_TOKEN_FILE` with `AWS_ROLE_ARN`.
   `AWS_ROLE_ARN` alone is passed over, because other tools read it too.
3. **Shared config.**
   The AWS CLI exports the profile, so SSO, a named profile and `credential_process` work.
   A profile named in `AWS_PROFILE` must give credentials; the default one may give none, and the chain goes on.
4. **Container endpoint** (ECS, Fargate, EKS Pod Identity).
   Over plain HTTP, only the addresses AWS documents and loopback are used.
5. **Instance metadata** (EC2), IMDSv2 only.
   `AWS_EC2_METADATA_DISABLED=true` skips it.

**A source that is set up and fails ends the chain.**
It doesn't fall through to the next, so the identity is never one the operator didn't mean.
`doctor`'s `aws` check shows the reason when a connection has no base identity.
Errors name the source and never a credential, and credentials are never logged.

**The package gets a clean environment**, so name what its source needs in `settings.extensions.aws.pass_env`:

| Where the daemon runs | Pass |
| --- | --- |
| ECS, Fargate | `AWS_REGION`, `AWS_CONTAINER_CREDENTIALS_RELATIVE_URI` |
| EKS Pod Identity | `AWS_REGION`, `AWS_CONTAINER_CREDENTIALS_FULL_URI`, `AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE` |
| EKS IRSA | `AWS_REGION`, `AWS_ROLE_ARN`, `AWS_WEB_IDENTITY_TOKEN_FILE` |
| EC2 | nothing |

The artifact provider and `rds-token` run in the daemon's own environment and need none of this.

## The operation

`aws.credentials`, with input `{"role": "read"}`, answers in the `credential_process` format every AWS SDK reads.
The run's Work and binding come from durable state, never from the call.

- **A refusal comes before STS is called.**
  The codes are `bad_request` (no role), `unknown_role`, `role_not_granted`, `account_not_allowed` and `request_id_refused`.
- **Credentials are never kept for replay**, which is why a request ID is refused.
- **An answer for another account is refused** (`aws_refused`).
  So is a call STS refuses, with its error code and never its message.
- **An unusable base identity** is `aws_credential`, and STS out of reach is `aws_unavailable`.
- **CloudTrail names the run.**
  The session is named `oc.<binding>.<Work ID>`.
  An ID too long to fit keeps its end after a short digest, so two runs never share a name.

## The run's profiles

The run gets an AWS config file with a profile for each role its binding may use, so `aws --profile read s3 ls`, or any SDK with `AWS_PROFILE=read`, works with no step by the agent.
The CLI and SDKs ask for credentials when they need them, and again once those expire.

An empty shared credentials file goes with it, so a profile of the same name in the operator's `~/.aws/credentials` can't stand in for one of the run's.
A run without a toolbelt gets no profiles, because nothing could answer them.

## Gating a role

A person approves a role with a `human` gate on the operation's input ([gating some inputs](../../workflows/human-decisions/#gating-some-inputs)):

```json
{"operations": ["aws.credentials"], "input": {"role": "write"}, "valid_for": "15m", "responders": ["operator:local"]}
```

A held call parks the Work, and the AWS CLI shows the agent the gate's answer as its credential error.
The agent ends its turn and runs the command again once it is resumed.

Set `valid_for`, for which the role's `duration` is a natural choice.
Each AWS CLI command asks for credentials afresh, so without it every command would ask a person again ([approving for a while](../../workflows/human-decisions/#approving-for-a-while)).

## Secrets Manager references

A secret slot anywhere in the config can name a secret in AWS Secrets Manager ([secrets](../config-management/#secrets-and-process-environment)):

```json
"secret_refs": {
  "github_token": "aws-sm:prod/github#token",
  "slack_bot": "aws-sm:arn:aws:secretsmanager:eu-west-2:111122223333:secret:prod/slack-AbCdEf"
}
```

`aws-sm:<secret>` is the secret's `SecretString`, by name or ARN, and `#<key>` picks one string field of a JSON object.

- **A rotation arrives within a minute.**
  The host holds a value for at most that long for each consumer and reference, so a busy consumer costs one `GetSecretValue` a minute.
- **It reads with the [daemon's own identity](#the-daemons-own-identity)**, never a connection's, so the credentials it serves can't depend on a secret it serves.
- **The region** is the ARN's, else `AWS_REGION` or `AWS_DEFAULT_REGION`.
  `AWS_ENDPOINT_URL_SECRETS_MANAGER` or `AWS_ENDPOINT_URL` replaces the endpoint.
- **A failure has a safe code**, never AWS's message: `not_found`, `denied`, `decryption_failed`, `unavailable` (marked for deletion), `invalid_reference`, `identity_refused`, `no_identity`, `no_region`, `binary_secret`, `not_json` or `key_missing`.

`open-conduit doctor --check-secrets` and `GET /v1/secrets` show whether each reference resolves.

### Storing secrets in Secrets Manager

The daemon can keep the secrets it is given there too, which matters on a host whose disk doesn't survive a restart:

```json
"settings": {"secret_store": {"scheme": "aws-sm", "config": {"prefix": "prod/open-conduit/", "kms_key_id": "alias/open-conduit"}}}
```

A value stored through `PUT /v1/secrets/{name}`, the Secrets page or setup then goes to the secret `<prefix><name>`.
`prefix` defaults to `open-conduit/`, and `kms_key_id` is the key that new secrets are encrypted with.

- **It touches only its own secrets.**
  Each is tagged `open-conduit:store` with the installation's identity.
  One without that tag, made by another installation or outside Open Conduit, is refused as `exists_unowned` and left as it was.
- **A removal can be undone.**
  `DELETE /v1/secrets/{name}` schedules the secret for deletion in seven days, and storing the name again restores it.
- **A failed write stores nothing elsewhere.**
  Its codes are those of a read, and `exists_unowned`, `no_owner`, `invalid_request`, `limit_exceeded`, `encryption_failed`, `invalid_name` and `invalid_config`.

Besides reading, the identity needs `secretsmanager:CreateSecret`, `TagResource`, `DescribeSecret`, `PutSecretValue`, `RestoreSecret` and `DeleteSecret` on the prefix's secrets, and `kms:GenerateDataKey` and `kms:Decrypt` on the key.

## RDS IAM authentication tokens

`open-conduit extension-run aws rds-token --host HOST --port PORT --user USER [--region REGION]` prints an [RDS IAM authentication token](https://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/UsingWithRDS.IAMDBAuth.html), as `aws rds generate-db-auth-token` does but without the AWS CLI.

PostgreSQL on RDS or Aurora can take its password from it ([password sources](../domain-storage/#password-sources)):

```json
{"backend": "postgres", "location": "postgres://oc@db.example.eu-west-2.rds.amazonaws.com:5432/conduit?search_path=oc&sslmode=verify-full",
 "password": {"command": "/usr/local/bin/open-conduit",
              "args": ["extension-run", "aws", "rds-token", "--host", "db.example.eu-west-2.rds.amazonaws.com", "--port", "5432", "--user", "oc"]}}
```

`--port` defaults to 5432, and the region to `AWS_REGION` or `AWS_DEFAULT_REGION`.

Each new connection gets a fresh token, which RDS accepts for 15 minutes.
The token is signed locally with the [daemon's own identity](#the-daemons-own-identity), so getting one doesn't prove that the identity may connect.
The database decides that, and the identity needs `rds-db:connect` on the user.
The command exits 1 when it has no identity and 2 on a bad flag.

## What the extension does not do

- **It doesn't hide the credentials from the run.**
  The model can read them, unlike in [git's transport](../toolbelt-management/#git-transport), where the host signs.
  A signing proxy for all of AWS isn't practical, because every service has its own endpoint and the signature covers the body.
  The limits are the role's IAM policy, the short life and the audit trail.
  The host scrubs the secret key and session token from everything the run publishes ([secret outputs](../extensions/#secret-outputs)).
- **It doesn't open the network.**
  In a container, add the AWS endpoints the run needs to `network.allow`.
  STS isn't one, because the host calls it.
- **It has no operations for AWS services**, such as `aws.s3.get`.

## Record

**No credential is handed out without a record.**
When the record can't be written, the call is refused as `aws_unavailable`, and the STS session expires unused.

Each record holds the Work, execution, binding, role, account, session name, access key ID and expiry, and never a credential.
CloudTrail shows the access key ID, so it leads back to the run.
Records are kept for 90 days, and an `aws_credentials_issued` telemetry event carries the same trail.
The Work's run history shows each call as made, gated or refused.

## Doctor

- `aws` checks that each entry's base identity is valid, and names its ARN.
- `aws-roles` checks that it can assume each role.
- `aws-models` calls each model a role lists in `models`, as that role.
  It is the only check that costs anything: one word in and one token out for each model.
  No free request proves the role's permission, the account's access and the region together.

`aws-roles` and `aws-models` run only with `doctor --check-secrets`.

## Backup destination

The `aws-s3` [backup destination](../backup-bundles/#backup-destinations) takes a `bucket`, a `region`, and optionally a key `prefix` and an `endpoint`, for a VPC endpoint, an emulator or an S3-compatible store.
It signs with the [daemon's own identity](#the-daemons-own-identity).

- **It never replaces an object.**
  Every write is conditional.
  When the object is already there, the put succeeds if the size is the same, as when a retry follows a lost answer, and otherwise fails and leaves the stored object.
- **S3 checks every request's digest**, and a large upload shows only once it is complete.
- **The bucket is its owner's.**
  Lifecycle rules, versioning, object lock and encryption stay their configuration.

The identity needs `s3:PutObject`, `s3:GetObject`, `s3:ListBucket` and `s3:AbortMultipartUpload`.
[`backup prune`](../backup-bundles/#pruning-a-destination) also needs `s3:DeleteObject`.

To make the destination write-once, so that nothing signing with that identity can replace a part earlier bundles need, deny creating an object without the condition, in the bucket's policy or the identity's.
`s3:ObjectCreationOperation` limits the denial to calls that create an object, so uploading a part still works:

```json
{"Effect": "Deny", "Action": "s3:PutObject",
 "Resource": "arn:aws:s3:::my-backups/oc/prod/*",
 "Condition": {"Null": {"s3:if-none-match": "true"},
               "Bool": {"s3:ObjectCreationOperation": "true"}}}
```

## S3-compatible artifact store

The daemon's [artifact store](../domain-storage/#artifact-providers) can be a bucket on AWS S3, or on any store that speaks its API, such as Cloudflare R2, Backblaze B2, MinIO or Google Cloud Storage with HMAC keys.
It runs as an [artifact provider](../artifact-providers/), the same way an independently installed one would.
In the state directory's `storage.json`:

```json
{"backend": "sqlite",
 "artifacts": {"backend": "s3",
               "command": "/usr/local/bin/open-conduit",
               "args": ["extension-run", "aws", "artifact-provider"],
               "location": "s3://my-bucket/open-conduit?region=eu-west-2"}}
```

- `command` is an absolute path that stays the same across upgrades, such as Homebrew's `/opt/homebrew/bin/open-conduit` link.
- `location` is `s3://BUCKET[/PREFIX]?region=REGION[&endpoint=URL]`, with the endpoint URL-encoded.
  R2, for example, is `?region=auto&endpoint=https%3A%2F%2FACCOUNT.r2.cloudflarestorage.com`.

To restore into a bucket, give `backup restore` the same choice:

```sh
--artifacts s3 --artifacts-location LOC --artifacts-command PATH \
  --artifacts-arg extension-run --artifacts-arg aws --artifacts-arg artifact-provider
```

The bucket must hold no artifacts under the prefix.
A restore from the default file store keeps every artifact's ID.

**Identity.**
The provider signs with the [daemon's own identity](#the-daemons-own-identity).
Other stores take their key pair in `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`.
On AWS it needs `s3:PutObject`, `s3:GetObject`, `s3:DeleteObject`, `s3:ListBucket` and `s3:AbortMultipartUpload` on the bucket and prefix.

`s3:ListBucketMultipartUploads` is optional, and lets the store find the uploads a dead writer never finished.
S3 can't limit it to a prefix, so on a bucket that several installations share it shows each one the keys of the others' uploads in progress.
To avoid that, withhold it and give the bucket a lifecycle rule that aborts incomplete multipart uploads (`AbortIncompleteMultipartUpload`), after seven days for example.
The store then logs at each start that it leaves them to the bucket's lifecycle rules.

**Integrity.**
An artifact appears whole or not at all.
Every read is checked against the digest it was stored under, and a changed object reads as corrupt.

**One installation owns a prefix.**
The first daemon to open the store claims the prefix, in `PREFIX/open-conduit-owner.json`.
A second installation given the same prefix, or one inside or around it, refuses to start and names the owner, before it can collect the first one's artifacts as orphans.
A standby or restore of the same installation passes.
A claim above the prefix that the identity may not read counts as none.
`backup restore --take-over-storage` replaces another installation's claim on the prefix it restores into, but never a nested one.

**Faults that pass are retried.**
Each S3 call, a backup's included, is tried up to four times in all, under a second apart.

**Leftovers are cleared.**
Uploads a dead writer never finished are removed in the background once they are seven days old, if the identity may list them.
Younger ones may belong to another process that has the bucket open.

**Limits.**
The largest artifact is about 140 GiB, but a commit has two minutes to copy a large one into place, which in practice allows tens of GiB.
Throughput hasn't been measured, and the store has run only against a fake S3, never a real bucket.
