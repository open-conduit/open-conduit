---
title: "AWS extension"
description: "How a run gets short-lived AWS credentials for a named IAM role from the host: the base identity, the account allow-list, the run's profiles, gating a role, and the record of each issue."
---

The [`aws` extension](https://github.com/open-conduit/open-conduit/tree/main/extensions/aws) gives a run short-lived credentials for a named IAM role, from the host, when the run asks. AWS uses the same model for an ECS task or a Lambda function. The daemon holds one base identity for each connection. An entry names the roles that a scope's bindings may assume, and each role must be in an account the entry allows. The extension is first-party and runs out of process as a package bundled with the release (`open-conduit extension-run aws`). It is written only on `protocol/sdk`, as a third party would write it. It uses only public hooks: a connection type, an entry type, one toolbelt operation, a run layer with files ([extension protocol](../extension-protocol/)), a secret reference scheme, a task and two doctor checks.

A key in a binding's `secret_env` stays in the run for the life of the key. Nothing records which run used it, and nobody can approve a write before it happens. This extension issues credentials that last 15 minutes by default. Each role is for named bindings only. CloudTrail names the run behind every call, and a person can gate any role.

## Configuration

The connection holds the base identity and the region:

```json
{"id": "aws-main", "type": "aws", "config": {"region": "eu-west-2"},
 "secret_refs": {"access_key_id": "keyring:aws-base-key-id", "secret_access_key": "keyring:aws-base-secret"}}
```

| Field | Meaning |
| --- | --- |
| `region` | Required. STS is called in this region, and every profile the run gets uses it too. |
| `endpoint` | Optional. A URL the host calls instead of STS's regional endpoint, such as an STS VPC endpoint, LocalStack or moto. The run never calls STS, so this goes nowhere near the run's profiles. |
| `run_endpoint` | Optional. A URL the run's profiles send every AWS call to (`endpoint_url`), for an emulator such as LocalStack that serves every service at one address, so a test deployment talks only to the emulator. Leave it unset for real AWS, so each service's own endpoint is used. |
| `profile` | Optional. The AWS CLI profile that gives the daemon's own identity when the connection has no key pair, exported by the AWS CLI. Unset, the identity comes from the [default chain](#the-daemons-own-identity). |
| `access_key_id`, `secret_access_key` (secrets) | The base identity's key pair. Give both or neither. |

With no key pair, the daemon's [own AWS identity](#the-daemons-own-identity) is the base identity: what the default chain finds when `profile` is unset, or what the AWS CLI exports for `profile` (`aws configure export-credentials --profile P --format process`) when it is set. The base identity needs `sts:AssumeRole` on each role. Each role's trust policy must trust it, and must also allow `sts:TagSession` for a role that sets `tag_session`.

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
| `accounts` | Required. The 12-digit account IDs a role may be in. A role in any other account is refused when the config is validated, and again at each call. |
| `roles[].name` | The name a run asks for, and its profile's name: a lower-case letter, then up to 31 lower-case letters, digits, `_` or `-`. Unique in the scope. |
| `roles[].arn` | The IAM role's ARN. |
| `roles[].for_bindings` | Required. The bindings that may ask for the role. `config check` refuses a name that isn't a binding of the scope (`missing_binding`). |
| `roles[].duration` | How long the credentials last, from `15m` (the default, and the shortest session STS issues) to `12h`. The role's own maximum session duration must be at least this long, or STS refuses. |
| `roles[].tag_session` | Optional. Also sends the scope, binding, Work and execution as session tags (`open-conduit:scope`, `open-conduit:binding`, `open-conduit:work`, `open-conduit:execution`), which IAM policies and CloudTrail can read. The role's trust policy must allow `sts:TagSession`. |
| `roles[].external_id` | Optional. Sent as `ExternalId` when the role's trust policy asks for one. |

An entry takes no secrets of its own. The scope's `authorization.connections` must grant the connection, and each binding that uses a role must be granted `aws.credentials`.

## The daemon's own identity

A connection with no key pair, the `aws-sm` scheme, the `aws-s3` backup destination, the S3 artifact store and `rds-token` all sign with the daemon's own AWS identity. The package finds it itself, through the AWS SDKs' default credential chain and in its order, so it runs in a slim image on ECS, EKS or EC2 with no AWS CLI:

1. **Environment.** `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, with `AWS_SESSION_TOKEN` if set.
2. **Web identity** (EKS IRSA). `AWS_WEB_IDENTITY_TOKEN_FILE` and `AWS_ROLE_ARN`, with `AWS_ROLE_SESSION_NAME` if set. The token file is what sets it up, as in the SDKs: a bare `AWS_ROLE_ARN`, which other tools read too, is passed over, and a token file without a role fails the chain. The token file is read each time, since the platform rotates it, and exchanged for the role's credentials with `sts:AssumeRoleWithWebIdentity`, which isn't signed. STS is the regional endpoint of `AWS_REGION` or `AWS_DEFAULT_REGION` (the global one without either), or `AWS_ENDPOINT_URL_STS` or `AWS_ENDPOINT_URL`.
3. **Shared config.** When `~/.aws/config` or `~/.aws/credentials` exists (or `AWS_CONFIG_FILE`, `AWS_SHARED_CREDENTIALS_FILE`), or `AWS_PROFILE` is set, the AWS CLI exports the profile, so an SSO or named profile or a `credential_process` works as it does for the CLI. This step alone needs the CLI. A profile named in `AWS_PROFILE` must give credentials; the default profile may give none, or the CLI be absent, and the chain goes on.
4. **Container endpoint** (ECS, Fargate, EKS Pod Identity). `AWS_CONTAINER_CREDENTIALS_RELATIVE_URI`, on the ECS agent at `169.254.170.2`, or `AWS_CONTAINER_CREDENTIALS_FULL_URI`, with `AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE` (read each time) or `AWS_CONTAINER_AUTHORIZATION_TOKEN` sent as its `Authorization` header. A full URI over plain HTTP is used only when every address its host resolves to is one AWS documents for the endpoint (loopback, `169.254.170.2`, `169.254.170.23` or `fd00:ec2::23`), checked when the connection is made; over HTTPS any host is. Redirects are never followed.
5. **Instance metadata** (EC2). IMDSv2 only: a session token from `PUT /latest/api/token`, then the instance profile's role and its credentials. IMDSv1 is never used. `AWS_EC2_METADATA_DISABLED=true` skips it; `AWS_EC2_METADATA_SERVICE_ENDPOINT` (or `AWS_EC2_METADATA_SERVICE_ENDPOINT_MODE=IPv6`) moves it.

A source that is set up and fails (a token STS refuses, an endpoint at a host it may not use, an endpoint that refuses its authorization token) ends the chain with its error rather than falling through to the next, as in the SDKs, so the identity is never one the operator didn't mean. Temporary credentials are kept until five minutes before they expire, then read again. They are never logged, and an error names the source and what went wrong (an HTTP status, STS's error code), never a credential or what a source printed. `doctor`'s `aws` check shows that reason when a connection has no base identity.

The package process, which serves the `aws-sm` scheme, the backup destination and connections, gets only the sanitized baseline environment (`PATH`, `HOME` and a few more), so pass it the variables its source needs with `settings.extensions.aws.pass_env`: on ECS, `AWS_CONTAINER_CREDENTIALS_RELATIVE_URI`; on EKS Pod Identity, `AWS_CONTAINER_CREDENTIALS_FULL_URI` and `AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE`; on EKS IRSA, `AWS_ROLE_ARN` and `AWS_WEB_IDENTITY_TOKEN_FILE`; and `AWS_REGION` for any of them. EC2 needs nothing passed. The artifact provider and `rds-token` run with the daemon's own environment, as storage commands do.

## The operation

`aws.credentials`, with input `{"role": "read"}`, answers in the `credential_process` format that every AWS SDK reads: `Version`, `AccessKeyId`, `SecretAccessKey`, `SessionToken` and `Expiration`. It reads the calling run's Work and binding from durable state, never from the call. It refuses these calls before STS is called:

- `bad_request`: a call with no role.
- `unknown_role`: a role the scope doesn't have.
- `role_not_granted`: a role that doesn't name the run's binding. Both of these refusals name the roles the run may use.
- `account_not_allowed`: a role outside the entry's accounts.
- `request_id_refused`: a call with a request ID. The result is a credential, and is never kept for replay: the toolbelt keeps no result of an operation with a secret output, and the extension refuses the request ID as well.

Otherwise the host calls `sts:AssumeRole` with the base identity, signed with Signature Version 4, and never follows a redirect. The role session name is `oc.<binding>.<Work ID>`, in the characters STS accepts and at most 64 of them. A Work ID too long to fit keeps its end, after eight hex characters of its SHA-256, so two runs never share a name. CloudTrail records each call the credentials make under that name. An answer that names another account than the role's is refused (`aws_refused`). STS's own refusals are `aws_refused` with STS's error code, never its message. A base identity that can't be used is `aws_credential`, and STS out of reach is `aws_unavailable`.

## The run's profiles

The extension's run layer writes two files into the run ([extension protocol](../extension-protocol/), run environment), for a run whose binding may use at least one role:

- `config`, with a profile for each such role:

  ```ini
  [profile read]
  credential_process = os call aws.credentials --output data --data '{"role":"read"}'
  region = eu-west-2
  ```

  and `endpoint_url` when the connection sets `run_endpoint`.
- `credentials`, empty, so that a profile with the same name in the operator's own `~/.aws/credentials` can't stand in for one of the run's.

It sets `AWS_CONFIG_FILE` and `AWS_SHARED_CREDENTIALS_FILE` to these files, and `AWS_SDK_LOAD_CONFIG=1` for the v1 Go SDK. `aws --profile read s3 ls`, or any SDK with `AWS_PROFILE=read`, then works with no step by the agent. The CLI and the SDKs run the `credential_process` when they need credentials, and again once those expire. `os call --output data` prints only the operation's output data ([shell executor](../shell-executor/)). A run without a toolbelt gets no files, because nothing could answer its profiles.

The agent's guidance for the operation says the same, and that it never needs to call the operation itself.

## Gating a role

A person approves a role with a `human` gate on the operation's input ([gating some inputs](../../workflows/human-decisions/#gating-some-inputs)):

```json
{"operations": ["aws.credentials"], "input": {"role": "write"}, "responders": ["operator:local"]}
```

When the gate holds a call, the operation doesn't run and the run's Work is parked on the approval request, as for any gated call. `os call --output data` prints the gate's answer on stderr and exits 3. The AWS CLI shows that answer to the agent as its credential error. The agent ends its turn and runs the command again once it is resumed. Each AWS CLI command is a new process that asks for credentials once. On its own, an approval lets one identical call through, so each command with a gated profile would ask a person again. Give the gate `valid_for` (the role's `duration` is a natural choice) so an approval covers that role for that Work for a while ([approving for a while](../../workflows/human-decisions/#approving-for-a-while)):

```json
{"operations": ["aws.credentials"], "input": {"role": "write"}, "valid_for": "15m", "responders": ["operator:local"]}
```

## Secrets Manager references

The package also serves the `aws-sm` secret reference scheme ([secrets](../config-management/#secrets-and-process-environment)), so a secret slot anywhere in the config can name a secret in AWS Secrets Manager instead of a copy in the keyring or `secrets.json`:

```json
"secret_refs": {
  "github_token": "aws-sm:prod/github#token",
  "slack_bot": "aws-sm:arn:aws:secretsmanager:eu-west-2:111122223333:secret:prod/slack-AbCdEf"
}
```

`aws-sm:<secret>` is the secret's `SecretString`, and `aws-sm:<secret>#<key>` one string field of a `SecretString` that is a JSON object. `<secret>` is the secret's name or its ARN. The host asks the package for the value only when the slot's consumer needs it (`secret.serve`), and holds the answer for at most a minute per consumer and reference ([secrets](../config-management/#secrets-and-process-environment)), so a webhook check that resolves on every delivery costs one `GetSecretValue` a minute, not one per request, and a rotation in Secrets Manager reaches consumers within that minute with no step in Open Conduit. Each read is in CloudTrail as `GetSecretValue`.

The package reads with the daemon's [own AWS identity](#the-daemons-own-identity), never a connection's, so the credentials it serves can't depend on a secret it serves. The package's environment is the sanitized baseline, so grant it what that identity needs with `settings.extensions.aws.pass_env`:

```json
"settings": {"extensions": {"aws": {"pass_env": ["AWS_REGION", "AWS_ROLE_ARN", "AWS_WEB_IDENTITY_TOKEN_FILE"]}}}
```

The region is the ARN's, else `AWS_REGION` or `AWS_DEFAULT_REGION`. `AWS_ENDPOINT_URL_SECRETS_MANAGER` or `AWS_ENDPOINT_URL` replaces the regional endpoint (a VPC endpoint, LocalStack), as for an AWS SDK. A reference the package can't serve fails closed with a safe code, never AWS's message: `not_found`, `denied`, `decryption_failed`, `unavailable` (a secret marked for deletion), `invalid_reference`, `identity_refused`, `no_identity`, `no_region`, `binary_secret`, `not_json` or `key_missing`. `doctor --check-secrets` and `GET /v1/secrets` show each `aws-sm:` reference and whether it resolves now.

### Storing secrets in Secrets Manager

The scheme is writable, so the daemon's secret store can keep the values it is given there rather than in the keyring or `secrets.json` ([secrets](../config-management/#secrets-and-process-environment)), which matters on a host whose disk doesn't survive a restart. Make it the store with `settings.secret_store`:

```json
"settings": {"secret_store": {"scheme": "aws-sm", "config": {"prefix": "prod/open-conduit/", "kms_key_id": "alias/open-conduit"}}}
```

`PUT /v1/secrets/{name}`, the Secrets page and setup then write the value to the secret `<prefix><name>` (`prefix` defaults to `open-conduit/`; `kms_key_id`, when set, is the KMS key a new secret is encrypted with) in the region the package reads from, and answer `aws-sm:<prefix><name>`. The package creates the secret with `CreateSecret`, sending a fresh `ClientRequestToken` (as it does with `PutSecretValue`: Secrets Manager refuses either without one from a caller that isn't an AWS SDK), tagged `open-conduit:store` with the identity of the daemon's secret store (one per installation, which every host sharing its state has). When a secret of that name exists, it reads its tags with `DescribeSecret` and replaces the value with `PutSecretValue` only if the tag is this store's, first restoring it with `RestoreSecret` if it is scheduled for deletion. A `CreateSecret` Secrets Manager refuses as an invalid request, when the secret isn't one of this store's scheduled for deletion, fails as `invalid_request`, not as whatever describing it answered. A secret another installation stored, or one made outside Open Conduit (by Terraform, say), is refused as `exists_unowned` and left as it was, so two daemons in one account with the same prefix can't replace or delete each other's credentials. `DELETE /v1/secrets/{name}` checks the tag the same way, then schedules the secret for deletion with `DeleteSecret` and the shortest recovery window, seven days, so a removal can still be undone in Secrets Manager. The daemon's identity needs `secretsmanager:CreateSecret`, `TagResource`, `DescribeSecret`, `PutSecretValue`, `RestoreSecret` and `DeleteSecret` on the prefix's secrets, and `kms:GenerateDataKey` and `kms:Decrypt` on the key, as well as what it reads with. A write the package can't make fails with a safe code and stores nothing elsewhere: those of a read, plus `exists_unowned`, `no_owner`, `invalid_request`, `limit_exceeded`, `encryption_failed`, `invalid_name` (a prefix Secrets Manager doesn't allow in a name) and `invalid_config` (a config field it doesn't know). Each write is in CloudTrail under its call's name.

## RDS IAM authentication tokens

`open-conduit extension-run aws rds-token --host HOST --port PORT --user USER [--region REGION]` prints an [RDS IAM authentication token](https://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/UsingWithRDS.IAMDBAuth.html) for `USER` at `HOST:PORT`, signed locally with the daemon's [own identity](#the-daemons-own-identity), as `aws rds generate-db-auth-token` prints one, so PostgreSQL on RDS or Aurora can take its password from it with no AWS CLI ([password sources](../domain-storage/#backend-lifecycle)):

```json
{"backend": "postgres", "location": "postgres://oc@db.example.eu-west-2.rds.amazonaws.com:5432/conduit?search_path=oc&sslmode=verify-full",
 "password": {"command": "/usr/local/bin/open-conduit",
              "args": ["extension-run", "aws", "rds-token", "--host", "db.example.eu-west-2.rds.amazonaws.com", "--port", "5432", "--user", "oc"]}}
```

The region is `--region`, else `AWS_REGION` or `AWS_DEFAULT_REGION`; `--port` defaults to 5432. Signing calls nothing, so a token says nothing about whether the identity may connect: the database decides when it is used, and the identity needs `rds-db:connect` on the user. RDS accepts a token for 15 minutes after it is signed. Storage asks the command each time it opens a connection, and each run signs a fresh token, so none is cached: the only cost of a run is reading the identity, which on ECS, EKS Pod Identity and EC2 is a call to a local endpoint. The command exits 1 with a reason on standard error (which storage discards) when it has no identity, and 2 on a bad flag.

## What the extension does not do

- **The credentials are in the run.** The model can read them. This differs from git's transport, where the host signs ([git transport](../toolbelt-management/#git-transport)). A signing proxy for all of AWS isn't practical, because every service has its own endpoint and Signature Version 4 covers the body. The limits are the role's IAM policy, the short life and the audit trail. An agent that runs the profile's command by hand gets the credentials in its own output, and so does the model. The host doesn't keep them: `aws.credentials` declares `SecretAccessKey` and `SessionToken` as its secret output, so the host scrubs them from everything the run publishes, including the transcript, activity, outcome and live output ([secret outputs](../extensions/#secret-outputs)). The access key ID isn't secret and stays, so it still finds the issue's record.
- **It doesn't open the network.** In a container, add the AWS endpoints the run needs (such as `s3.eu-west-2.amazonaws.com`) to the container's `network.allow`. The host calls STS itself, so STS doesn't need to be listed.
- **No fixed operations** such as `aws.s3.get`.

## Record

Each issue leaves a trail with no credential in it. The record must be written before the credentials are handed out: when it can't be, the call is refused (`aws_unavailable`, try again) and the STS session expires unused.

- A record in the extension's KV namespace `aws.issued`: the scope, Work, execution, binding, entry, role and its ARN, account, session name, access key ID (CloudTrail shows it beside the session name), issue time, expiry, and whether the session was tagged. The `aws-prune` task deletes records older than 90 days, once a day.
- A telemetry event `aws_credentials_issued` linked to the Work, with the same fields except the role ARN and the entry.

The toolbelt's own records show the call in the Work's run history: as called, as gated (`toolbelt.gate`), or as refused.

## Doctor and tests

- `aws`: each entry's base identity is valid (`sts:GetCallerIdentity`), naming the identity's ARN.
- `aws-roles` (deep, `doctor --deep`): the base identity can assume each role, for the shortest session STS issues.

`extensions/aws/awstest` is a fake STS and Secrets Manager that checks each request's signature against the key pairs it knows and answers `GetCallerIdentity`, `AssumeRole` and the unsigned `AssumeRoleWithWebIdentity` in STS's XML and `GetSecretValue`, `DescribeSecret`, `CreateSecret` (with its tags), `PutSecretValue`, `RestoreSecret` and `DeleteSecret` in Secrets Manager's JSON, so the tests and the certification fixture (`open-conduit extension-run aws certify-fixture`) need no AWS account. The signer is checked against AWS's published Signature Version 4 example.

Each source of the daemon's own identity is tested against a fake (`identity_test.go`): the container endpoint with and without an authorization token (from the variable and from a file), web identity against the fake STS, and IMDSv2. The negative controls are a container endpoint at a disallowed address, or at a name that resolves to one, refused before anything is sent; credentials near their expiry read again; a forged web identity token failing the chain rather than falling through; and a metadata service that offers only IMDSv1 refused. `TestDBAuthTokenMatchesBotocore` holds an RDS token to the one botocore signs for the same key, endpoint, user and clock, with and without a session token, the fake checks tokens as RDS would (`CheckDBToken`), and `TestAWSRDSTokenAsPasswordCommand` (in `internal/bootstrap`) runs `extension-run aws rds-token` as storage's password command with an identity from a fake container endpoint and no CLI on the path, the fake accepting its token for that user and no other.

## Backup destination

The package also provides the `aws-s3` [backup destination](../backup-bundles/#backup-destinations): a `bucket`, `region`, optional key `prefix` and optional `endpoint` (a VPC endpoint, an emulator or an S3-compatible store, addressed path-style). It calls S3 with the daemon's own AWS identity, the one the `aws-sm` scheme uses, never a connection's. A file that fits one 16 MiB part is a single `PUT`, and a larger one a multipart upload, aborted on failure, which S3 shows only once completed. Every request carries its body's SHA-256, which S3 checks. It never replaces an object: each `PUT`, and each multipart upload's completion, is a conditional write (`If-None-Match: *`). When S3 answers `412 Precondition Failed`, the object is already there: the put succeeds if it is the size being put (a retry whose answer was lost) and otherwise fails, leaving the stored object. The bucket's lifecycle rules, versioning, object lock and encryption stay its owner's configuration. The identity needs `s3:PutObject`, `s3:GetObject`, `s3:ListBucket` and `s3:AbortMultipartUpload`.

To make the destination write-once, so that nothing signing with that identity can replace a part earlier bundles need, deny object creation without the condition, in the bucket policy or the identity's own. `s3:ObjectCreationOperation` limits the denial to the calls that create an object, so uploading a part still works:

```json
{"Effect": "Deny", "Action": "s3:PutObject",
 "Resource": "arn:aws:s3:::my-backups/oc/prod/*",
 "Condition": {"Null": {"s3:if-none-match": "true"},
               "Bool": {"s3:ObjectCreationOperation": "true"}}}
```

`TestS3PutsAreWriteOnce` runs it against a fake bucket that denies an unconditional write: a retried put succeeds, and a different file at a stored path fails and leaves the object.

## S3-compatible artifact store

The package also serves the daemon's [artifact store](../domain-storage/#backend-lifecycle) from a bucket, as an [artifact provider](../artifact-providers/) the release binary runs: `open-conduit extension-run aws artifact-provider`. It goes through the same protocol and `storage.json` entry an independently installed provider would use, so a store for Azure Blob Storage or anything else can be written the same way. It speaks the S3 API, so it works with AWS S3 and with any store that speaks it at an endpoint: Cloudflare R2, Backblaze B2, Wasabi, DigitalOcean Spaces, MinIO, Ceph, and Google Cloud Storage's interoperability API with HMAC keys. In the state directory's `storage.json`:

```json
{"backend": "sqlite",
 "artifacts": {"backend": "s3",
               "command": "/usr/local/bin/open-conduit",
               "args": ["extension-run", "aws", "artifact-provider"],
               "location": "s3://my-bucket/open-conduit?region=eu-west-2"}}
```

`command` is the absolute path of the `open-conduit` binary. Use a path that stays the same across upgrades, such as Homebrew's `/opt/homebrew/bin/open-conduit` link, rather than a versioned install directory. The location is `s3://BUCKET[/PREFIX]?region=REGION[&endpoint=URL]`. `endpoint` replaces S3's regional endpoint and is addressed path-style, URL-encoded in the query; R2, for example, is `?region=auto&endpoint=https%3A%2F%2FACCOUNT.r2.cloudflarestorage.com`. To restore into a bucket, pass the same choice to `backup restore` as `--artifacts s3 --artifacts-location LOC --artifacts-command PATH --artifacts-arg extension-run --artifacts-arg aws --artifacts-arg artifact-provider`. The bucket must hold no artifacts under the prefix, and a restore from the default file store keeps every artifact's ID.

- **Identity.** The provider runs in the daemon's environment, so it signs with the daemon's own AWS identity, as the `aws-sm` scheme and the `aws-s3` backup destination do. That identity comes from the [default chain](#the-daemons-own-identity). Other S3-compatible stores take their key pair in the same two variables. On AWS the identity needs `s3:PutObject`, `s3:GetObject`, `s3:DeleteObject`, `s3:ListBucket`, `s3:ListBucketMultipartUploads` and `s3:AbortMultipartUpload` on the bucket and prefix.
- **Layout.** A committed artifact is one object, `PREFIX/objects/ID/SHA256/mMEDIATYPE`, with the media type base64url-encoded. A listing of the bucket therefore gives every ref without reading an object, and an artifact is published when its one object appears. Content that fits one 16 MiB part is a single `PUT` on commit. Larger content is uploaded in 16 MiB parts to `PREFIX/pending/ID` as it is written, completed on commit, then copied into place inside the bucket (with `CopyObject`, or above 5 GiB in 512 MiB parts, four at a time) and the pending copy removed. The largest artifact is 9,000 parts, about 140 GiB. Every request carries its body's SHA-256, which S3 checks, and every read is checked against the digest in the key, so a changed object reads as `ErrCorrupt`.
- **Passing faults.** Every S3 call, a backup's included, is made up to four times in all, under a second apart, while S3 can't be reached or answers 5xx, 429 or a 200 that reports its own error. A completion or a write-once put whose first answer was lost is recognised by the object it left.
- **Ownership.** The prefix belongs to the installation that first claimed it, which `PREFIX/open-conduit-owner.json` names. The daemon claims the prefix as soon as it opens the store, so a second installation given the same bucket and prefix by a copied `storage.json` refuses to start, with a message naming the owner, before it can collect the first one's artifacts as orphans. A standby or restore of the same installation is the same owner and passes. The marker is created with a conditional `PUT` (`If-None-Match: *`) and read back, so two installations claiming one fresh prefix at once can't both win, even on a store that ignores the condition. A prefix inside a claimed one, or holding one, is refused too. Every claim reads the markers above the prefix (one `GET` each; one the identity may not read counts as none, since it can't touch what it can't read). The first claim of a prefix also looks for markers below it, a directory at a time, but never reads `objects/`, which holds every artifact. That keeps the first claim of a large store, an upgrade, inside one provider call. A store nested under `objects/` is out of reach anyway, since `List` and `Delete` touch only keys of exactly `objects/ID/SHA256/mMEDIATYPE`. After the first claim, a store made later inside the prefix finds this marker above it. `backup restore --take-over-storage` replaces another installation's claim on the prefix it restores into, never a nested one.
- **What a dead writer leaves** is a multipart upload S3 never shows, or a pending object nothing lists. Once a store is claimed, it aborts the uploads, and removes the pending objects, once they are seven days old. It clears up only its own `pending/ID` keys, never anything deeper under `pending/`. An open that hasn't claimed (an offline backup reading the store, another installation refused) clears up nothing. It does this in the background, through every page of both listings, so a backlog never holds up the open, and closing the store stops it. Several daemons and offline commands can have one bucket open at once, so anything younger may still be another's writer.
- **Shared.** The store tells the host that another host can reach it, so `doctor` reports it as shared state's artifact store.
- **Limits.** Each call across the provider protocol has two minutes. A commit that copies a very large artifact into place has to finish in that time: at four 512 MiB parts at a time, that takes artifacts of tens of GiB. Throughput across the process boundary hasn't been measured. Only a fake S3 has run it: `TestS3ArtifactConformance` runs `conformance.RunArtifacts` against `extensions/aws/awstest` for a single `PUT`, a multipart upload and a multipart copy, and `TestS3ArtifactProviderConformance` runs it again with the test binary as the provider process, signing with the key pair in its environment. Both include the suite's ownership cases, and `TestSecondInstallationRefusesTheFirstsArtifactStore` runs two daemons with different state on one prefix of the fake, with a store that hides its marker as the negative control. No real bucket has been used.
